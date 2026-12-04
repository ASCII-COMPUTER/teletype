package peer

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kbwire"
	"github.com/ascii-computer/teletype/apps/runtime/internal/lan"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
)

// Errors from Join.
var (
	ErrAlreadyInNetwork = errors.New("this node is already in a network with other members")
	ErrUnreachable      = errors.New("could not reach the inviting node at any of its addresses")
	ErrInviteRejected   = errors.New("invite rejected")
)

// Config configures a Manager.
type Config struct {
	Identity *identity.Identity
	Store    *kb.Store
	State    *network.State
	// Name is this node's human-friendly name, published in its profile.
	Name string
	// ListenAddr is the peer listener address, e.g. "0.0.0.0:7341".
	ListenAddr string
	// Advertise overrides the addresses published for this node. By default they're
	// derived from the listener and the machine's network interfaces.
	Advertise []string
	// RelayURL, if set, is the relay this node connects to for its network. Otherwise
	// the relay from the invite it joined with is used.
	RelayURL string
	// DisableLAN turns off LAN discovery.
	DisableLAN bool
	// Capabilities are published in this node's profile, for specialist placement.
	Capabilities []string
	// LANGroup overrides the LAN discovery multicast group and port (tests).
	LANGroup netip.AddrPort
	// SyncInterval is how often to sync with every member (default 30s). Notifications
	// trigger syncs in between.
	SyncInterval time.Duration
	Log          *slog.Logger
	// Surfaces serves surface links on the peer port, if set.
	Surfaces SurfaceServer
}

// Status is the last known state of the connection to a peer.
type Status struct {
	Online    bool
	Addr      string
	LastSeen  time.Time
	LastError string
}

type peerState struct {
	Status
	client teletypev1connect.PeerServiceClient
	tr     *http.Transport
}

// Manager runs the peer listener and keeps this node's knowledge base in sync with
// every other member of its network.
type Manager struct {
	cfg     Config
	log     *slog.Logger
	cert    tls.Certificate
	invites *network.Invites

	ln  net.Listener
	srv *http.Server

	mu    sync.Mutex
	peers map[identity.NodeID]*peerState

	wake chan identity.NodeID // zero ID: sync everyone

	// ctx bounds background work started outside Run (e.g. relay clients started by
	// Join). It is cancelled when Run returns.
	ctx    context.Context
	cancel context.CancelFunc

	relayMu   sync.Mutex
	foundMu   sync.Mutex // serializes founding a network
	relay     *relay.Client
	relayStop context.CancelFunc
	registrar *cloud.Registrar

	// directTried records when a relayed peer was last probed on its direct addresses.
	directTried map[identity.NodeID]time.Time

	// LAN discovery, guarded by mu.
	lan     *lan.Discovery
	lanSeen map[identity.NodeID]lanSighting

	// services are extra handlers for members, added with Handle.
	services []service

	plainLn    net.Listener
	surfaceSrv *http.Server
}

