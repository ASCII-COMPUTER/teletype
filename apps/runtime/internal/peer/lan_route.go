package peer

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/lan"
)

const (
	// lanFresh is how long a LAN sighting stays usable without another beacon.
	lanFresh = 2 * time.Minute
	// lanBackoff is how long a LAN address that failed to connect is ignored, so an
	// address that's heard but not reachable (e.g. a firewall) doesn't cost every sync
	// a dial timeout.
	lanBackoff = 5 * time.Minute
)

type lanSighting struct {
	addr     string
	seen     time.Time
	failedAt time.Time
}

// startLAN starts LAN discovery unless it's disabled.
func (m *Manager) startLAN(ctx context.Context) {
	if m.cfg.DisableLAN {
		return
	}
	port, err := netip.ParseAddrPort(m.ln.Addr().String())
	if err != nil {
		m.log.Warn("lan discovery disabled", "err", err)
		return
	}
	d := lan.New(lan.Config{
		Self:       m.cfg.Identity.ID(),
		NetworkID:  m.cfg.State.ID,
		PeerPort:   port.Port(),
		OnSighting: m.onSighting,
		Group:      m.cfg.LANGroup,
		Log:        m.log,
	})
	m.mu.Lock()
	m.lan = d
	m.mu.Unlock()
	go d.Run(ctx)
}

// announceLAN beacons soon, e.g. after joining a network.
func (m *Manager) announceLAN() {
	m.mu.Lock()
	d := m.lan
	m.mu.Unlock()
	if d != nil {
		d.Announce()
	}
}

// onSighting records a member heard on the LAN, and syncs with it right away if
// that's likely to give a better route than the current one.
func (m *Manager) onSighting(id identity.NodeID, addr string) {
	mem, err := m.Membership(m.ctx)
	if err != nil || !mem.Has(id) {
		return
	}
	now := time.Now()
	m.mu.Lock()
	s := m.lanSeen[id]
	if s.addr != addr {
		s = lanSighting{addr: addr}
	}
	s.seen = now
	m.lanSeen[id] = s
	usable := now.Sub(s.failedAt) >= lanBackoff
	wake := false
	if ps := m.peers[id]; usable && (ps == nil || !ps.Online || strings.HasPrefix(ps.Addr, relayPrefix)) {
		wake = true
	}
	m.mu.Unlock()
	m.log.Debug("lan sighting", "node", id.Short(), "addr", addr, "usable", usable, "sync", wake)
	if wake {
		m.wakeFor(id)
	}
}

// lanAddr returns a fresh, usable LAN address for id, or "".
func (m *Manager) lanAddr(id identity.NodeID) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.lanSeen[id]
	now := time.Now()
	if !ok || now.Sub(s.seen) > lanFresh || now.Sub(s.failedAt) < lanBackoff {
		return ""
	}
	return s.addr
}

// lanFailed notes that connecting to a LAN address failed.
func (m *Manager) lanFailed(id identity.NodeID, addr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.lanSeen[id]; ok && s.addr == addr {
		s.failedAt = time.Now()
		m.lanSeen[id] = s
	}
}
