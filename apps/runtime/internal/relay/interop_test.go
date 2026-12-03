package relay_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
)

// TestInteropExternalRelay runs the client against a real relay, such as the Cloudflare
// Worker under `wrangler dev`:
//
//	TELETYPE_RELAY_URL=http://127.0.0.1:8787 go test -run Interop ./apps/runtime/internal/relay/
func TestInteropExternalRelay(t *testing.T) {
	url := os.Getenv("TELETYPE_RELAY_URL")
	if url == "" {
		t.Skip("set TELETYPE_RELAY_URL to run against a real relay")
	}
	nonce := make([]byte, 16)
	rand.Read(nonce)
	netID := hex.EncodeToString(nonce) // a fresh network (and Durable Object) per run

	connectTo := func(seed byte) (*relay.Client, identity.NodeID) {
		ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
		c := relay.NewClient(relay.Config{URL: url, NetworkID: netID, Identity: ident})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { c.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		waitCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := c.WaitConnected(waitCtx); err != nil {
			t.Fatalf("connecting to %s: %v", url, err)
		}
		return c, ident.ID()
	}
	a, _ := connectTo(1)
	b, bID := connectTo(2)

	// A 1 MiB round trip through the relay.
	payload := make([]byte, 1<<20)
	rand.Read(payload)
	conn, err := a.Dial(context.Background(), bID)
	if err != nil {
		t.Fatal(err)
	}
	go func() { conn.Write(payload); conn.Close() }()
	peer := accept(t, b)
	got, err := io.ReadAll(peer)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload corrupted: got %d bytes", len(got))
	}

	// Streams to a node that isn't connected fail quickly.
	ghost, _ := identity.FromSeed(bytes.Repeat([]byte{9}, 32))
	gc, err := a.Dial(context.Background(), ghost.ID())
	if err != nil {
		t.Fatal(err)
	}
	gc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := gc.Read(make([]byte, 1)); err == nil {
		t.Fatal("read from offline peer succeeded")
	}

	// The relay rejects a connect URL signed by a different key.
	impostor, _ := identity.FromSeed(bytes.Repeat([]byte{3}, 32))
	bad, _ := relay.ConnectURL(url, netID, impostor, time.Now())
	bad = strings.Replace(bad, impostor.ID().String(), bID.String(), 1)
	if _, resp, err := websocket.Dial(context.Background(), bad, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("impostor connect: err=%v resp=%v, want 401", err, resp)
	}
}
