package api

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// AgentService exposes agent sessions to local surfaces.
type AgentService struct {
	Agents *agent.Manager
}

var _ teletypev1connect.AgentServiceHandler = (*AgentService)(nil)

func agentError(err error) error {
	var placement *agent.PlacementError
	switch {
	case errors.Is(err, agent.ErrNotFound), errors.Is(err, agent.ErrNoApproval), errors.Is(err, specialist.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, agent.ErrBusy), errors.As(err, &placement):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, agent.ErrEmpty), errors.Is(err, llm.ErrUnknownProvider), errors.Is(err, specialist.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func sessionToProto(in agent.Info) *teletypev1.Session {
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

func (s *AgentService) ListModels(context.Context, *connect.Request[teletypev1.ListModelsRequest]) (*connect.Response[teletypev1.ListModelsResponse], error) {
	return connect.NewResponse(&teletypev1.ListModelsResponse{
		Providers:    s.Agents.Providers(),
		DefaultModel: s.Agents.DefaultModel(),
	}), nil
}

func (s *AgentService) CreateSession(ctx context.Context, req *connect.Request[teletypev1.CreateSessionRequest]) (*connect.Response[teletypev1.CreateSessionResponse], error) {
	in, err := s.Agents.Create(ctx, agent.CreateOptions{
		Model:      req.Msg.GetModel(),
		Title:      req.Msg.GetTitle(),
		WorkDir:    req.Msg.GetWorkdir(),
		Specialist: req.Msg.GetSpecialist(),
	})
	if err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.CreateSessionResponse{Session: sessionToProto(in)}), nil
}

func (s *AgentService) StartSession(ctx context.Context, req *connect.Request[teletypev1.StartSessionRequest]) (*connect.Response[teletypev1.StartSessionResponse], error) {
	in, err := s.Agents.Start(ctx, agent.StartOptions{
		Text:    req.Msg.GetText(),
		Model:   req.Msg.GetModel(),
		WorkDir: req.Msg.GetWorkdir(),
	})
	if err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.StartSessionResponse{Session: sessionToProto(in)}), nil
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

func (s *AgentService) PutSpecialist(ctx context.Context, req *connect.Request[teletypev1.PutSpecialistRequest]) (*connect.Response[teletypev1.PutSpecialistResponse], error) {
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

func (s *AgentService) ListSessions(ctx context.Context, req *connect.Request[teletypev1.ListSessionsRequest]) (*connect.Response[teletypev1.ListSessionsResponse], error) {
	list, err := s.Agents.List(ctx, int(req.Msg.GetLimit()))
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.ListSessionsResponse{}
	for _, in := range list {
		res.Sessions = append(res.Sessions, sessionToProto(in))
	}
	return connect.NewResponse(res), nil
}

func (s *AgentService) GetSession(ctx context.Context, req *connect.Request[teletypev1.GetSessionRequest]) (*connect.Response[teletypev1.GetSessionResponse], error) {
	in, evs, err := s.Agents.Get(ctx, req.Msg.GetId())
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.GetSessionResponse{Session: sessionToProto(in)}
	for i := range evs {
		res.Events = append(res.Events, eventToProto(&evs[i]))
	}
	return connect.NewResponse(res), nil
}

func (s *AgentService) SendMessage(ctx context.Context, req *connect.Request[teletypev1.SendMessageRequest]) (*connect.Response[teletypev1.SendMessageResponse], error) {
	if err := s.Agents.Send(ctx, req.Msg.GetSessionId(), req.Msg.GetText()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.SendMessageResponse{}), nil
}

func (s *AgentService) Respond(_ context.Context, req *connect.Request[teletypev1.RespondRequest]) (*connect.Response[teletypev1.RespondResponse], error) {
	if err := s.Agents.Respond(req.Msg.GetSessionId(), req.Msg.GetCallId(), req.Msg.GetApprove(), req.Msg.GetAlways()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.RespondResponse{}), nil
}

func (s *AgentService) Cancel(_ context.Context, req *connect.Request[teletypev1.CancelRequest]) (*connect.Response[teletypev1.CancelResponse], error) {
	if err := s.Agents.Cancel(req.Msg.GetSessionId()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.CancelResponse{}), nil
}

func (s *AgentService) Watch(ctx context.Context, req *connect.Request[teletypev1.WatchRequest], stream *connect.ServerStream[teletypev1.WatchResponse]) error {
	info, updates, err := s.Agents.Watch(ctx, req.Msg.GetSessionId(), req.Msg.GetAfterSeq())
	if err != nil {
		return agentError(err)
	}
	if err := stream.Send(&teletypev1.WatchResponse{Session: sessionToProto(info)}); err != nil {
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
				res.Session = sessionToProto(*u.Info)
			}
			if err := stream.Send(res); err != nil {
				return err
			}
		}
	}
}
