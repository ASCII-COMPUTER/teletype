package peer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
)

type testNode struct {
	m     *Manager
	store *kb.Store
}

func startNode(t *testing.T, seed byte, name string) *testNode {
	t.Helper()
	return startNodeWith(t, seed, name, nil)
}

// startNodeWith is startNode with a hook to adjust the config.
func startNodeWith(t *testing.T, seed byte, name string, adjust func(*Config)) *testNode {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	state, err := network.LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Identity:     ident,
		Store:        store,
		State:        state,
		Name:         name,
		ListenAddr:   "127.0.0.1:0",
		SyncInterval: time.Hour, // tests drive syncs explicitly or via notifications
		DisableLAN:   true,      // enabled explicitly by LAN tests
		Log:          testLogger(),
	}
	if adjust != nil {
		adjust(&cfg)
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		store.Close()
	})
	return &testNode{m: m, store: store}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func hasEntry(s *kb.Store, kind string) bool {
	entries, _ := s.List(context.Background(), kb.Filter{Kind: kind, Limit: 1})
	return len(entries) > 0
}

func invite(t *testing.T, n *testNode) string {
	t.Helper()
	code, _, err := n.m.CreateInvite(context.Background(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestPairAndSync(t *testing.T) {
	ctx := context.Background()
	a, b := startNode(t, 1, "server"), startNode(t, 2, "laptop")

	networkID, inviter, err := b.m.Join(ctx, invite(t, a))
	if err != nil {
		t.Fatal(err)
	}
	if inviter != a.m.Self() || networkID != a.m.cfg.State.ID() {
		t.Fatal("joined the wrong network")
	}

	// Both sides agree on membership, and names come from each node's own profile.
	for _, n := range []*testNode{a, b} {
		n := n
		waitFor(t, "membership to converge", func() bool {
			mem, _ := n.m.Membership(ctx)
			return mem.Has(a.m.Self()) && mem.Has(b.m.Self()) && mem.Members[b.m.Self()].Name == "laptop"
		})
	}

	// A write on either side reaches the other through notifications alone.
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

	if st := b.m.PeerStatus(a.m.Self()); !st.Online {
		t.Fatalf("b sees a as offline: %+v", st)
	}
}

func TestMembershipSpreadsThroughTheNetwork(t *testing.T) {
	ctx := context.Background()
	a, b, c := startNode(t, 1, "a"), startNode(t, 2, "b"), startNode(t, 3, "c")
	if _, _, err := b.m.Join(ctx, invite(t, a)); err != nil {
		t.Fatal(err)
	}
	// c is invited by b, not by the founder.
	if _, _, err := c.m.Join(ctx, invite(t, b)); err != nil {
		t.Fatal(err)
	}
	// a learns about c from b's log, then connects to c directly.
	waitFor(t, "a to admit c and reach it", func() bool {
		a.m.SyncAll(ctx)
		mem, _ := a.m.Membership(ctx)
		return mem.Has(c.m.Self()) && a.m.PeerStatus(c.m.Self()).Online
	})
	if _, err := c.store.Append(ctx, "note", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "c's entry on a", func() bool {
		a.m.SyncAll(ctx)
		return hasEntry(a.store, "note")
	})
}

func TestInviteIsSingleUse(t *testing.T) {
	ctx := context.Background()
	a, b, d := startNode(t, 1, "a"), startNode(t, 2, "b"), startNode(t, 4, "d")
	code := invite(t, a)
	if _, _, err := b.m.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	_, _, err := d.m.Join(ctx, code)
	if !errors.Is(err, ErrInviteRejected) {
		t.Fatalf("second redemption: %v", err)
	}
	// A member can't join again.
	if _, _, err := b.m.Join(ctx, invite(t, a)); !errors.Is(err, ErrAlreadyInNetwork) {
		t.Fatalf("rejoin: %v", err)
	}
}

func TestOutsidersAreRefused(t *testing.T) {
	ctx := context.Background()
	a, b, outsider := startNode(t, 1, "a"), startNode(t, 2, "b"), startNode(t, 9, "x")
	if _, _, err := b.m.Join(ctx, invite(t, a)); err != nil {
		t.Fatal(err)
	}
	// A valid TLS identity isn't enough: the outsider isn't a member.
	ps := outsider.m.newPeerState(a.m.Addr().String(), a.m.Self())
	_, err := ps.client.Pull(ctx, connect.NewRequest(&teletypev1.PullRequest{Author: a.m.Self().String()}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("outsider pull: %v", err)
	}
	// Dialing a's address while expecting b's key fails the TLS pin.
	wrong := outsider.m.newPeerState(a.m.Addr().String(), b.m.Self())
	_, err = wrong.client.GetStatus(ctx, connect.NewRequest(&teletypev1.GetStatusRequest{}))
	if err == nil || !strings.Contains(err.Error(), "different node key") {
		t.Fatalf("pinning: %v", err)
	}
}

func TestJoinRejectsImpostorAddress(t *testing.T) {
	ctx := context.Background()
	a, b, d := startNode(t, 1, "a"), startNode(t, 2, "b"), startNode(t, 4, "d")
	// An invite from a whose address actually points at b: d must refuse to talk to b.
	inv, _, err := network.DecodeInvite(invite(t, a), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	inv.Addrs = []string{b.m.Addr().String()}
	code, _ := network.EncodeInvite(inv)
	if _, _, err := d.m.Join(ctx, code); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("join via impostor: %v", err)
	}
}

// testLogger is silent unless TELETYPE_TEST_LOG is set.
func testLogger() *slog.Logger {
	if os.Getenv("TELETYPE_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
