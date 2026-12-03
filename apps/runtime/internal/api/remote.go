package api

import (
	"context"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// RemoteKB adapts another node's KnowledgeService into a kb.Source, so kb.Sync can pull
// from it over any route.
type RemoteKB struct {
	Client teletypev1connect.KnowledgeServiceClient
}

var _ kb.Source = RemoteKB{}

func (r RemoteKB) VersionVector(ctx context.Context) (map[identity.NodeID]uint64, error) {
	res, err := r.Client.GetStatus(ctx, connect.NewRequest(&teletypev1.GetStatusRequest{}))
	if err != nil {
		return nil, err
	}
	vv := make(map[identity.NodeID]uint64, len(res.Msg.GetVersionVector()))
	for s, seq := range res.Msg.GetVersionVector() {
		id, err := identity.ParseNodeID(s)
		if err != nil {
			return nil, err
		}
		vv[id] = seq
	}
	return vv, nil
}

func (r RemoteKB) EntriesAfter(ctx context.Context, author identity.NodeID, after uint64, limit int) ([]*kb.Entry, error) {
	res, err := r.Client.Pull(ctx, connect.NewRequest(&teletypev1.PullRequest{
		Author:   author.String(),
		AfterSeq: after,
		Limit:    uint32(limit),
	}))
	if err != nil {
		return nil, err
	}
	out := make([]*kb.Entry, 0, len(res.Msg.GetEntries()))
	for _, pb := range res.Msg.GetEntries() {
		e, err := EntryFromProto(pb)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}
