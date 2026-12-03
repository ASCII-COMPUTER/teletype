package peer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// ErrNotMember is returned when dialing a node that isn't in this node's network.
var ErrNotMember = errors.New("not a member of this network")

type service struct {
	path string
	h    http.Handler
}

// Handle serves h to member nodes on the peer listener, under path (a Connect service
// path). Callers that aren't members get 403. Call it before Listen.
func (m *Manager) Handle(path string, h http.Handler) {
	m.services = append(m.services, service{path: path, h: m.membersOnly(h)})
}

// membersOnly admits only authenticated members of this node's network. Handlers can
// read the caller with PeerFromContext.
func (m *Manager) membersOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := PeerFromContext(r.Context())
		if !ok {
			http.Error(w, "no peer identity", http.StatusUnauthorized)
			return
		}
		mem, err := m.Membership(r.Context())
		if err != nil {
			http.Error(w, "membership unavailable", http.StatusInternalServerError)
			return
		}
		if !mem.Has(id) {
			http.Error(w, ErrNotMember.Error(), http.StatusForbidden)
			return
		}
		m.markSeen(id)
		h.ServeHTTP(w, r)
	})
}

// Dial returns an HTTP client and base URL for calling services a member serves with
// Handle. The connection is the peer link (direct or relayed, TLS pinned to the
// member's key). The client has no timeout, so it suits streams: bound calls with
// their contexts.
func (m *Manager) Dial(ctx context.Context, id identity.NodeID) (*http.Client, string, error) {
	if id == m.Self() {
		return nil, "", errors.New("dialing self")
	}
	addr, tr, ok := m.liveRoute(id)
	if !ok {
		mem, err := m.Membership(ctx)
		if err != nil {
			return nil, "", err
		}
		member, ok := mem.Members[id]
		if !ok {
			return nil, "", ErrNotMember
		}
		ps, err := m.connect(ctx, member)
		if err != nil {
			m.markOnline(id, "", err)
			return nil, "", fmt.Errorf("can't reach %s: %w", nameOr(member.Name, id), err)
		}
		m.mu.Lock()
		addr, tr = ps.Addr, ps.tr
		m.mu.Unlock()
		m.markOnline(id, addr, nil)
	}
	base := "https://" + addr
	if strings.HasPrefix(addr, relayPrefix) {
		// The host is never resolved; the relay stream is the connection.
		base = "https://relay.invalid"
	}
	return &http.Client{Transport: tr}, base, nil
}

// liveRoute returns the cached route to a member that is currently online.
func (m *Manager) liveRoute(id identity.NodeID) (string, *http.Transport, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps := m.peers[id]
	if ps == nil || ps.client == nil || !ps.Online || ps.tr == nil {
		return "", nil, false
	}
	return ps.Addr, ps.tr, true
}

func nameOr(name string, id identity.NodeID) string {
	if name != "" {
		return name
	}
	return id.Short()
}
