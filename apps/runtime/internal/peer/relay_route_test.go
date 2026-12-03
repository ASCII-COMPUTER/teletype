package peer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/relay/relaytest"
)

// unreachable is advertised by nodes that must be reached through the relay: nothing
// listens on port 1, so direct dials fail immediately.
var unreachable = []string{"127.0.0.1:1"}

func TestPairAndSyncThroughRelay(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()

	a := startNodeWith(t, 1, "server", func(c *Config) { c.Advertise, c.RelayURL = unreachable, srv.URL })
	b := startNodeWith(t, 2, "laptop", func(c *Config) { c.Advertise = unreachable })

	code := invite(t, a)
	if _, _, err := b.m.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	// The joiner learned the relay from the invite and remembers it.
	if got := b.m.cfg.State.Relay(); got != srv.URL {
		t.Fatalf("joiner's relay = %q, want %q", got, srv.URL)
	}
	if st := b.m.PeerStatus(a.m.Self()); !st.Online || !strings.HasPrefix(st.Addr, relayPrefix) {
		t.Fatalf("inviter status = %+v, want online via relay", st)
	}

	for _, n := range []*testNode{a, b} {
		waitFor(t, "membership to converge", func() bool {
			mem, _ := n.m.Membership(ctx)
			mb := mem.Members[b.m.Self()]
			return mem.Has(a.m.Self()) && mb != nil && mb.Name == "laptop" && len(mb.Relays) == 1
		})
	}

	// Writes flow both ways through the relay.
	if _, err := a.store.Append(ctx, "service.deployed", []byte(`{"service":"api"}`)); err != nil {
		t.Fatal(err)
	}
	a.m.NotifyPeers()
	waitFor(t, "a's entry on b", func() bool { return hasEntry(b.store, "service.deployed") })

	if _, err := b.store.Append(ctx, "note", []byte(`{"text":"from laptop"}`)); err != nil {
		t.Fatal(err)
	}
	b.m.NotifyPeers()
	waitFor(t, "b's entry on a", func() bool { return hasEntry(a.store, "note") })
	if st := a.m.PeerStatus(b.m.Self()); !strings.HasPrefix(st.Addr, relayPrefix) {
		t.Fatalf("a reached b via %q, want the relay", st.Addr)
	}

	// The relay restarts; both nodes reconnect and sync resumes.
	srv.Disconnect()
	if _, err := a.store.Append(ctx, "after.restart", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "relay reconnect", func() bool {
		_, ac, _ := a.m.RelayStatus()
		_, bc, _ := b.m.RelayStatus()
		return ac && bc
	})
	waitFor(t, "sync after relay restart", func() bool {
		_, _ = b.m.SyncAll(ctx)
		return hasEntry(b.store, "after.restart")
	})
}

func TestDirectRouteIsPreferred(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()

	a := startNodeWith(t, 1, "server", func(c *Config) { c.RelayURL = srv.URL })
	b := startNode(t, 2, "laptop")
	if _, _, err := b.m.Join(ctx, invite(t, a)); err != nil {
		t.Fatal(err)
	}
	if st := b.m.PeerStatus(a.m.Self()); strings.HasPrefix(st.Addr, relayPrefix) {
		t.Fatalf("joined via %q although a direct address works", st.Addr)
	}
	// The joiner still learned the relay, for when direct routes stop working.
	waitFor(t, "joiner on the relay", func() bool {
		url, connected, _ := b.m.RelayStatus()
		return url == srv.URL && connected
	})
}

func TestJoinWithoutReachableRoute(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()

	a := startNodeWith(t, 1, "server", func(c *Config) { c.Advertise, c.RelayURL = unreachable, srv.URL })
	// b insists on a different relay, so it can't use a's.
	b := startNodeWith(t, 2, "laptop", func(c *Config) { c.Advertise, c.RelayURL = unreachable, "http://127.0.0.1:1" })
	_, _, err := b.m.Join(ctx, invite(t, a))
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Join = %v, want ErrUnreachable", err)
	}
	if b.m.cfg.State.ID() != "" {
		t.Fatal("failed join recorded a network")
	}
	if url, _, _ := b.m.RelayStatus(); url != "" {
		t.Fatalf("failed join left a relay client running (%s)", url)
	}
}

func TestLANSightingBeatsRelay(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()

	a := startNodeWith(t, 1, "server", func(c *Config) { c.Advertise, c.RelayURL = unreachable, srv.URL })
	b := startNodeWith(t, 2, "laptop", func(c *Config) { c.Advertise = unreachable })
	if _, _, err := b.m.Join(ctx, invite(t, a)); err != nil {
		t.Fatal(err)
	}
	if st := b.m.PeerStatus(a.m.Self()); !strings.HasPrefix(st.Addr, relayPrefix) {
		t.Fatalf("expected a relayed join, got %q", st.Addr)
	}

	// A sighting at an address that doesn't answer is tried once, then ignored.
	b.m.onSighting(a.m.Self(), "127.0.0.1:1")
	waitFor(t, "bad LAN address to be backed off", func() bool { return b.m.lanAddr(a.m.Self()) == "" })
	if st := b.m.PeerStatus(a.m.Self()); !strings.HasPrefix(st.Addr, relayPrefix) {
		t.Fatalf("lost the relay route after a bad sighting: %q", st.Addr)
	}

	// A sighting at the real address moves the connection off the relay.
	direct := a.m.Addr().String()
	b.m.onSighting(a.m.Self(), direct)
	waitFor(t, "direct route over LAN", func() bool { return b.m.PeerStatus(a.m.Self()).Addr == direct })
}
