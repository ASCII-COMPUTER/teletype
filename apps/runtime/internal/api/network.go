package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/backup"
	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
)

// NetworkService exposes membership, pairing and peer status to local surfaces.
type NetworkService struct {
	Peers *peer.Manager
	State *network.State
	// Backups may be nil (backups are then unavailable).
	Backups *backup.Service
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

// GetPlan asks the hosted relay's control plane about this network's plan.
func (s *NetworkService) GetPlan(ctx context.Context, _ *connect.Request[teletypev1.GetPlanRequest]) (*connect.Response[teletypev1.GetPlanResponse], error) {
	client, reg := s.Peers.Cloud()
	if client == nil {
		return connect.NewResponse(&teletypev1.GetPlanResponse{}), nil
	}
	res := &teletypev1.GetPlanResponse{RelayUrl: client.Base, RelayRole: s.Peers.RelayRole()}
	if reg != nil {
		at, _, err, noCloud := reg.Status()
		if noCloud {
			return connect.NewResponse(res), nil // a relay of its own: no plan, no limits
		}
		if !at.IsZero() {
			res.RegisteredAt = timestamppb.New(at)
		}
		if err != nil {
			res.RegisterError = err.Error()
		}
	}
	plan, err := client.Plan(ctx)
	if err != nil {
		var ce *cloud.Error
		if errors.As(err, &ce) {
			switch {
			case ce.Status == http.StatusNotFound && ce.Code == "":
				return connect.NewResponse(res), nil
			case ce.Code == "unknown_network" || ce.Code == "not_a_member":
				if reg != nil {
					reg.Force()
				}
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("the relay's control plane doesn't know this network's membership yet; this node is telling it now, so try again shortly"))
			}
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("asking the relay's control plane: %w", err))
	}
	res.Hosted = true
	res.Plan, res.Status = plan.Plan, plan.Status
	res.RelayNodesFree = uint32(max(plan.RelayNodes.Free, 0))
	res.RelayNodesPaid = uint32(max(plan.RelayNodes.Paid, 0))
	res.RelayNodesAllowed = uint32(max(plan.RelayNodes.Allowed, 0))
	res.RelayNodesUsed = uint32(max(plan.RelayNodes.Used, 0))
	res.SeatIdleDays = uint32(max(plan.SeatIdleDays, 0))
	res.BillingAvailable, res.Subscribed = plan.Billing.Available, plan.Billing.Subscribed
	names := map[string]string{}
	if mem, err := s.Peers.Membership(ctx); err == nil {
		for id, m := range mem.Members {
			names[id.String()] = m.Name
		}
	}
	for _, seat := range plan.Seats {
		res.Seats = append(res.Seats, &teletypev1.RelaySeat{
			NodeId:   seat.Node,
			Name:     names[seat.Node],
			Since:    timestamppb.New(time.Unix(seat.Since, 0)),
			LastSeen: timestamppb.New(time.Unix(seat.LastSeen, 0)),
			Active:   seat.Active,
		})
	}
	return connect.NewResponse(res), nil
}

// ReleaseRelaySeat frees a member's relay seat.
func (s *NetworkService) ReleaseRelaySeat(ctx context.Context, req *connect.Request[teletypev1.ReleaseRelaySeatRequest]) (*connect.Response[teletypev1.ReleaseRelaySeatResponse], error) {
	client, _ := s.Peers.Cloud()
	if client == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node doesn't use a relay"))
	}
	if _, err := identity.ParseNodeID(req.Msg.GetNodeId()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := client.ReleaseSeat(ctx, req.Msg.GetNodeId()); err != nil {
		var ce *cloud.Error
		if errors.As(err, &ce) && ce.Status == http.StatusNotFound && ce.Code == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this relay has no plan or seats"))
		}
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&teletypev1.ReleaseRelaySeatResponse{}), nil
}

// maxPaidSeats matches the control plane's limit.
const maxPaidSeats = 1000

