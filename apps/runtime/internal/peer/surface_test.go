package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"testing"

	"github.com/flynn/noise"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay/relaytest"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

func staticKey(t *testing.T, ident *identity.Identity) noise.DHKey {
	t.Helper()
	k, err := surface.StaticKey(ident.Signer().(ed25519.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// withSurfaces serves surface links whose requests answer with the caller's key.
func withSurfaces(t *testing.T) func(*Config) {
	return func(c *Config) {
		c.Surfaces = &surface.Server{
			Static: staticKey(t, c.Identity),
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(surface.RemoteKey(r.Context()))
			}),
		}
	}
}

// get makes one request over a link and returns the body.
func get(t *testing.T, conn surface.MsgConn, dev noise.DHKey, node identity.NodeID) []byte {
	t.Helper()
	nodeKey, err := surface.PublicKey(node.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	l, err := surface.Dial(context.Background(), conn, dev, nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	c := surface.NewClient(l)
	defer c.Close()
	res, err := (&http.Client{Transport: c}).Get("http://surface/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return b
}

func TestSurfacesOnThePeerPort(t *testing.T) {
	ctx := context.Background()
	srv := relaytest.New()
	defer srv.Close()
	a := startNodeWith(t, 1, "server", func(c *Config) {
		c.RelayURL = srv.URL
		withSurfaces(t)(c)
	})
	b := startNode(t, 2, "laptop")
	// Peers' TLS still works on the same port.
	if _, _, err := b.m.Join(ctx, invite(t, a)); err != nil {
		t.Fatal(err)
	}

	devIdent, _ := identity.FromSeed(bytes.Repeat([]byte{9}, 32))
	dev := staticKey(t, devIdent)

	// Directly: a WebSocket to the peer port.
	ws, err := surface.DialWebSocket(ctx, "ws://"+a.m.Addr().String()+surface.WebSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := get(t, ws, dev, a.m.Self()); !bytes.Equal(got, dev.Public) {
		t.Fatalf("direct: the node saw key %x", got)
	}

	// Through the relay: a stream that starts with the surface magic.
	waitFor(t, "a on the relay", func() bool { _, ok, _ := a.m.RelayStatus(); return ok })
	rc := relay.NewClient(relay.Config{URL: srv.URL, NetworkID: a.m.cfg.State.ID(), Identity: devIdent, Log: testLogger()})
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go rc.Run(rctx)
	if err := rc.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	stream, err := rc.Dial(ctx, a.m.Self())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte(surface.StreamMagic)); err != nil {
		t.Fatal(err)
	}
	if got := get(t, surface.StreamConn(stream, stream), dev, a.m.Self()); !bytes.Equal(got, dev.Public) {
		t.Fatalf("relayed: the node saw key %x", got)
	}
}
