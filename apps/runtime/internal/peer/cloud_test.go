package peer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay/relaytest"
)

// controlPlane is a small stand-in for apps/cloud: it derives membership from the
// entries nodes send and gives members relay seats, up to a limit.
type controlPlane struct {
	t     *testing.T
	seats int

	mu      sync.Mutex
	entries map[string][]*kb.Entry // by network
	kinds   map[string]bool        // every kind ever sent
	seated  []identity.NodeID
}

func (c *controlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/membership") {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"code":"not_found"}`))
		return
	}
	network := strings.Split(strings.TrimPrefix(r.URL.Path, cloud.PathPrefix+"networks/"), "/")[0]
	body, _ := io.ReadAll(r.Body)
	var in struct{ Entries []cloud.Entry }
	if err := json.Unmarshal(body, &in); err != nil {
		c.t.Errorf("membership body: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range in.Entries {
		e, err := cloud.DecodeEntry(w)
		if err != nil || e.Verify() != nil {
			c.t.Errorf("bad entry %+v", w)
			continue
		}
		c.kinds[e.Kind] = true
		c.entries[network] = append(c.entries[network], e)
	}
	json.NewEncoder(w).Encode(cloud.Registered{NetworkID: network})
}

func (c *controlPlane) admit(netID string, node identity.NodeID) relaytest.Admission {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !network.Derive(c.entries[netID], netID).Has(node) {
		return relaytest.Admission{Role: "guest"}
	}
	for _, s := range c.seated {
		if s == node {
			return relaytest.Admission{Role: "member"}
		}
	}
	if len(c.seated) >= c.seats {
		return relaytest.Admission{Status: http.StatusPaymentRequired, Code: "relay_limit", Message: "this network's plan covers 1 relay node"}
	}
	c.seated = append(c.seated, node)
	return relaytest.Admission{Role: "member"}
}

func TestRelayAsksTheControlPlane(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()
	cp := &controlPlane{t: t, seats: 1, entries: map[string][]*kb.Entry{}, kinds: map[string]bool{}}
	srv.SetCloud(cp)
	srv.SetAdmit(cp.admit)

	a := startNodeWith(t, 1, "server", func(c *Config) { c.Advertise, c.RelayURL = unreachable, srv.URL })
	b := startNodeWith(t, 2, "laptop", func(c *Config) { c.Advertise = unreachable })

	// a founds the network with its first invite and connects to the relay; its
	// registrar tells the control plane, which then knows a as a member (a may have
	// connected as a guest just before).
	code := invite(t, a)
	waitFor(t, "a registered", func() bool {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		return network.Derive(cp.entries[a.m.cfg.State.ID()], a.m.cfg.State.ID()).Has(a.m.Self())
	})

	// a holds the network's one relay seat.
	cp.mu.Lock()
	cp.seated = []identity.NodeID{a.m.Self()}
	cp.mu.Unlock()

	// b joins through the relay as a guest; the admission reaches the control plane.
	if _, _, err := b.m.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	netID := a.m.cfg.State.ID()
	waitFor(t, "b's admission registered", func() bool {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		return network.Derive(cp.entries[netID], netID).Has(b.m.Self())
	})
	cp.mu.Lock()
	for k := range cp.kinds {
		if k != network.KindCreated && k != network.KindMemberAdded {
			t.Errorf("sent a %s entry", k)
		}
	}
	cp.mu.Unlock()

	// After a relay restart both reconnect as known members: a has the seat, so b is
	// refused, and says why.
	srv.Disconnect()
	waitFor(t, "a back as a member", func() bool { return a.m.RelayRole() == "member" })
	waitFor(t, "b refused", func() bool {
		_, connected, err := b.m.RelayStatus()
		return !connected && err != nil && strings.Contains(err.Error(), "covers 1 relay node")
	})

	// Without a relay there's no control plane to ask.
	c := startNode(t, 3, "desk")
	if client, reg := c.m.Cloud(); client != nil || reg != nil {
		t.Errorf("a node without a relay has a cloud client")
	}
	if client, reg := a.m.Cloud(); client == nil || reg == nil || client.NetworkID != netID {
		t.Errorf("Cloud() = %v, %v", client, reg)
	}
}
