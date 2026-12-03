package api

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
)

func runbookToProto(e runbook.Entry) *teletypev1.Runbook {
	out := &teletypev1.Runbook{
		Id:               e.ID,
		Title:            e.Title,
		Summary:          e.Summary,
		AppliesTo:        e.AppliesTo,
		Prerequisites:    e.Prerequisites,
		Verify:           e.Verify,
		Notes:            e.Notes,
		SourceSession:    e.Source.Session,
		SourceNode:       e.Source.Node,
		SourceNodeName:   e.Source.NodeName,
		SourceSpecialist: e.Source.Specialist,
		Author:           e.Author.String(),
		UpdatedAt:        timestamppb.New(time.UnixMilli(int64(e.HLC >> 16))),
		Markdown:         e.Markdown(),
	}
	for _, s := range e.Steps {
		out.Steps = append(out.Steps, &teletypev1.RunbookStep{Do: s.Do, Run: s.Run, On: s.On})
	}
	return out
}

func (s *AgentService) ListRunbooks(ctx context.Context, req *connect.Request[teletypev1.ListRunbooksRequest]) (*connect.Response[teletypev1.ListRunbooksResponse], error) {
	list, err := s.Agents.Runbooks(ctx, req.Msg.GetQuery())
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.ListRunbooksResponse{}
	for _, e := range list {
		if id := req.Msg.GetId(); id == "" || id == e.ID {
			res.Runbooks = append(res.Runbooks, runbookToProto(e))
		}
	}
	return connect.NewResponse(res), nil
}

func (s *AgentService) DeleteRunbook(ctx context.Context, req *connect.Request[teletypev1.DeleteRunbookRequest]) (*connect.Response[teletypev1.DeleteRunbookResponse], error) {
	if s.ForPeers {
		return nil, errPeerWrite
	}
	if err := s.Agents.DeleteRunbook(ctx, req.Msg.GetId()); err != nil {
		return nil, agentError(err)
	}
	return connect.NewResponse(&teletypev1.DeleteRunbookResponse{}), nil
}

func (s *AgentService) DistillRunbook(ctx context.Context, req *connect.Request[teletypev1.DistillRunbookRequest]) (*connect.Response[teletypev1.DistillRunbookResponse], error) {
	if c, _, ok, err := s.remote(ctx, req.Msg.GetSessionId()); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return c.DistillRunbook(ctx, connect.NewRequest(req.Msg))
	}
	if _, err := s.local(ctx, req.Msg.GetSessionId()); err != nil {
		return nil, err
	}
	e, reason, err := s.Agents.DistillRunbook(ctx, req.Msg.GetSessionId())
	if err != nil {
		return nil, agentError(err)
	}
	res := &teletypev1.DistillRunbookResponse{Skipped: reason}
	if e != nil {
		res.Runbook = runbookToProto(*e)
	}
	return connect.NewResponse(res), nil
}
