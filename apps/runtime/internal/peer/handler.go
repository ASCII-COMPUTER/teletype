package peer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kbwire"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
)

// handler implements PeerService for other nodes.
type handler struct{ m *Manager }

var _ teletypev1connect.PeerServiceHandler = handler{}

const maxPullLimit = 1000

// requireMember returns the caller's node ID if it's a member of this node's network.
func (h handler) requireMember(ctx context.Context) (identity.NodeID, error) {
	caller, ok := PeerFromContext(ctx)
	if !ok {
		return caller, connect.NewError(connect.CodeUnauthenticated, errors.New("no peer identity"))
	}
	m, err := h.m.Membership(ctx)
	if err != nil {
		return caller, connect.NewError(connect.CodeInternal, err)
	}
	if !m.Has(caller) {
		return caller, connect.NewError(connect.CodePermissionDenied, errors.New("not a member of this network"))
	}
	return caller, nil
}

func (h handler) RedeemInvite(ctx context.Context, req *connect.Request[teletypev1.RedeemInviteRequest]) (*connect.Response[teletypev1.RedeemInviteResponse], error) {
	caller, ok := PeerFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no peer identity"))
	}
	networkID := h.m.cfg.State.ID()
	if networkID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node is not in a network"))
	}
	if !h.m.invites.Redeem(req.Msg.GetSecret(), time.Now()) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("invalid, used or expired invite"))
	}
	mem, err := h.m.Membership(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !mem.Has(caller) {
		payload, err := json.Marshal(network.MemberAddedPayload{
			NetworkID: networkID,
			Node:      caller.String(),
			Name:      truncate(req.Msg.GetName(), 64),
			Addrs:     limitAddrs(req.Msg.GetAddrs()),
			Relays:    limitAddrs(req.Msg.GetRelays()),
		})
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if _, err := h.m.cfg.Store.Append(ctx, network.KindMemberAdded, payload); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		h.m.log.Info("node joined the network", "node", caller.String(), "name", req.Msg.GetName())
	}
	// Tell the rest of the network about the new member.
	h.m.NotifyPeers()
	return connect.NewResponse(&teletypev1.RedeemInviteResponse{NetworkId: networkID}), nil
}

func (h handler) GetStatus(ctx context.Context, _ *connect.Request[teletypev1.GetStatusRequest]) (*connect.Response[teletypev1.GetStatusResponse], error) {
	caller, err := h.requireMember(ctx)
	if err != nil {
		return nil, err
	}
	h.m.markSeen(caller)
	vv, err := h.m.cfg.Store.VersionVector(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	total, err := h.m.cfg.Store.Count(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.GetStatusResponse{
		VersionVector: kbwire.VersionVectorToProto(vv),
		TotalEntries:  total,
	}), nil
}

func (h handler) Pull(ctx context.Context, req *connect.Request[teletypev1.PullRequest]) (*connect.Response[teletypev1.PullResponse], error) {
	if _, err := h.requireMember(ctx); err != nil {
		return nil, err
	}
	author, err := identity.ParseNodeID(req.Msg.GetAuthor())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 || limit > maxPullLimit {
		limit = maxPullLimit
	}
	entries, err := h.m.cfg.Store.EntriesAfter(ctx, author, req.Msg.GetAfterSeq(), limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.PullResponse{Entries: kbwire.EntriesToProto(entries)}), nil
}

func (h handler) Notify(ctx context.Context, _ *connect.Request[teletypev1.NotifyRequest]) (*connect.Response[teletypev1.NotifyResponse], error) {
	caller, err := h.requireMember(ctx)
	if err != nil {
		return nil, err
	}
	h.m.markSeen(caller)
	h.m.wakeFor(caller)
	return connect.NewResponse(&teletypev1.NotifyResponse{}), nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func limitAddrs(addrs []string) []string {
	const maxAddrs, maxLen = 16, 128
	out := make([]string, 0, min(len(addrs), maxAddrs))
	for _, a := range addrs {
		if len(out) == maxAddrs {
			break
		}
		if a != "" && len(a) <= maxLen {
			out = append(out, a)
		}
	}
	return out
}
