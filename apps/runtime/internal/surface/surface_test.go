package surface

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flynn/noise"
)

// pipe is an in-memory MsgConn pair.
type pipe struct {
	in, out chan []byte
	done    chan struct{}
	peer    *pipe
}

func newPipe() (*pipe, *pipe) {
	a2b, b2a := make(chan []byte, 64), make(chan []byte, 64)
	done := make(chan struct{})
	a := &pipe{in: b2a, out: a2b, done: done}
	b := &pipe{in: a2b, out: b2a, done: done}
	return a, b
}

func (p *pipe) ReadMessage(ctx context.Context) ([]byte, error) {
	select {
	case b := <-p.in:
		return b, nil
	case <-p.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pipe) WriteMessage(ctx context.Context, b []byte) error {
	if len(b) > MaxMessage {
		return errors.New("too long")
	}
	select {
	case p.out <- append([]byte(nil), b...):
		return nil
	case <-p.done:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pipe) Close() error {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	return nil
}

func newKey(t *testing.T) (ed25519.PublicKey, noise.DHKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := StaticKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pub, k
}

func TestKeys(t *testing.T) {
	for range 20 {
		pub, k := newKey(t)
		x, err := PublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(x, k.Public) {
			t.Fatalf("the Ed25519 key converts to %x, but its private half to %x", x, k.Public)
		}
	}
	if _, err := PublicKey(make([]byte, 31)); err == nil {
		t.Fatal("accepted a short key")
	}
}

func TestLink(t *testing.T) {
	ctx := context.Background()
	_, node := newKey(t)
	_, dev := newKey(t)
	a, b := newPipe()
	type result struct {
		l   *Link
		err error
	}
	acc := make(chan result, 1)
	go func() {
		l, err := Accept(ctx, b, node)
		acc <- result{l, err}
	}()
	cl, err := Dial(ctx, a, dev, node.Public)
	if err != nil {
		t.Fatal(err)
	}
	r := <-acc
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !bytes.Equal(r.l.Remote, dev.Public) {
		t.Fatal("the node didn't learn the device's key")
	}
	big := bytes.Repeat([]byte("x"), MaxMessage-16)
	for _, msg := range [][]byte{[]byte("hello"), big, nil} {
		if err := cl.Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
		got, err := r.l.Recv(ctx)
		if err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("recv = %d bytes, %v", len(got), err)
		}
	}
	if err := r.l.Send(ctx, []byte("back")); err != nil {
		t.Fatal(err)
	}
	if got, _ := cl.Recv(ctx); string(got) != "back" {
		t.Fatalf("got %q", got)
	}

	// A device that expects another node's key can't complete the handshake.
	_, other := newKey(t)
	a, b = newPipe()
	go func() {
		Accept(ctx, b, node)
		b.Close() // as the server does
	}()
	if _, err := Dial(ctx, a, dev, other.Public); err == nil {
		t.Fatal("handshake with the wrong node key succeeded")
	}
}

// link connects a client to a server over a pipe.
func link(t *testing.T, h http.Handler) (*Client, noise.DHKey) {
	t.Helper()
	_, node := newKey(t)
	_, dev := newKey(t)
	a, b := newPipe()
	srv := &Server{Static: node, Handler: h, PingInterval: 20 * time.Millisecond}
	go srv.ServeConn(context.Background(), b)
	l, err := Dial(context.Background(), a, dev, node.Public)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(l)
	t.Cleanup(func() { c.Close() })
	return c, dev
}

func TestHTTP(t *testing.T) {
	cancelled := make(chan struct{})
	var seenKey []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		seenKey = RemoteKey(r.Context())
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Len", fmt.Sprint(len(b)))
		w.WriteHeader(http.StatusAccepted)
		w.Write(b)
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		for i := range 3 {
			fmt.Fprintf(w, "tick %d\n", i)
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
		close(cancelled)
	})
	c, dev := link(t, mux)
	hc := &http.Client{Transport: c}

	// A body bigger than a frame, both ways.
	body := bytes.Repeat([]byte("0123456789"), 30_000)
	res, err := hc.Post("http://surface/echo", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusAccepted || res.Header.Get("X-Len") != "300000" || !bytes.Equal(got, body) {
		t.Fatalf("echo: %d %q, %d bytes", res.StatusCode, res.Header.Get("X-Len"), len(got))
	}
	if !bytes.Equal(seenKey, dev.Public) {
		t.Fatal("the handler didn't see the device's key")
	}
	if res, _ := hc.Get("http://surface/missing"); res == nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing: %v", res)
	}

	// A stream arrives as it's flushed, and stopping it cancels the handler.
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://surface/stream", nil)
	res, err = hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 0, 64)
	for !strings.Contains(string(buf), "tick 2\n") {
		p := make([]byte, 64)
		n, err := res.Body.Read(p)
		if err != nil {
			t.Fatalf("stream: %v after %q", err, buf)
		}
		buf = append(buf, p[:n]...)
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler wasn't cancelled")
	}

	// Pings are answered; the link stays usable.
	time.Sleep(60 * time.Millisecond)
	if res, err := hc.Post("http://surface/echo", "text/plain", strings.NewReader("still here")); err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatalf("after pings: %v", err)
	}

	// Requests on a closed link fail.
	c.Close()
	time.Sleep(20 * time.Millisecond)
	if _, err := hc.Get("http://surface/stream"); err == nil {
		t.Fatal("request on a closed link succeeded")
	}
}
