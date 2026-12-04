package peer

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// SurfaceServer serves surface links (see package surface). The peer port carries
// them alongside peers' TLS: directly as WebSockets, through the relay as streams that
// start with surface.StreamMagic.
type SurfaceServer interface {
	ServeWebSocket(w http.ResponseWriter, r *http.Request)
	ServeStream(ctx context.Context, c net.Conn, r *bufio.Reader)
}

// tlsRecordHandshake is the first byte of every TLS connection.
const tlsRecordHandshake = 0x16

// peekedConn is a connection whose first bytes were already read into r.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// split separates a listener's TLS connections (for peers) from the rest (for
// surfaces), by the first byte. Closing either listener closes the original.
func split(ln net.Listener) (tlsLn, otherLn net.Listener) {
	t := newChanListener(ln)
	o := newChanListener(ln)
	go func() {
		defer t.close()
		defer o.close()
		for {
			c, err := ln.Accept()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
			go func() {
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				r := bufio.NewReader(c)
				first, err := r.Peek(1)
				c.SetReadDeadline(time.Time{})
				if err != nil {
					c.Close()
					return
				}
				pc := &peekedConn{Conn: c, r: r}
				if first[0] == tlsRecordHandshake {
					t.deliver(pc)
				} else {
					o.deliver(pc)
				}
			}()
		}
	}()
	return t, o
}

// chanListener hands out connections accepted elsewhere.
type chanListener struct {
	orig net.Listener
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newChanListener(orig net.Listener) *chanListener {
	return &chanListener{orig: orig, ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) deliver(c net.Conn) {
	select {
	case l.ch <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) close() { l.once.Do(func() { close(l.done) }) }

func (l *chanListener) Close() error {
	l.close()
	return l.orig.Close()
}

func (l *chanListener) Addr() net.Addr { return l.orig.Addr() }

// serveSurfaceConns serves the non-TLS connections from a direct listener: surface
// WebSockets, and nothing else.
func (m *Manager) serveSurfaceConns(ln net.Listener) *http.Server {
	mux := http.NewServeMux()
	if m.cfg.Surfaces != nil {
		mux.HandleFunc("GET "+surface.WebSocketPath, m.cfg.Surfaces.ServeWebSocket)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return m.ctx },
	}
	go srv.Serve(ln)
	return srv
}

// serveRelayedSurfaces serves the non-TLS streams from the relay: surface links.
func (m *Manager) serveRelayedSurfaces(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			pc := c.(*peekedConn)
			magic := make([]byte, len(surface.StreamMagic))
			pc.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.ReadFull(pc.r, magic); err != nil || string(magic) != surface.StreamMagic || m.cfg.Surfaces == nil {
				return
			}
			pc.SetReadDeadline(time.Time{})
			m.cfg.Surfaces.ServeStream(m.ctx, pc.Conn, pc.r)
		}()
	}
}