// BuyRelaySeats sets the network's paid relay seats: a checkout, or a changed subscription.
func (s *NetworkService) BuyRelaySeats(ctx context.Context, req *connect.Request[teletypev1.BuyRelaySeatsRequest]) (*connect.Response[teletypev1.BuyRelaySeatsResponse], error) {
	client, reg := s.Peers.Cloud()
	if client == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node doesn't use a relay; direct and LAN routes are free"))
	}
	n := req.Msg.GetPaidSeats()
	if n < 1 || n > maxPaidSeats {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("paid seats must be from 1 to %d", maxPaidSeats))
	}
	up, err := client.BuySeats(ctx, int(n))
	if err != nil {
		return nil, billingError(err, reg)
	}
	return connect.NewResponse(&teletypev1.BuyRelaySeatsResponse{CheckoutUrl: up.URL, Changed: up.Changed}), nil
}

// GetBillingPortal returns a link to the network's billing portal.
func (s *NetworkService) GetBillingPortal(ctx context.Context, req *connect.Request[teletypev1.GetBillingPortalRequest]) (*connect.Response[teletypev1.GetBillingPortalResponse], error) {
	client, reg := s.Peers.Cloud()
	if client == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node doesn't use a relay"))
	}
	u, err := client.BillingPortal(ctx, req.Msg.GetReturnUrl())
	if err != nil {
		return nil, billingError(err, reg)
	}
	return connect.NewResponse(&teletypev1.GetBillingPortalResponse{Url: u}), nil
}

// billingError turns the control plane's billing errors into API errors.
func billingError(err error, reg *cloud.Registrar) error {
	var ce *cloud.Error
	if !errors.As(err, &ce) {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("asking the relay's control plane: %w", err))
	}
	switch {
	case ce.Status == http.StatusNotFound && ce.Code == "":
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this relay has no plan: a relay of your own is unlimited"))
	case ce.Code == "no_billing":
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this relay doesn't sell seats"))
	case ce.Code == "no_subscription":
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this network has never paid for seats; buy some with `teletype plan buy N`"))
	case ce.Code == "unknown_network" || ce.Code == "not_a_member":
		if reg != nil {
			reg.Force()
		}
		return connect.NewError(connect.CodeUnavailable, errors.New("the relay's control plane doesn't know this network's membership yet; this node is telling it now, so try again shortly"))
	case ce.Status == http.StatusBadRequest:
		return connect.NewError(connect.CodeInvalidArgument, ce)
	}
	return connect.NewError(connect.CodeUnavailable, ce)
}

// GetBackups reports the network's encrypted backups.
func (s *NetworkService) GetBackups(ctx context.Context, _ *connect.Request[teletypev1.GetBackupsRequest]) (*connect.Response[teletypev1.GetBackupsResponse], error) {
	if s.Backups == nil {
		return connect.NewResponse(&teletypev1.GetBackupsResponse{}), nil
	}
	st, err := s.Backups.Status(ctx)
	if err != nil {
		return nil, s.backupError(err)
	}
	res := &teletypev1.GetBackupsResponse{Available: st.Available, ThisNode: st.ThisNode}
	if st.LastErr != nil {
		res.LastError = st.LastErr.Error()
	}
	if c := st.Cloud; c != nil {
		res.Enabled = c.VaultID != ""
		res.Keep = uint32(max(c.Keep, 0))
		res.QuotaBytes = uint64(max(c.QuotaBytes, 0))
		res.UsedBytes = uint64(max(c.UsedBytes, 0))
		names := s.memberNames(ctx)
		for _, b := range c.Backups {
			res.Backups = append(res.Backups, backupToProto(b, names))
		}
	}
	return connect.NewResponse(res), nil
}

// EnableBackups turns backups on, making a recovery code or joining with one.
func (s *NetworkService) EnableBackups(ctx context.Context, req *connect.Request[teletypev1.EnableBackupsRequest]) (*connect.Response[teletypev1.EnableBackupsResponse], error) {
	if s.Backups == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("backups aren't available on this node"))
	}
	code, err := s.Backups.Enable(ctx, req.Msg.GetRecoveryCode(), req.Msg.GetReplace())
	if err != nil {
		return nil, s.backupError(err)
	}
	return connect.NewResponse(&teletypev1.EnableBackupsResponse{RecoveryCode: code}), nil
}