// New creates a Manager. Call Listen, then Run.
func New(cfg Config) (*Manager, error) {
	if cfg.SyncInterval == 0 {
		cfg.SyncInterval = 30 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cert, err := Certificate(cfg.Identity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:         cfg,
		log:         cfg.Log,
		cert:        cert,
		invites:     network.NewInvites(),
		peers:       map[identity.NodeID]*peerState{},
		wake:        make(chan identity.NodeID, 64),
		ctx:         ctx,
		cancel:      cancel,
		directTried: map[identity.NodeID]time.Time{},
		lanSeen:     map[identity.NodeID]lanSighting{},
	}, nil
}

// Listen binds the peer listener.
func (m *Manager) Listen() error {
	ln, err := net.Listen("tcp", m.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("peer listener: %w", err)
	}
	// Peers speak TLS; surfaces open WebSockets on the same port.
	m.ln, m.plainLn = split(ln)
	path, h := teletypev1connect.NewPeerServiceHandler(handler{m})
	mux := http.NewServeMux()
	mux.Handle(path, h)
	for _, s := range m.services {
		mux.Handle(s.path, s.h)
	}
	m.srv = &http.Server{
		Handler:           withPeerID(mux),
		TLSConfig:         ServerConfig(m.cert),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(m.log.Handler(), slog.LevelDebug),
	}
	return nil
}

// Addr returns the bound peer listener address.
func (m *Manager) Addr() net.Addr { return m.ln.Addr() }

// Run serves peers and runs the sync loop until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) error {
	if m.ln == nil {
		return errors.New("peer: Run called before Listen")
	}
	defer m.cancel()
	go func() {
		select {
		case <-ctx.Done():
			m.cancel()
		case <-m.ctx.Done():
		}
	}()
	errc := make(chan error, 1)
	go func() { errc <- m.srv.ServeTLS(m.ln, "", "") }()
	m.surfaceSrv = m.serveSurfaceConns(m.plainLn)

	m.startRelay()
	m.startLAN(m.ctx)
	if err := m.PublishProfile(ctx); err != nil {
		m.log.Warn("publishing node profile", "err", err)
	}
	go m.syncLoop(ctx)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = m.srv.Shutdown(shutdownCtx)
	_ = m.surfaceSrv.Shutdown(shutdownCtx)
	m.mu.Lock()
	for _, p := range m.peers {
		p.tr.CloseIdleConnections()
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) syncLoop(ctx context.Context) {
	t := time.NewTicker(m.cfg.SyncInterval)
	defer t.Stop()
	m.SyncAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.SyncAll(ctx)
		case id := <-m.wake:
			m.log.Debug("sync requested", "node", id.Short())
			if id.IsZero() {
				m.SyncAll(ctx)
				continue
			}
			mem, err := m.Membership(ctx)
			if err != nil {
				continue
			}
			if member, ok := mem.Members[id]; ok {
				_, _ = m.syncMember(ctx, member)
			}
		}
	}
}

func (m *Manager) wakeFor(id identity.NodeID) {
	select {
	case m.wake <- id:
	default: // a sync is already queued; the periodic sync will catch up
	}
}

// Membership returns the current network's membership. It's empty if this node isn't
// in a network.
func (m *Manager) Membership(ctx context.Context) (*network.Membership, error) {
	return network.Load(ctx, m.cfg.Store, m.cfg.State.ID())
}

// AdvertisedAddrs returns the peer addresses this node publishes.
func (m *Manager) AdvertisedAddrs() []string {
	if len(m.cfg.Advertise) > 0 {
		return m.cfg.Advertise
	}
	return interfaceAddrs(m.ln.Addr())
}

// interfaceAddrs expands a listener address into dialable addresses. An unspecified
// host (0.0.0.0 / ::) becomes every non-loopback interface address, with loopback last
// so nodes on the same machine can reach each other.
func interfaceAddrs(addr net.Addr) []string {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return []string{addr.String()}
	}
	port := strconv.Itoa(tcp.Port)
	if !tcp.IP.IsUnspecified() {
		return []string{net.JoinHostPort(tcp.IP.String(), port)}
	}
	var out []string
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsLoopback() {
				continue
			}
			if tcp.IP.To4() != nil && ipn.IP.To4() == nil {
				continue // listening on IPv4 only
			}
			out = append(out, net.JoinHostPort(ipn.IP.String(), port))
		}
	}
	return append(out, net.JoinHostPort("127.0.0.1", port))
}

