package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
)

// AgentService exposes agent sessions to local surfaces.
type AgentService struct {
	Agents *agent.Manager
}

var _ teletypev1connect.AgentServiceHandler = (*AgentService)(nil)

func agentError(err error) error {
	switch {
	case errors.Is(err, agent.ErrNotFound), errors.Is(err, agent.ErrNoApproval):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, agent.ErrBusy):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, agent.ErrEmpty), errors.Is(err, llm.ErrUnknownProvider):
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
		Id:        in.ID,
		Title:     in.Title,
		Model:     in.Model,
		Workdir:   in.WorkDir,
		Status:    st,
		CreatedAt: timestamppb.New(in.CreatedAt),
		UpdatedAt: timestamppb.New(in.UpdatedAt),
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
	in, err := s.Agents.Create(ctx, req.Msg.GetModel(), req.Msg.GetTitle(), req.Msg.GetWorkdir())
	if err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.CreateSessionResponse{Session: sessionToProto(in)}), nil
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
