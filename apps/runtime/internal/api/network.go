package api

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
)

// NetworkService exposes membership, pairing and peer status to local surfaces.
type NetworkService struct {
	Peers *peer.Manager
	State *network.State
}

var _ teletypev1connect.NetworkServiceHandler = (*NetworkService)(nil)

const (
	defaultInviteTTL = 15 * time.Minute
	maxInviteTTL     = 24 * time.Hour
)

func (s *NetworkService) GetNetwork(ctx context.Context, _ *connect.Request[teletypev1.GetNetworkRequest]) (*connect.Response[teletypev1.GetNetworkResponse], error) {
	mem, err := s.Peers.Membership(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	self := s.Peers.Self()
	res := &teletypev1.GetNetworkResponse{NetworkId: s.State.ID(), Self: self.String()}
	if url, connected, rerr := s.Peers.RelayStatus(); url != "" {
		res.RelayUrl, res.RelayConnected = url, connected
		if rerr != nil && !connected {
			res.RelayError = rerr.Error()
		}
	}
	for _, m := range mem.Sorted() {
		pm := &teletypev1.Member{
			NodeId:       m.ID.String(),
			Name:         m.Name,
			Addrs:        m.Addrs,
			Relays:       m.Relays,
			Capabilities: m.Capabilities,
			IsSelf:       m.ID == self,
			IsFounder:    m.Founder,
		}
		if !pm.IsSelf {
			st := s.Peers.PeerStatus(m.ID)
			pm.Status = &teletypev1.PeerStatus{Online: st.Online, Addr: st.Addr, LastError: st.LastError}
			if !st.LastSeen.IsZero() {
				pm.Status.LastSeen = timestamppb.New(st.LastSeen)
			}
		}
		res.Members = append(res.Members, pm)
	}
	return connect.NewResponse(res), nil
}

func (s *NetworkService) CreateInvite(ctx context.Context, req *connect.Request[teletypev1.CreateInviteRequest]) (*connect.Response[teletypev1.CreateInviteResponse], error) {
	ttl := time.Duration(req.Msg.GetTtlSeconds()) * time.Second
	switch {
	case ttl == 0:
		ttl = defaultInviteTTL
	case ttl > maxInviteTTL:
		ttl = maxInviteTTL
	}
	code, expires, err := s.Peers.CreateInvite(ctx, ttl)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.CreateInviteResponse{Code: code, ExpiresAt: timestamppb.New(expires)}), nil
}

func (s *NetworkService) JoinNetwork(ctx context.Context, req *connect.Request[teletypev1.JoinNetworkRequest]) (*connect.Response[teletypev1.JoinNetworkResponse], error) {
	networkID, inviter, err := s.Peers.Join(ctx, req.Msg.GetCode())
	switch {
	case err == nil:
		return connect.NewResponse(&teletypev1.JoinNetworkResponse{NetworkId: networkID, Inviter: inviter.String()}), nil
	case errors.Is(err, network.ErrBadInvite), errors.Is(err, network.ErrInviteExpired):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, peer.ErrInviteRejected):
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, peer.ErrAlreadyInNetwork):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, peer.ErrUnreachable):
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return nil, connect.NewError(connect.CodeUnknown, err)
}

func (s *NetworkService) SyncNow(ctx context.Context, _ *connect.Request[teletypev1.SyncNowRequest]) (*connect.Response[teletypev1.SyncNowResponse], error) {
	n, errs := s.Peers.SyncAll(ctx)
	res := &teletypev1.SyncNowResponse{Ingested: uint32(n)}
	for _, err := range errs {
		res.Errors = append(res.Errors, err.Error())
	}
	return connect.NewResponse(res), nil
}
