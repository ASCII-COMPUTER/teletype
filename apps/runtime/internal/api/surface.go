package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/push"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// SurfaceService pairs surfaces with this node. It's served on the local API and over
// surface links.
type SurfaceService struct {
	Registry *surface.Registry
	Self     identity.NodeID
	SelfName string
	// Where surfaces can reach this node: its network, peer addresses and relays.
	NetworkID func() string
	// EnsureNetwork founds a network if the node isn't in one, so it joins the relay
	// and a pairing code can offer it. Optional.
	EnsureNetwork func(ctx context.Context) (string, error)
	Addrs         func() []string
	Relays        func() []string

	once     sync.Once
	pairings *network.Invites
}

var _ teletypev1connect.SurfaceServiceHandler = (*SurfaceService)(nil)

func (s *SurfaceService) secrets() *network.Invites {
	s.once.Do(func() { s.pairings = network.NewInvites() })
	return s.pairings
}

func optional[T any](f func() T) T {
	var zero T
	if f == nil {
		return zero
	}
	return f()
}

func (s *SurfaceService) CreatePairing(ctx context.Context, _ *connect.Request[teletypev1.CreatePairingRequest]) (*connect.Response[teletypev1.CreatePairingResponse], error) {
	if s.EnsureNetwork != nil {
		if _, err := s.EnsureNetwork(ctx); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	addrs, relays := optional(s.Addrs), optional(s.Relays)
	if len(addrs) == 0 && len(relays) == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node has no address a device could reach"))
	}
	secret, expires, err := s.secrets().New(surface.PairingTTL)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	code, err := surface.EncodePairing(&teletypev1.SurfacePairing{
		NodeId:      s.Self.String(),
		NodeName:    s.SelfName,
		NetworkId:   optional(s.NetworkID),
		Addrs:       addrs,
		Relays:      relays,
		Secret:      secret,
		ExpiresUnix: expires.Unix(),
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.CreatePairingResponse{Code: code, ExpiresAt: timestamppb.New(expires)}), nil
}

func (s *SurfaceService) ListSurfaces(ctx context.Context, _ *connect.Request[teletypev1.ListSurfacesRequest]) (*connect.Response[teletypev1.ListSurfacesResponse], error) {
	list, err := s.Registry.List(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	caller := surface.RemoteKey(ctx)
	res := &teletypev1.ListSurfacesResponse{}
	for _, sf := range list {
		pb := surfaceProto(sf)
		pb.Current = caller != nil && bytes.Equal(caller, sf.Key)
		res.Surfaces = append(res.Surfaces, pb)
	}
	return connect.NewResponse(res), nil
}

func (s *SurfaceService) RevokeSurface(ctx context.Context, req *connect.Request[teletypev1.RevokeSurfaceRequest]) (*connect.Response[teletypev1.RevokeSurfaceResponse], error) {
	if _, ok := s.Registry.Get(ctx, req.Msg.GetId()); !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no paired device with that ID"))
	}
	if err := s.Registry.Revoke(ctx, req.Msg.GetId()); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.RevokeSurfaceResponse{}), nil
}

func (s *SurfaceService) Pair(ctx context.Context, req *connect.Request[teletypev1.PairRequest]) (*connect.Response[teletypev1.PairResponse], error) {
	key := surface.RemoteKey(ctx)
	if key == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("pairing only works over a surface link"))
	}
	id, err := surface.ParseID(req.Msg.GetSurfaceId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if x, _ := surface.PublicKey(id); !bytes.Equal(x, key) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("surface_id isn't the key this link was opened with"))
	}
	if !s.secrets().Redeem(req.Msg.GetSecret(), time.Now()) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("this pairing code is invalid, used or expired; make a new one"))
	}
	sf, err := s.Registry.Pair(ctx, id, key, req.Msg.GetName(), req.Msg.GetPlatform())
	switch {
	case errors.Is(err, surface.ErrRevoked):
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	case err != nil:
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	pb := surfaceProto(sf)
	pb.Current = true
	return connect.NewResponse(&teletypev1.PairResponse{
		NodeId: s.Self.String(), NodeName: s.SelfName, NetworkId: optional(s.NetworkID), Surface: pb,
	}), nil
}

func (s *SurfaceService) SetPush(ctx context.Context, req *connect.Request[teletypev1.SetPushRequest]) (*connect.Response[teletypev1.SetPushResponse], error) {
	key := surface.RemoteKey(ctx)
	if key == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("only a paired device can register for push notifications"))
	}
	sf, ok := s.Registry.Lookup(ctx, key)
	if !ok {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("this device isn't paired"))
	}
	service, token := req.Msg.GetService(), strings.TrimSpace(req.Msg.GetToken())
	if token != "" {
		if service != push.ServiceExpo {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown push service %q", service))
		}
		if !push.ValidExpoToken(token) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("that isn't an Expo push token"))
		}
	}
	if err := s.Registry.SetPush(ctx, sf.ID, service, token); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&teletypev1.SetPushResponse{}), nil
}

func surfaceProto(s surface.Surface) *teletypev1.Surface {
	return &teletypev1.Surface{
		Id: s.ID, Name: s.Name, Platform: s.Platform,
		PairedBy: s.PairedBy.String(), PairedAt: timestamppb.New(s.PairedAt),
		Push: s.PushToken != "",
	}
}

// NewSurfaceHandler serves the node's API to surfaces over surface links: the same
// services as the local API, to paired surfaces only. An unpaired surface may only
// call Pair.
func NewSurfaceHandler(node *NodeService, knowledge *KnowledgeService, network *NetworkService, agents *AgentService, threads *ThreadService, surfaces *SurfaceService) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(teletypev1connect.NewNodeServiceHandler(node))
	mux.Handle(teletypev1connect.NewKnowledgeServiceHandler(knowledge))
	if network != nil {
		mux.Handle(teletypev1connect.NewNetworkServiceHandler(network))
	}
	if agents != nil {
		mux.Handle(teletypev1connect.NewAgentServiceHandler(agents))
	}
	if threads != nil {
		mux.Handle(teletypev1connect.NewThreadServiceHandler(threads))
	}
	mux.Handle(teletypev1connect.NewSurfaceServiceHandler(surfaces))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := surface.RemoteKey(r.Context())
		if _, ok := surfaces.Registry.Lookup(r.Context(), key); !ok && r.URL.Path != teletypev1connect.SurfaceServicePairProcedure {
			// A Connect error, which clients read for unary and streaming calls alike.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":    "permission_denied",
				"message": "this device isn't paired with the network (or was unpaired); pair it again",
			})
			return
		}
		mux.ServeHTTP(w, r)
	})
}
