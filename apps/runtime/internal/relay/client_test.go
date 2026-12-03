package relay_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay/relaytest"
)

const network = "0123456789abcdef0123456789abcdef"

func startClient(t *testing.T, srv *relaytest.Server, seed byte) (*relay.Client, identity.NodeID) {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	c := relay.NewClient(relay.Config{URL: srv.URL, NetworkID: network, Identity: ident})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := c.WaitConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	return c, ident.ID()
}

func accept(t *testing.T, c *relay.Client) net.Conn {
	t.Helper()
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := c.Listener().Accept()
		ch <- result{conn, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.conn
	case <-time.After(5 * time.Second):
		t.Fatal("accept timed out")
		return nil
	}
}

func TestStreamRoundTripAndClose(t *testing.T) {
	srv := relaytest.New()
	defer srv.Close()
	a, _ := startClient(t, srv, 1)
	b, bID := startClient(t, srv, 2)

	ctx := context.Background()
	conn, err := a.Dial(ctx, bID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	peerConn := accept(t, b)
	buf := make([]byte, 5)
	if _, err := io.ReadFull(peerConn, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("read %q, %v", buf, err)
	}

	// A large payload arrives intact and in order across many chunks.
	big := make([]byte, 1<<20)
	rand.Read(big)
	go func() { _, _ = peerConn.Write(big) }()
	got := make([]byte, len(big))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("large transfer corrupted (err %v)", err)
	}

	// Closing one end gives the other EOF.
	conn.Close()
	peerConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peerConn.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("after close: %v", err)
	}
}

func TestBothSidesCanOpenStreams(t *testing.T) {
	srv := relaytest.New()
	defer srv.Close()
	a, aID := startClient(t, srv, 1)
	b, bID := startClient(t, srv, 2)
	ctx := context.Background()

	// Each side opens stream ID 1 to the other at the same time; they must not collide.
	ab, _ := a.Dial(ctx, bID)
	ba, _ := b.Dial(ctx, aID)
	ab.Write([]byte("a->b"))
	ba.Write([]byte("b->a"))
	onB, onA := accept(t, b), accept(t, a)
	buf := make([]byte, 4)
	io.ReadFull(onB, buf)
	if string(buf) != "a->b" {
		t.Fatalf("b got %q", buf)
	}
	io.ReadFull(onA, buf)
	if string(buf) != "b->a" {
		t.Fatalf("a got %q", buf)
	}
}

func TestDialOfflinePeerFailsFast(t *testing.T) {
	srv := relaytest.New()
	defer srv.Close()
	a, _ := startClient(t, srv, 1)
	ghost, _ := identity.FromSeed(bytes.Repeat([]byte{9}, 32))
	conn, err := a.Dial(context.Background(), ghost.ID())
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, err = conn.Read(make([]byte, 1))
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("read from offline peer: err=%v after %v", err, time.Since(start))
	}
}

func TestReconnectsAfterRelayDrop(t *testing.T) {
	srv := relaytest.New()
	defer srv.Close()
	a, _ := startClient(t, srv, 1)
	b, bID := startClient(t, srv, 2)
	srv.Disconnect()

	// One acceptor for the whole test: attempts made before b is back are refused by
	// the relay (peer offline) and never reach b, so each attempt only waits briefly.
	accepted := make(chan net.Conn, 16)
	go func() {
		for {
			conn, err := b.Listener().Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		conn, err := a.Dial(ctx, bID)
		cancel()
		if err == nil {
			go conn.Write([]byte("x"))
			select {
			case peer := <-accepted:
				peer.SetReadDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 1)
				if _, err := io.ReadFull(peer, buf); err == nil {
					return
				}
			case <-time.After(500 * time.Millisecond):
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("clients did not recover after the relay dropped them")
}

func TestRelayRejectsBadConnectURLs(t *testing.T) {
	srv := relaytest.New()
	defer srv.Close()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	other, _ := identity.FromSeed(bytes.Repeat([]byte{2}, 32))

	stale, _ := relay.ConnectURL(srv.URL, network, ident, time.Now().Add(-time.Hour))
	good, _ := relay.ConnectURL(srv.URL, network, ident, time.Now())
	// Claim to be another node while signing with our key.
	impostor := strings.Replace(good, ident.ID().String(), other.ID().String(), 1)

	for name, u := range map[string]string{"stale": stale, "impostor": impostor} {
		_, resp, err := websocket.Dial(context.Background(), u, nil)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: err=%v status=%v, want 401", name, err, resp)
		}
	}
	ws, _, err := websocket.Dial(context.Background(), good, nil)
	if err != nil {
		t.Fatalf("valid URL rejected: %v", err)
	}
	ws.CloseNow()
}
