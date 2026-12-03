package lan

import (
	"bytes"
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

func node(t *testing.T, seed byte) identity.NodeID {
	t.Helper()
	ident, err := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return ident.ID()
}

func TestBeaconRoundTrip(t *testing.T) {
	b := Beacon{Tag: Tag("net-1"), Node: node(t, 1), Port: 7341}
	got, err := ParseBeacon(b.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if got != b {
		t.Fatalf("got %+v, want %+v", got, b)
	}
	for _, bad := range [][]byte{nil, []byte("hello"), b.Marshal()[1:], append(b.Marshal(), 0)} {
		if _, err := ParseBeacon(bad); err == nil {
			t.Fatalf("parsed %q", bad)
		}
	}
	if Tag("net-1") == Tag("net-2") {
		t.Fatal("tags collide")
	}
}

type sightings struct {
	mu  sync.Mutex
	got map[identity.NodeID]string
}

func (s *sightings) add(id identity.NodeID, addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got[id] = addr
}

func (s *sightings) get(id identity.NodeID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got[id]
}

func TestHandle(t *testing.T) {
	self, other := node(t, 1), node(t, 2)
	s := &sightings{got: map[identity.NodeID]string{}}
	d := New(Config{Self: self, NetworkID: func() string { return "net-1" }, OnSighting: s.add})
	src := netip.MustParseAddr("192.168.1.20")

	d.handle(Beacon{Tag: Tag("net-1"), Node: self, Port: 1}.Marshal(), src)
	d.handle(Beacon{Tag: Tag("net-2"), Node: other, Port: 2}.Marshal(), src)
	if len(s.got) != 0 {
		t.Fatalf("own beacon or another network's beacon was reported: %v", s.got)
	}
	d.handle(Beacon{Tag: Tag("net-1"), Node: other, Port: 7341}.Marshal(), src)
	if got := s.get(other); got != "192.168.1.20:7341" {
		t.Fatalf("sighting = %q", got)
	}
	// Hearing a new node prompts an early beacon in reply.
	select {
	case <-d.kick:
	case <-time.After(time.Second):
		t.Fatal("no early beacon queued for a new node")
	}
}

func TestReplyIsDeferredNotDropped(t *testing.T) {
	d := New(Config{Self: node(t, 1), NetworkID: func() string { return "net-1" }})
	// A beacon went out moments ago, e.g. when this node founded the network.
	d.lastSent = time.Now().Add(-replyEvery + 300*time.Millisecond)
	d.handle(Beacon{Tag: Tag("net-1"), Node: node(t, 2), Port: 7341}.Marshal(), netip.MustParseAddr("192.168.1.20"))
	select {
	case <-d.kick:
		t.Fatal("replied inside the rate limit")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-d.kick:
	case <-time.After(2 * time.Second):
		t.Fatal("reply to a new node was dropped")
	}
}

func TestDiscoveryOverMulticast(t *testing.T) {
	if len(lanInterfaces()) == 0 {
		t.Skip("no multicast-capable interface")
	}
	group := netip.MustParseAddrPort("239.255.73.41:17342")
	a, b := node(t, 1), node(t, 2)
	sa := &sightings{got: map[identity.NodeID]string{}}
	sb := &sightings{got: map[identity.NodeID]string{}}
	netID := func() string { return "net-1" }
	da := New(Config{Self: a, NetworkID: netID, PeerPort: 1111, OnSighting: sa.add, Group: group})
	db := New(Config{Self: b, NetworkID: netID, PeerPort: 2222, OnSighting: sb.add, Group: group})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go da.Run(ctx)
	go db.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sa.get(b) != "" && sb.get(a) != "" {
			return
		}
		da.Announce()
		db.Announce()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("nodes didn't hear each other: a heard %q, b heard %q", sa.get(b), sb.get(a))
}