// DisableBackups turns backups off for the network and deletes them.
func (s *NetworkService) DisableBackups(ctx context.Context, _ *connect.Request[teletypev1.DisableBackupsRequest]) (*connect.Response[teletypev1.DisableBackupsResponse], error) {
	if s.Backups == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("backups aren't available on this node"))
	}
	if err := s.Backups.Disable(ctx); err != nil {
		return nil, s.backupError(err)
	}
	return connect.NewResponse(&teletypev1.DisableBackupsResponse{}), nil
}

// BackUpNow takes and uploads a snapshot.
func (s *NetworkService) BackUpNow(ctx context.Context, _ *connect.Request[teletypev1.BackUpNowRequest]) (*connect.Response[teletypev1.BackUpNowResponse], error) {
	if s.Backups == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("backups aren't available on this node"))
	}
	info, err := s.Backups.BackUpNow(ctx)
	if err != nil {
		return nil, s.backupError(err)
	}
	return connect.NewResponse(&teletypev1.BackUpNowResponse{Backup: backupToProto(*info, s.memberNames(ctx))}), nil
}

// RestoreBackup adds the entries of the backups a recovery code opens to this node's KB.
func (s *NetworkService) RestoreBackup(ctx context.Context, req *connect.Request[teletypev1.RestoreBackupRequest]) (*connect.Response[teletypev1.RestoreBackupResponse], error) {
	if s.Backups == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("backups aren't available on this node"))
	}
	relay := req.Msg.GetRelayUrl()
	if relay == "" {
		relay = s.Peers.RelayURL()
	}
	if relay == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("which relay has the backups? This node has none set; pass its URL"))
	}
	res, err := backup.Restore(ctx, s.Backups.Store, relay, req.Msg.GetRecoveryCode(), s.State.ID())
	if err != nil {
		return nil, s.backupError(err)
	}
	if res.New > 0 {
		s.Peers.NotifyPeers()
	}
	return connect.NewResponse(&teletypev1.RestoreBackupResponse{
		Snapshots:  uint32(res.Snapshots),
		Entries:    uint64(max(res.Entries, 0)),
		NewEntries: uint64(max(res.New, 0)),
		NetworkId:  res.NetworkID,
	}), nil
}

func (s *NetworkService) memberNames(ctx context.Context) map[string]string {
	names := map[string]string{}
	if mem, err := s.Peers.Membership(ctx); err == nil {
		for id, m := range mem.Members {
			names[id.String()] = m.Name
		}
	}
	return names
}

func backupToProto(b cloud.BackupInfo, names map[string]string) *teletypev1.Backup {
	return &teletypev1.Backup{
		Name:      b.Name,
		CreatedAt: timestamppb.New(time.Unix(b.CreatedAt, 0)),
		Size:      uint64(max(b.Size, 0)),
		NodeId:    b.Node,
		NodeName:  names[b.Node],
		Entries:   uint64(max(b.Entries, 0)),
	}
}

// backupError turns backup errors into API errors.
func (s *NetworkService) backupError(err error) error {
	switch {
	case errors.Is(err, backup.ErrBadCode):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, backup.ErrNoRelay), errors.Is(err, backup.ErrNoNet), errors.Is(err, backup.ErrNoCloud),
		errors.Is(err, backup.ErrOff), errors.Is(err, backup.ErrOtherNetwork), errors.Is(err, backup.ErrNotOurs):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	var ce *cloud.Error
	if errors.As(err, &ce) {
		switch ce.Code {
		case "vault_exists", "vault_taken", "vault_mismatch", "no_vault", "too_large":
			return connect.NewError(connect.CodeFailedPrecondition, ce)
		case "too_soon":
			return connect.NewError(connect.CodeResourceExhausted, ce)
		case "unknown_network", "not_a_member":
			_, reg := s.Peers.Cloud()
			return billingError(err, reg)
		}
		if ce.Status == 400 {
			return connect.NewError(connect.CodeInvalidArgument, ce)
		}
		return connect.NewError(connect.CodeUnavailable, ce)
	}
	return connect.NewError(connect.CodeUnavailable, err)
}
