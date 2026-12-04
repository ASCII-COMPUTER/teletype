// Package api implements the runtime's Connect RPC services.
package api

import (
	"context"
	"errors"
	"runtime"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kbwire"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
)

// NodeService answers questions about this node.
type NodeService struct {
	ID        identity.NodeID
	Name      string
	StartedAt time.Time
	// Service is set when the node runs as a service.
	Service bool
	// UpdateAvailable, if set, returns a newer release's version ("" when current).
	UpdateAvailable func() string
}

var _ teletypev1connect.NodeServiceHandler = (*NodeService)(nil)

func (s *NodeService) GetNodeInfo(context.Context, *connect.Request[teletypev1.GetNodeInfoRequest]) (*connect.Response[teletypev1.GetNodeInfoResponse], error) {
	info := &teletypev1.NodeInfo{
		NodeId:    s.ID.String(),
		Name:      s.Name,
		Version:   version.String(),
		Os:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		StartedAt: timestamppb.New(s.StartedAt),
		Service:   s.Service,
	}
	if s.UpdateAvailable != nil {
		info.UpdateAvailable = s.UpdateAvailable()
	}
	return connect.NewResponse(&teletypev1.GetNodeInfoResponse{Node: info}), nil
}

// KnowledgeService exposes the knowledge base.
type KnowledgeService struct {
	Store *kb.Store
	// OnAppend, if set, is called after every successful local append (e.g. to notify
	// peers).
	OnAppend func()
}

var _ teletypev1connect.KnowledgeServiceHandler = (*KnowledgeService)(nil)

const (
	defaultLimit = 100
	maxLimit     = 1000
)

func clampLimit(n uint32) int {
	switch {
	case n == 0:
		return defaultLimit
	case n > maxLimit:
		return maxLimit
	}
	return int(n)
}

func kbError(err error) error {
	switch {
	case errors.Is(err, kb.ErrInvalidEntry):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (s *KnowledgeService) Append(ctx context.Context, req *connect.Request[teletypev1.AppendRequest]) (*connect.Response[teletypev1.AppendResponse], error) {
	e, err := s.Store.Append(ctx, req.Msg.GetKind(), req.Msg.GetPayload())
	if err != nil {
		return nil, kbError(err)
	}
	if s.OnAppend != nil {
		s.OnAppend()
	}
	return connect.NewResponse(&teletypev1.AppendResponse{Entry: kbwire.EntryToProto(e)}), nil
}

func (s *KnowledgeService) List(ctx context.Context, req *connect.Request[teletypev1.ListRequest]) (*connect.Response[teletypev1.ListResponse], error) {
	f := kb.Filter{Kind: req.Msg.GetKind(), Limit: clampLimit(req.Msg.GetLimit())}
	if a := req.Msg.GetAuthor(); a != "" {
		id, err := identity.ParseNodeID(a)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		f.Author = &id
	}
	entries, err := s.Store.List(ctx, f)
	if err != nil {
		return nil, kbError(err)
	}
	return connect.NewResponse(&teletypev1.ListResponse{Entries: kbwire.EntriesToProto(entries)}), nil
}

func (s *KnowledgeService) GetStatus(ctx context.Context, _ *connect.Request[teletypev1.GetStatusRequest]) (*connect.Response[teletypev1.GetStatusResponse], error) {
	vv, err := s.Store.VersionVector(ctx)
	if err != nil {
		return nil, kbError(err)
	}
	total, err := s.Store.Count(ctx)
	if err != nil {
		return nil, kbError(err)
	}
	return connect.NewResponse(&teletypev1.GetStatusResponse{VersionVector: kbwire.VersionVectorToProto(vv), TotalEntries: total}), nil
}

func (s *KnowledgeService) Pull(ctx context.Context, req *connect.Request[teletypev1.PullRequest]) (*connect.Response[teletypev1.PullResponse], error) {
	author, err := identity.ParseNodeID(req.Msg.GetAuthor())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	entries, err := s.Store.EntriesAfter(ctx, author, req.Msg.GetAfterSeq(), clampLimit(req.Msg.GetLimit()))
	if err != nil {
		return nil, kbError(err)
	}
	return connect.NewResponse(&teletypev1.PullResponse{Entries: kbwire.EntriesToProto(entries)}), nil
}
