package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// AgentService exposes agent sessions. The same type serves two audiences:
//
//   - Local surfaces (ForPeers false): every session on this node, plus sessions this
//     node started on other nodes, which it reaches through Peers. A session for a
//     specialist that can't run here is started on a member node that can.
//   - Other nodes (ForPeers true, mounted on the peer listener): a caller sees and
//     drives only the sessions it started, and can't change specialists.
type AgentService struct {
	Agents *agent.Manager
	// Self and SelfName describe this node, for the node fields of sessions.
	Self     identity.NodeID
	SelfName string
	// Peers reaches other nodes. Optional; without it sessions stay local.
	Peers *peer.Manager

	ForPeers bool
	// RefuseRemote makes a ForPeers service reject new sessions.
	RefuseRemote bool
	// MaxRunning refuses board work while this many sessions have a turn in progress
	// (0: no limit). Work addressed to this node or its specialists always starts.
	MaxRunning int
}

var _ teletypev1connect.AgentServiceHandler = (*AgentService)(nil)

func agentError(err error) error {
	var placement *agent.PlacementError
	var ce *connect.Error
	switch {
	case errors.As(err, &ce):
		return err // already an RPC error (e.g. from another node)
	case errors.Is(err, agent.ErrNotFound), errors.Is(err, agent.ErrNoApproval), errors.Is(err, specialist.ErrNotFound), errors.Is(err, runbook.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, agent.ErrBusy), errors.As(err, &placement), errors.Is(err, agent.ErrTooDeep), errors.Is(err, agent.ErrDistilling), errors.Is(err, agent.ErrNoHarness):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, agent.ErrEmpty), errors.Is(err, llm.ErrUnknownProvider), errors.Is(err, specialist.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (s *AgentService) sessionToProto(in agent.Info) *teletypev1.Session {
	st := teletypev1.SessionStatus_SESSION_STATUS_IDLE
	switch in.Status {
	case agent.StatusRunning:
		st = teletypev1.SessionStatus_SESSION_STATUS_RUNNING
	case agent.StatusWaiting:
		st = teletypev1.SessionStatus_SESSION_STATUS_WAITING
	}
	return &teletypev1.Session{
		Id:         in.ID,
		Title:      in.Title,
		Model:      in.Model,
		Workdir:    in.WorkDir,
		Status:     st,
		CreatedAt:  timestamppb.New(in.CreatedAt),
		UpdatedAt:  timestamppb.New(in.UpdatedAt),
		Specialist: in.Specialist,
		NodeId:     s.Self.String(),
		NodeName:   s.SelfName,
		OriginNode: in.Origin,
		Delegation: delegationToProto(in.Delegation),
		ThreadId:   in.Thread,
		Activity:   in.Activity,
	}
}

func delegationToProto(d *agent.Delegation) *teletypev1.Delegation {
	if d == nil {
		return nil
	}
	return &teletypev1.Delegation{
		ParentSession:    d.ParentSession,
		ParentNode:       d.ParentNode,
		ParentSpecialist: d.ParentSpecialist,
		Depth:            uint32(d.Depth),
		Policy:           &teletypev1.SpecialistPolicy{Allow: d.Rules.Allow, Ask: d.Rules.Ask, Deny: d.Rules.Deny},
		Tools:            d.Tools,
	}
}

func delegationFromProto(p *teletypev1.Delegation) *agent.Delegation {
	if p == nil {
		return nil
	}
	return &agent.Delegation{
		ParentSession:    p.GetParentSession(),
		ParentNode:       p.GetParentNode(),
		ParentSpecialist: p.GetParentSpecialist(),
		Depth:            int(p.GetDepth()),
		Rules:            policy.Rules{Allow: p.GetPolicy().GetAllow(), Ask: p.GetPolicy().GetAsk(), Deny: p.GetPolicy().GetDeny()},
		Tools:            p.GetTools(),
	}
}

var eventKinds = map[agent.EventKind]teletypev1.EventKind{
	agent.EventUser:          teletypev1.EventKind_EVENT_KIND_USER,
	agent.EventAssistant:     teletypev1.EventKind_EVENT_KIND_ASSISTANT,
	agent.EventThinking:      teletypev1.EventKind_EVENT_KIND_THINKING,
	agent.EventToolCall:      teletypev1.EventKind_EVENT_KIND_TOOL_CALL,
	agent.EventToolResult:    teletypev1.EventKind_EVENT_KIND_TOOL_RESULT,
	agent.EventApproval:      teletypev1.EventKind_EVENT_KIND_APPROVAL,
	agent.EventDone:          teletypev1.EventKind_EVENT_KIND_DONE,
	agent.EventError:         teletypev1.EventKind_EVENT_KIND_ERROR,
	agent.EventTextDelta:     teletypev1.EventKind_EVENT_KIND_TEXT_DELTA,
	agent.EventThinkingDelta: teletypev1.EventKind_EVENT_KIND_THINKING_DELTA,
	agent.EventDelegation:    teletypev1.EventKind_EVENT_KIND_DELEGATION,
	agent.EventRunbook:       teletypev1.EventKind_EVENT_KIND_RUNBOOK,
}

var decisions = map[policy.Decision]teletypev1.Decision{
	policy.Allow: teletypev1.Decision_DECISION_ALLOW,
	policy.Ask:   teletypev1.Decision_DECISION_ASK,
	policy.Deny:  teletypev1.Decision_DECISION_DENY,
}

func eventToProto(ev *agent.Event) *teletypev1.SessionEvent {
	out := &teletypev1.SessionEvent{
		Seq:       ev.Seq,
		Time:      timestamppb.New(ev.Time),
		Kind:      eventKinds[ev.Kind],
		Text:      ev.Text,
		CallId:    ev.CallID,
		Tool:      ev.Tool,
		InputJson: string(ev.Input),
		Decision:  decisions[ev.Decision],
		IsError:   ev.IsError,
		Model:     ev.Model,
	}
	if v := ev.Via; v != nil {
		out.ViaSession, out.ViaSpecialist, out.ViaNode = v.Session, v.Specialist, v.Node
	}
	if u := ev.Usage; u != nil {
		out.Usage = &teletypev1.Usage{
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadTokens,
			CacheWriteTokens: u.CacheWriteTokens,
		}
	}
	return out
}

// origin is the calling node for a ForPeers service ("" for local callers).
func (s *AgentService) origin(ctx context.Context) (string, error) {
	if !s.ForPeers {
		return "", nil
	}
	id, ok := peer.PeerFromContext(ctx)
	if !ok {
		return "", connect.NewError(connect.CodeUnauthenticated, errors.New("no peer identity"))
	}
	return id.String(), nil
}

// visible reports whether a caller may use a local session. Other nodes may use the
// sessions they started, and sessions working on inbox threads: threads are shared by
// every node, so any of them may follow and drive a thread's session.
func (s *AgentService) visible(in agent.Info, origin string) bool {
	return !s.ForPeers || in.Origin == origin || in.Thread != ""
}

// local returns a local session the caller may use; anything else looks like it
// doesn't exist.
func (s *AgentService) local(ctx context.Context, id string) (agent.Info, error) {
	origin, err := s.origin(ctx)
	if err != nil {
		return agent.Info{}, err
	}
	in, err := s.Agents.Info(id)
	if err != nil {
		return in, agentError(err)
	}
	if !s.visible(in, origin) {
		return in, connect.NewError(connect.CodeNotFound, agent.ErrNotFound)
	}
	return in, nil
}

var errRefused = connect.NewError(connect.CodePermissionDenied, errors.New("this node doesn't accept sessions from other nodes (disable_remote_sessions)"))

func (s *AgentService) ListModels(context.Context, *connect.Request[teletypev1.ListModelsRequest]) (*connect.Response[teletypev1.ListModelsResponse], error) {
	return connect.NewResponse(&teletypev1.ListModelsResponse{
		Providers:    s.Agents.Providers(),
		DefaultModel: s.Agents.DefaultModel(),
		Harnesses:    s.Agents.Harnesses(),
	}), nil
}

func (s *AgentService) ListHarnesses(ctx context.Context, _ *connect.Request[teletypev1.ListHarnessesRequest]) (*connect.Response[teletypev1.ListHarnessesResponse], error) {
	if s.ForPeers {
		// Checking starts the CLIs; that's for this node's own surfaces.
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("harness status is only available locally"))
	}
	out := &teletypev1.ListHarnessesResponse{}
	for _, st := range s.Agents.HarnessStatuses(ctx) {
		out.Harnesses = append(out.Harnesses, &teletypev1.HarnessStatus{
			Name: st.Harness, Cli: st.CLI, SignedIn: st.SignedIn, Account: st.Account, Version: st.Version, Problem: st.Problem,
		})
	}
	return connect.NewResponse(out), nil
}

func (s *AgentService) CreateSession(ctx context.Context, req *connect.Request[teletypev1.CreateSessionRequest]) (*connect.Response[teletypev1.CreateSessionResponse], error) {
	origin, err := s.origin(ctx)
	if err != nil {
		return nil, err
	}
	if s.ForPeers && s.RefuseRemote {
		return nil, errRefused
	}
	in, err := s.Agents.Create(ctx, agent.CreateOptions{
		Model:      req.Msg.GetModel(),
		Title:      req.Msg.GetTitle(),
		WorkDir:    req.Msg.GetWorkdir(),
		Specialist: req.Msg.GetSpecialist(),
		Origin:     origin,
	})
	var pe *agent.PlacementError
	if errors.As(err, &pe) {
		sess, err := s.forward(ctx, pe, func(c teletypev1connect.AgentServiceClient) (*teletypev1.Session, error) {
			res, err := c.CreateSession(ctx, connect.NewRequest(req.Msg))
			if err != nil {
				return nil, err
			}
			return res.Msg.GetSession(), nil
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&teletypev1.CreateSessionResponse{Session: sess}), nil
	}
	if err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.CreateSessionResponse{Session: s.sessionToProto(in)}), nil
}

func (s *AgentService) StartSession(ctx context.Context, req *connect.Request[teletypev1.StartSessionRequest]) (*connect.Response[teletypev1.StartSessionResponse], error) {
	origin, err := s.origin(ctx)
	if err != nil {
		return nil, err
	}
	if s.ForPeers && s.RefuseRemote {
		return nil, errRefused
	}
	if req.Msg.GetBoard() && s.MaxRunning > 0 {
		if n := s.Agents.Active(); n >= s.MaxRunning {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s has no room: %d sessions are working (max_running_sessions is %d)", s.SelfName, n, s.MaxRunning))
		}
	}
	in, err := s.Agents.Start(ctx, agent.StartOptions{
		Text:       req.Msg.GetText(),
		Model:      req.Msg.GetModel(),
		WorkDir:    req.Msg.GetWorkdir(),
		Origin:     origin,
		Specialist: req.Msg.GetSpecialist(),
		Tool:       req.Msg.GetTool(),
		Input:      json.RawMessage(req.Msg.GetToolInputJson()),
		Delegation: delegationFromProto(req.Msg.GetDelegation()),
		Approved:   req.Msg.GetApproved(),
		Thread:     req.Msg.GetThreadId(),
		NoRoute:    req.Msg.GetBoard(),
	})
	var pe *agent.PlacementError
	if errors.As(err, &pe) {
		// Forward with the specialist named, so the other node doesn't route again. The
		// working directory is a path on this node, so it stays behind.
		msg := proto.CloneOf(req.Msg)
		msg.Workdir = ""
		if msg.Specialist == "" {
			id, rest, mentioned := specialist.ParseMention(msg.Text)
			if !mentioned {
				id, rest = pe.Specialist, msg.Text
			}
			msg.Specialist, msg.Text = id, rest
		}
		sess, err := s.forward(ctx, pe, func(c teletypev1connect.AgentServiceClient) (*teletypev1.Session, error) {
			res, err := c.StartSession(ctx, connect.NewRequest(msg))
			if err != nil {
				return nil, err
			}
			return res.Msg.GetSession(), nil
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&teletypev1.StartSessionResponse{Session: sess}), nil
	}
	if err != nil && in.ID == "" {
		return nil, agentError(err)
	}
	// A session that was created but whose first message failed is still returned.
	return connect.NewResponse(&teletypev1.StartSessionResponse{Session: s.sessionToProto(in)}), nil
}

func (s *AgentService) ListSessions(ctx context.Context, req *connect.Request[teletypev1.ListSessionsRequest]) (*connect.Response[teletypev1.ListSessionsResponse], error) {
	origin, err := s.origin(ctx)
	if err != nil {
		return nil, err
	}
	if ids := req.Msg.GetIds(); len(ids) > 0 {
		// Specific sessions on this node (e.g. an inbox checking its threads' sessions).
		list, err := s.Agents.Lookup(ctx, ids)
		if err != nil {
			return nil, agentError(err)
		}
		res := &teletypev1.ListSessionsResponse{}
		for _, in := range list {
			if s.visible(in, origin) {
				res.Sessions = append(res.Sessions, s.sessionToProto(in))
			}
		}
		return connect.NewResponse(res), nil
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	list, err := s.Agents.ListFrom(ctx, origin, limit)
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.ListSessionsResponse{}
	for _, in := range list {
		res.Sessions = append(res.Sessions, s.sessionToProto(in))
	}
	if !s.ForPeers {
		res.Sessions = mergeSessions(res.Sessions, s.remoteSessions(ctx, limit), limit)
	}
	return connect.NewResponse(res), nil
}

func (s *AgentService) GetSession(ctx context.Context, req *connect.Request[teletypev1.GetSessionRequest]) (*connect.Response[teletypev1.GetSessionResponse], error) {
	if c, ref, ok, err := s.remote(ctx, req.Msg.GetId()); ok || err != nil {
		if err != nil {
			return nil, err
		}
		res, err := c.GetSession(ctx, connect.NewRequest(req.Msg))
		if err != nil {
			return nil, err
		}
		s.saveRef(ref.Node, res.Msg.GetSession())
		return res, nil
	}
	if _, err := s.local(ctx, req.Msg.GetId()); err != nil {
		return nil, err
	}
	in, evs, err := s.Agents.Get(ctx, req.Msg.GetId())
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.GetSessionResponse{Session: s.sessionToProto(in)}
	for i := range evs {
		res.Events = append(res.Events, eventToProto(&evs[i]))
	}
	return connect.NewResponse(res), nil
}

func (s *AgentService) SendMessage(ctx context.Context, req *connect.Request[teletypev1.SendMessageRequest]) (*connect.Response[teletypev1.SendMessageResponse], error) {
	if c, _, ok, err := s.remote(ctx, req.Msg.GetSessionId()); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return c.SendMessage(ctx, connect.NewRequest(req.Msg))
	}
	if _, err := s.local(ctx, req.Msg.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.Agents.Send(ctx, req.Msg.GetSessionId(), req.Msg.GetText()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.SendMessageResponse{}), nil
}

func (s *AgentService) Respond(ctx context.Context, req *connect.Request[teletypev1.RespondRequest]) (*connect.Response[teletypev1.RespondResponse], error) {
	if c, _, ok, err := s.remote(ctx, req.Msg.GetSessionId()); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return c.Respond(ctx, connect.NewRequest(req.Msg))
	}
	if _, err := s.local(ctx, req.Msg.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.Agents.Respond(req.Msg.GetSessionId(), req.Msg.GetCallId(), req.Msg.GetApprove(), req.Msg.GetAlways()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.RespondResponse{}), nil
}

func (s *AgentService) Cancel(ctx context.Context, req *connect.Request[teletypev1.CancelRequest]) (*connect.Response[teletypev1.CancelResponse], error) {
	if c, _, ok, err := s.remote(ctx, req.Msg.GetSessionId()); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return c.Cancel(ctx, connect.NewRequest(req.Msg))
	}
	if _, err := s.local(ctx, req.Msg.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.Agents.Cancel(req.Msg.GetSessionId()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.CancelResponse{}), nil
}

func (s *AgentService) Watch(ctx context.Context, req *connect.Request[teletypev1.WatchRequest], stream *connect.ServerStream[teletypev1.WatchResponse]) error {
	if c, ref, ok, err := s.remote(ctx, req.Msg.GetSessionId()); ok || err != nil {
		if err != nil {
			return err
		}
		return s.relayWatch(ctx, c, ref, req.Msg, stream)
	}
	if _, err := s.local(ctx, req.Msg.GetSessionId()); err != nil {
		return err
	}
	info, updates, err := s.Agents.Watch(ctx, req.Msg.GetSessionId(), req.Msg.GetAfterSeq())
	if err != nil {
		return agentError(err)
	}
	if err := stream.Send(&teletypev1.WatchResponse{Session: s.sessionToProto(info)}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case u, ok := <-updates:
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				return connect.NewError(connect.CodeUnavailable, errors.New("watcher fell behind; reconnect with the last seq"))
			}
			res := &teletypev1.WatchResponse{}
			if u.Event != nil {
				res.Event = eventToProto(u.Event)
			}
			if u.Info != nil {
				res.Session = s.sessionToProto(*u.Info)
			}
			if err := stream.Send(res); err != nil {
				return err
			}
		}
	}
}

func specialistToProto(v agent.SpecialistView) *teletypev1.Specialist {
	return &teletypev1.Specialist{
		Id:           v.ID,
		Name:         v.Name,
		Description:  v.Description,
		Instructions: v.Instructions,
		Model:        v.Model,
		Tools:        v.Tools,
		Requires:     v.Requires,
		Node:         v.Node,
		Policy: &teletypev1.SpecialistPolicy{
			Allow: v.Policy.Allow,
			Ask:   v.Policy.Ask,
			Deny:  v.Policy.Deny,
		},
		Author:        v.Author.String(),
		UpdatedAt:     timestamppb.New(time.UnixMilli(int64(v.HLC >> 16))),
		RunsHere:      v.RunsHere,
		PlacementNote: v.Reason,
		RunsOn:        v.RunsOn,
	}
}

func (s *AgentService) ListSpecialists(ctx context.Context, _ *connect.Request[teletypev1.ListSpecialistsRequest]) (*connect.Response[teletypev1.ListSpecialistsResponse], error) {
	list, err := s.Agents.Specialists(ctx)
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.ListSpecialistsResponse{}
	for _, v := range list {
		res.Specialists = append(res.Specialists, specialistToProto(v))
	}
	return connect.NewResponse(res), nil
}

var errPeerWrite = connect.NewError(connect.CodePermissionDenied, errors.New("specialists can only be changed on a node's own API"))

func (s *AgentService) PutSpecialist(ctx context.Context, req *connect.Request[teletypev1.PutSpecialistRequest]) (*connect.Response[teletypev1.PutSpecialistResponse], error) {
	if s.ForPeers {
		return nil, errPeerWrite
	}
	p := req.Msg.GetSpecialist()
	if p == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("specialist is required"))
	}
	v, err := s.Agents.PutSpecialist(ctx, specialist.Spec{
		ID:           p.GetId(),
		Name:         p.GetName(),
		Description:  p.GetDescription(),
		Instructions: p.GetInstructions(),
		Model:        p.GetModel(),
		Tools:        p.GetTools(),
		Requires:     p.GetRequires(),
		Node:         p.GetNode(),
		Policy: policy.Rules{
			Allow: p.GetPolicy().GetAllow(),
			Ask:   p.GetPolicy().GetAsk(),
			Deny:  p.GetPolicy().GetDeny(),
		},
	})
	if err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.PutSpecialistResponse{Specialist: specialistToProto(v)}), nil
}

func (s *AgentService) DeleteSpecialist(ctx context.Context, req *connect.Request[teletypev1.DeleteSpecialistRequest]) (*connect.Response[teletypev1.DeleteSpecialistResponse], error) {
	if s.ForPeers {
		return nil, errPeerWrite
	}
	if err := s.Agents.DeleteSpecialist(ctx, req.Msg.GetId()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.DeleteSpecialistResponse{}), nil
}

func (s *AgentService) ListMemories(ctx context.Context, req *connect.Request[teletypev1.ListMemoriesRequest]) (*connect.Response[teletypev1.ListMemoriesResponse], error) {
	limit := int(req.Msg.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	mems, err := s.Agents.Memories(ctx, req.Msg.GetSpecialist(), limit)
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.ListMemoriesResponse{}
	for _, m := range mems {
		res.Memories = append(res.Memories, &teletypev1.Memory{Text: m.Text, Author: m.Author.String(), Time: timestamppb.New(m.Time)})
	}
	return connect.NewResponse(res), nil
}
