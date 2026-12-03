package kbwire

import (
	"context"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// StatusPuller is the part of an API client that replication needs. Both the local
// KnowledgeService client and the node-to-node PeerService client satisfy it.
type StatusPuller interface {
	GetStatus(context.Context, *connect.Request[teletypev1.GetStatusRequest]) (*connect.Response[teletypev1.GetStatusResponse], error)
	Pull(context.Context, *connect.Request[teletypev1.PullRequest]) (*connect.Response[teletypev1.PullResponse], error)
}

// Remote adapts another node's API into a kb.Source, so kb.Sync can pull from it over
// any route.
type Remote struct {
	Client StatusPuller
}

var _ kb.Source = Remote{}

func (r Remote) VersionVector(ctx context.Context) (map[identity.NodeID]uint64, error) {
	res, err := r.Client.GetStatus(ctx, connect.NewRequest(&teletypev1.GetStatusRequest{}))
	if err != nil {
		return nil, err
	}
	return VersionVectorFromProto(res.Msg.GetVersionVector())
}

func (r Remote) EntriesAfter(ctx context.Context, author identity.NodeID, after uint64, limit int) ([]*kb.Entry, error) {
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