// PublishProfile appends a node.profile entry if this node's name, addresses or
// version changed since its last one.
func (m *Manager) PublishProfile(ctx context.Context) error {
	networkID := m.cfg.State.ID()
	if networkID == "" {
		return nil
	}
	p := network.ProfilePayload{
		NetworkID:    networkID,
		Name:         m.cfg.Name,
		Addrs:        m.AdvertisedAddrs(),
		Relays:       m.advertisedRelays(),
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		Version:      version.String(),
		Capabilities: m.cfg.Capabilities,
	}
	entries, err := m.cfg.Store.ListKinds(ctx, network.KindNodeProfile)
	if err != nil {
		return err
	}
	if prev, ok := network.LatestOwnProfile(entries, m.cfg.Identity.ID(), networkID); ok &&
		prev.Name == p.Name && slices.Equal(prev.Addrs, p.Addrs) && slices.Equal(prev.Relays, p.Relays) &&
		prev.Version == p.Version && slices.Equal(prev.Capabilities, p.Capabilities) &&
		prev.OS == p.OS && prev.Arch == p.Arch {
		return nil
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = m.cfg.Store.Append(ctx, network.KindNodeProfile, payload)
	return err
}

// EnsureNetwork returns this node's network, founding one (and connecting to the
// relay) if it isn't in one yet.
func (m *Manager) EnsureNetwork(ctx context.Context) (string, error) {
	m.foundMu.Lock()
	defer m.foundMu.Unlock()
	if id := m.cfg.State.ID(); id != "" {
		return id, nil
	}
	id, err := network.Found(ctx, m.cfg.Store)
	if err != nil {
		return "", err
	}
	if err := m.cfg.State.Set(id, m.cfg.State.Relay()); err != nil {
		return "", err
	}
	m.log.Info("founded a new network", "network", id)
	m.startRelay()
	m.announceLAN()
	return id, m.PublishProfile(ctx)
}

// CreateInvite returns a one-time invite code. If this node isn't in a network, it
// founds one first.
func (m *Manager) CreateInvite(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	networkID, err := m.EnsureNetwork(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	secret, expires, err := m.invites.New(ttl)
	if err != nil {
		return "", time.Time{}, err
	}
	code, err := network.EncodeInvite(&teletypev1.Invite{
		NetworkId:   networkID,
		Inviter:     m.cfg.Identity.ID().String(),
		Addrs:       m.AdvertisedAddrs(),
		Relays:      m.advertisedRelays(),
		Secret:      secret,
		ExpiresUnix: expires.Unix(),
	})
	return code, expires, err
}

// Join redeems an invite code from another node and joins its network. The inviter's
// direct addresses are tried first, then the relay named in the invite.
func (m *Manager) Join(ctx context.Context, code string) (string, identity.NodeID, error) {
	inv, inviter, err := network.DecodeInvite(code, time.Now())
	if err != nil {
		return "", inviter, err
	}
	if inviter == m.cfg.Identity.ID() {
		return "", inviter, fmt.Errorf("%w: that invite was created by this node", network.ErrBadInvite)
	}
	if current := m.cfg.State.ID(); current != "" {
		mem, err := m.Membership(ctx)
		if err != nil {
			return "", inviter, err
		}
		if current == inv.GetNetworkId() || len(mem.Members) > 1 {
			return "", inviter, ErrAlreadyInNetwork
		}
	}

	// The relay this node will use in the new network: its own configured relay if the
	// inviter is on it too, otherwise the inviter's.
	learned, joinRelay := "", ""
	if relays := inv.GetRelays(); len(relays) > 0 {
		learned = relays[0]
		switch {
		case m.cfg.RelayURL == "":
			joinRelay = learned
		case slices.Contains(relays, m.cfg.RelayURL):
			joinRelay = m.cfg.RelayURL
		}
	}

	req := &teletypev1.RedeemInviteRequest{
		Secret: inv.GetSecret(),
		Name:   m.cfg.Name,
		Addrs:  m.AdvertisedAddrs(),
	}
	var ps *peerState
	var res *connect.Response[teletypev1.RedeemInviteResponse]
	var errs []error
	try := func(p *peerState, label string) (done bool, fatal error) {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, err := p.client.RedeemInvite(attemptCtx, connect.NewRequest(req))
		cancel()
		if err == nil {
			ps, res = p, r
			return true, nil
		}
		p.tr.CloseIdleConnections()
		if code := connect.CodeOf(err); code == connect.CodePermissionDenied || code == connect.CodeFailedPrecondition {
			return false, fmt.Errorf("%w: %s", ErrInviteRejected, remoteMessage(err))
		}
		errs = append(errs, fmt.Errorf("%s: %w", label, err))
		return false, nil
	}
	for _, addr := range inv.GetAddrs() {
		done, fatal := try(m.newPeerState(addr, inviter), addr)
		if fatal != nil {
			return "", inviter, fatal
		}
		if done {
			break
		}
	}
	relayStarted := false
	if res == nil && joinRelay != "" {
		rc := m.ensureRelay(joinRelay, inv.GetNetworkId())
		relayStarted = true
		req.Relays = []string{joinRelay}
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		werr := rc.WaitConnected(waitCtx)
		cancel()
		if werr != nil {
			errs = append(errs, fmt.Errorf("%s%s: %w", relayPrefix, joinRelay, werr))
		} else {
			if _, fatal := try(m.newRelayPeerState(rc, inviter), relayPrefix+joinRelay); fatal != nil {
				m.stopRelay()
				return "", inviter, fatal
			}
		}
	}
	if res == nil {
		if relayStarted {
			m.stopRelay()
		}
		return "", inviter, fmt.Errorf("%w: %w", ErrUnreachable, errors.Join(errs...))
	}
	networkID := res.Msg.GetNetworkId()
	if networkID != inv.GetNetworkId() {
		if relayStarted {
			m.stopRelay()
		}
		return "", inviter, fmt.Errorf("inviter answered for network %s, invite was for %s", networkID, inv.GetNetworkId())
	}
	if err := m.cfg.State.Set(networkID, learned); err != nil {
		return "", inviter, err
	}
	m.log.Info("joined network", "network", networkID, "via", inviter.String(), "route", ps.Addr)
	m.startRelay()

	// Pull the inviter's view of the network (including our own admission) right away,
	// so membership checks work in both directions before the next periodic sync.
	m.mu.Lock()
	m.peers[inviter] = ps
	m.mu.Unlock()
	if _, err := kb.Sync(ctx, m.cfg.Store, kbwire.Remote{Client: ps.client}); err != nil {
		m.log.Warn("initial sync with inviter", "err", err)
	}
	m.markOnline(inviter, ps.Addr, nil)
	if err := m.PublishProfile(ctx); err != nil {
		m.log.Warn("publishing node profile", "err", err)
	}
	m.NotifyPeers()
	// Announce on the LAN only now: members that hear us can verify our membership
	// once we hold the network's entries.
	m.announceLAN()
	return networkID, inviter, nil
}

// SyncAll syncs with every other member. It returns how many entries were ingested
// and any per-peer errors.
func (m *Manager) SyncAll(ctx context.Context) (int, []error) {
	mem, err := m.Membership(ctx)
	if err != nil {
		return 0, []error{err}
	}
	total := 0
	var errs []error
	for _, member := range mem.Sorted() {
		if member.ID == m.cfg.Identity.ID() {
			continue
		}
		n, err := m.syncMember(ctx, member)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", member.Name, member.ID.Short(), err))
		}
	}
	return total, errs
}

// syncMember pulls everything the member has that we don't, trying its last working
// address first and then every published address.
func (m *Manager) syncMember(ctx context.Context, member *network.Member) (int, error) {
	ps, err := m.connect(ctx, member)
	if err != nil {
		m.markOnline(member.ID, "", err)
		m.log.Debug("peer unreachable", "peer", member.Name, "node", member.ID.Short(), "err", err)
		return 0, err
	}
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := kb.Sync(syncCtx, m.cfg.Store, kbwire.Remote{Client: ps.client})
	m.markOnline(member.ID, ps.Addr, err)
	if err != nil {
		m.log.Debug("sync failed", "peer", member.Name, "node", member.ID.Short(), "err", err)
	}
	// Anti-entropy runs both ways: if the peer is missing entries we have, tell it to
	// pull now rather than waiting for its next periodic sync.
	if err == nil {
		if local, lerr := m.cfg.Store.VersionVector(ctx); lerr == nil && kb.Behind(res.Remote, local) {
			m.notify(ps)
		}
	}
	if res.Ingested > 0 {
		m.log.Info("synced knowledge base", "peer", member.Name, "node", member.ID.Short(), "ingested", res.Ingested)
	}
	return res.Ingested, err
}

// connect returns a client for a reachable address of the member, probing addresses
// with a cheap GetStatus call.
func (m *Manager) connect(ctx context.Context, member *network.Member) (*peerState, error) {
	m.mu.Lock()
	cached := m.peers[member.ID]
	cachedAddr := ""
	if cached != nil {
		cachedAddr = cached.Addr
	}
	m.mu.Unlock()

	candidates := m.candidates(member, cachedAddr)
	if len(candidates) == 0 {
		return nil, errors.New("no known addresses")
	}
	var errs []error
	for _, addr := range candidates {
		ps := cached
		if ps == nil || ps.client == nil || cachedAddr != addr {
			ps = m.peerStateFor(addr, member.ID)
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := ps.client.GetStatus(probeCtx, connect.NewRequest(&teletypev1.GetStatusRequest{}))
		cancel()
		if err == nil {
			m.mu.Lock()
			if old := m.peers[member.ID]; old != nil && old != ps {
				old.tr.CloseIdleConnections()
			}
			m.peers[member.ID] = ps
			m.mu.Unlock()
			return ps, nil
		}
		if ps != cached {
			ps.tr.CloseIdleConnections()
		}
		// A member that rejects us is reachable; trying other addresses won't help.
		if connect.CodeOf(err) == connect.CodePermissionDenied {
			return nil, err
		}
		m.lanFailed(member.ID, addr)
		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
	}
	return nil, errors.Join(errs...)
}

func (m *Manager) newPeerState(addr string, expect identity.NodeID) *peerState {
	tr := &http.Transport{
		TLSClientConfig:     ClientConfig(m.cert, expect),
		ForceAttemptHTTP2:   true,
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 2,
	}
	hc := &http.Client{Transport: tr, Timeout: time.Minute}
	return &peerState{
		Status: Status{Addr: addr},
		client: teletypev1connect.NewPeerServiceClient(hc, "https://"+addr),
		tr:     tr,
	}
}

func (m *Manager) markOnline(id identity.NodeID, addr string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps := m.peers[id]
	if ps == nil {
		if err == nil {
			return // nothing to record without a client
		}
		ps = &peerState{tr: &http.Transport{}}
		m.peers[id] = ps
	}
	if err != nil {
		ps.Online = false
		ps.LastError = err.Error()
		return
	}
	ps.Online, ps.LastError, ps.LastSeen = true, "", time.Now()
	if addr != "" {
		ps.Addr = addr
	}
}

// markSeen records an inbound request from a member.
func (m *Manager) markSeen(id identity.NodeID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ps := m.peers[id]; ps != nil {
		ps.LastSeen = time.Now()
	}
}

// PeerStatus returns the last known connection state for a member.
func (m *Manager) PeerStatus(id identity.NodeID) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ps := m.peers[id]; ps != nil {
		return ps.Status
	}
	return Status{}
}

// NotifyPeers tells every online member that this node has new entries, so they pull
// without waiting for the next periodic sync. It returns immediately.
func (m *Manager) NotifyPeers() {
	m.kickRegistrar()
	m.mu.Lock()
	targets := make([]*peerState, 0, len(m.peers))
	for _, ps := range m.peers {
		if ps.Online && ps.client != nil {
			targets = append(targets, ps)
		}
	}
	m.mu.Unlock()
	m.log.Debug("notifying peers", "count", len(targets))
	for _, ps := range targets {
		m.notify(ps)
	}
}

// notify asynchronously asks one peer to pull from us.
func (m *Manager) notify(ps *peerState) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := ps.client.Notify(ctx, connect.NewRequest(&teletypev1.NotifyRequest{})); err != nil {
			m.log.Debug("notify failed", "addr", ps.Addr, "err", err)
		}
	}()
}

// Self returns this node's ID.
func (m *Manager) Self() identity.NodeID { return m.cfg.Identity.ID() }

// remoteMessage extracts the human-readable message from a Connect error.
func remoteMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
