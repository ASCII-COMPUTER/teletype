package peer

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
)

// relayPrefix marks a relay route in peer addresses and status ("relay:<url>").
const relayPrefix = "relay:"

// directRetryInterval is how often a peer reached through the relay is re-probed on its
// direct addresses, so connections move back to a direct route when one appears.
const directRetryInterval = 5 * time.Minute

// relayURL is the relay this node should use: the node config wins, otherwise the one
// learned from the invite it joined with.
func (m *Manager) relayURL() string {
	if m.cfg.RelayURL != "" {
		return m.cfg.RelayURL
	}
	return m.cfg.State.Relay()
}

// RelayURL is the relay this node uses or would use, connected or not ("" for none).
func (m *Manager) RelayURL() string { return m.relayURL() }

// ensureRelay makes sure a relay client for (url, networkID) is running, and that the
// peer server accepts TLS connections arriving through it. Any client for a different
// relay or network is stopped.
func (m *Manager) ensureRelay(url, networkID string) *relay.Client {
	if url == "" || networkID == "" {
		return nil
	}
	m.relayMu.Lock()
	defer m.relayMu.Unlock()
	if m.relay != nil && m.relay.URL() == url && m.relay.NetworkID() == networkID {
		return m.relay
	}
	if m.relayStop != nil {
		m.relayStop()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	log := m.log.With("relay", url)
	// A hosted relay asks its control plane who may connect; keep it told about the
	// network's membership. (A self-hosted relay has none, and the registrar goes quiet.)
	reg := cloud.NewRegistrar(&cloud.Client{Base: url, NetworkID: networkID, Identity: m.cfg.Identity}, m.cfg.Store, log)
	c := relay.NewClient(relay.Config{
		URL:       url,
		NetworkID: networkID,
		Identity:  m.cfg.Identity,
		Log:       log,
		// Let in as a guest: the control plane doesn't know this node yet.
		OnGuest: reg.Force,
		OnReject: func(r *relay.Rejected) {
			if r.Lasting() {
				log.Warn("the relay refused this node", "reason", r.Message)
			}
		},
	})
	go reg.Run(ctx)
	go c.Run(ctx)
	go func() {
		// The same server (and TLS config) as the direct listener: the relay is just
		// another way for bytes to arrive. Surfaces' streams aren't TLS.
		tlsLn, surfaceLn := split(c.Listener())
		go m.serveRelayedSurfaces(surfaceLn)
		err := m.srv.ServeTLS(tlsLn, "", "")
		if err != nil && ctx.Err() == nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			m.log.Warn("serving relay connections", "err", err)
		}
	}()
	m.relay, m.relayStop, m.registrar = c, cancel, reg
	return c
}

// Cloud returns a client for the relay's control plane and the registrar keeping it
// current, or nils without a relay.
func (m *Manager) Cloud() (*cloud.Client, *cloud.Registrar) {
	m.relayMu.Lock()
	defer m.relayMu.Unlock()
	if m.relay == nil {
		return nil, nil
	}
	return &cloud.Client{Base: m.relay.URL(), NetworkID: m.relay.NetworkID(), Identity: m.cfg.Identity}, m.registrar
}

// RelayRole is what the relay let this node in as ("member", "surface", "guest"), or
// "" without a control plane or a connection.
func (m *Manager) RelayRole() string {
	if c := m.currentRelay(); c != nil {
		return c.Role()
	}
	return ""
}

// kickRegistrar tells the registrar the KB may have changed.
func (m *Manager) kickRegistrar() {
	m.relayMu.Lock()
	reg := m.registrar
	m.relayMu.Unlock()
	if reg != nil {
		reg.Kick()
	}
}

// startRelay connects to the configured relay for the current network, if any.
func (m *Manager) startRelay() {
	m.ensureRelay(m.relayURL(), m.cfg.State.ID())
}

func (m *Manager) currentRelay() *relay.Client {
	m.relayMu.Lock()
	defer m.relayMu.Unlock()
	return m.relay
}

// AdvertisedRelays lists the relays this node can be reached through.
func (m *Manager) AdvertisedRelays() []string { return m.advertisedRelays() }

// advertisedRelays lists the relays other members can reach this node through.
func (m *Manager) advertisedRelays() []string {
	if c := m.currentRelay(); c != nil && c.NetworkID() == m.cfg.State.ID() {
		return []string{c.URL()}
	}
	return nil
}

// RelayStatus reports the relay this node uses and whether it's connected.
func (m *Manager) RelayStatus() (url string, connected bool, lastErr error) {
	c := m.currentRelay()
	if c == nil {
		return "", false, nil
	}
	return c.URL(), c.Connected(), c.LastError()
}

// newRelayPeerState builds a PeerService client whose connections are streams through
// the relay. TLS runs inside the stream, pinned to the peer's key exactly as on a
// direct connection.
func (m *Manager) newRelayPeerState(c *relay.Client, expect identity.NodeID) *peerState {
	addr := relayPrefix
	if c != nil {
		addr += c.URL()
	}
	tr := &http.Transport{
		TLSClientConfig:   ClientConfig(m.cert, expect),
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if c == nil {
				return nil, relay.ErrNotConnected
			}
			return c.Dial(ctx, expect)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 2,
	}
	hc := &http.Client{Transport: tr, Timeout: time.Minute}
	return &peerState{
		Status: Status{Addr: addr},
		// The host is never resolved; the relay stream is the connection.
		client: teletypev1connect.NewPeerServiceClient(hc, "https://relay.invalid"),
		tr:     tr,
	}
}

// stopRelay disconnects from the relay, if connected.
func (m *Manager) stopRelay() {
	m.relayMu.Lock()
	defer m.relayMu.Unlock()
	if m.relayStop != nil {
		m.relayStop()
	}
	m.relay, m.relayStop, m.registrar = nil, nil, nil
}

// candidates orders the routes to try for a member: a fresh LAN address heard by
// discovery, then the last working route, then advertised addresses, then the relay.
// A peer last reached through the relay has its direct addresses re-probed every
// directRetryInterval.
func (m *Manager) candidates(member *network.Member, cachedAddr string) []string {
	var relayRoute string
	if rc := m.currentRelay(); rc != nil && slices.Contains(member.Relays, rc.URL()) {
		relayRoute = relayPrefix + rc.URL()
	}
	var out []string
	if a := m.lanAddr(member.ID); a != "" {
		out = append(out, a)
	}
	if cachedAddr != "" && !slices.Contains(out, cachedAddr) {
		retryDirect := false
		if strings.HasPrefix(cachedAddr, relayPrefix) && len(member.Addrs) > 0 {
			m.mu.Lock()
			if time.Since(m.directTried[member.ID]) >= directRetryInterval {
				m.directTried[member.ID] = time.Now()
				retryDirect = true
			}
			m.mu.Unlock()
		}
		if !retryDirect {
			out = append(out, cachedAddr)
		}
	}
	for _, a := range member.Addrs {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if relayRoute != "" && !slices.Contains(out, relayRoute) {
		out = append(out, relayRoute)
	}
	return out
}

// peerStateFor builds a client for a direct address or a relay route.
func (m *Manager) peerStateFor(addr string, expect identity.NodeID) *peerState {
	if strings.HasPrefix(addr, relayPrefix) {
		rc := m.currentRelay()
		if rc != nil && relayPrefix+rc.URL() != addr {
			rc = nil
		}
		return m.newRelayPeerState(rc, expect)
	}
	return m.newPeerState(addr, expect)
}
