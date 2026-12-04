package surface

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

// Server serves HTTP requests that arrive over surface links.
type Server struct {
	// Static is the node's X25519 key pair (StaticKey of its identity).
	Static noise.DHKey
	// Handler serves the requests. It finds who's asking with RemoteKey.
	Handler http.Handler
	Log     *slog.Logger
	// PingInterval keeps idle links alive through the relay (default 30s).
	PingInterval time.Duration
}

type remoteKey struct{}

// RemoteKey returns the X25519 static key of the surface making a request, or nil if
// the request didn't arrive over a surface link.
func RemoteKey(ctx context.Context) []byte {
	k, _ := ctx.Value(remoteKey{}).([]byte)
	return k
}

// WithRemoteKey marks ctx as a request from the surface with key k (for tests).
func WithRemoteKey(ctx context.Context, k []byte) context.Context {
	return context.WithValue(ctx, remoteKey{}, k)
}

func (s *Server) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// ServeWebSocket accepts a surface link on a WebSocket. Any origin may connect: the
// link authenticates both ends itself, and no cookies are involved.
func (s *Server) ServeWebSocket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	s.ServeConn(r.Context(), WebSocketConn(c))
}

// ServeStream serves a surface link on a relayed stream. r reads the stream after
// StreamMagic.
func (s *Server) ServeStream(ctx context.Context, c net.Conn, r *bufio.Reader) {
	s.ServeConn(ctx, StreamConn(c, r))
}

// ServeConn runs the handshake and serves the link until it closes.
func (s *Server) ServeConn(ctx context.Context, c MsgConn) {
	defer c.Close()
	l, err := Accept(ctx, c, s.Static)
	if err != nil {
		s.log().Debug("surface handshake", "err", err)
		return
	}
	ctx, cancel := context.WithCancel(WithRemoteKey(ctx, l.Remote))
	defer cancel()
	go s.ping(ctx, l)

	type stream struct {
		head   requestHead
		body   bytes.Buffer
		cancel context.CancelFunc
	}
	var mu sync.Mutex
	streams := map[uint32]*stream{}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	for {
		msg, err := l.Recv(ctx)
		if err != nil {
			return
		}
		typ, id, payload, err := parseFrame(msg)
		if err != nil {
			return
		}
		mu.Lock()
		st := streams[id]
		mu.Unlock()
		switch typ {
		case framePing:
			_ = l.Send(ctx, frame(framePong, 0, nil))
		case framePong:
		case frameOpen:
			var h requestHead
			if st != nil || json.Unmarshal(payload, &h) != nil {
				_ = l.Send(ctx, frame(frameAbort, id, []byte("bad request")))
				continue
			}
			mu.Lock()
			streams[id] = &stream{head: h}
			mu.Unlock()
		case frameData:
			if st == nil || st.cancel != nil {
				continue // unknown, or already complete
			}
			if st.body.Len()+len(payload) > maxRequestBody {
				mu.Lock()
				delete(streams, id)
				mu.Unlock()
				_ = l.Send(ctx, frame(frameAbort, id, []byte("request too large")))
				continue
			}
			st.body.Write(payload)
		case frameEnd:
			if st == nil || st.cancel != nil {
				continue
			}
			sctx, scancel := context.WithCancel(ctx)
			st.cancel = scancel
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					scancel()
					mu.Lock()
					delete(streams, id)
					mu.Unlock()
				}()
				s.serveRequest(ctx, sctx, l, id, st.head, st.body.Bytes())
			}()
		case frameReset:
			if st != nil {
				if st.cancel != nil {
					st.cancel()
				} else {
					mu.Lock()
					delete(streams, id)
					mu.Unlock()
				}
			}
		}
	}
}

func (s *Server) ping(ctx context.Context, l *Link) {
	every := s.PingInterval
	if every == 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if l.Send(ctx, frame(framePing, 0, nil)) != nil {
				return
			}
		}
	}
}

// serveRequest serves one request. linkCtx lasts as long as the link and is what frames
// are sent with; ctx is the request's, cancelled when the surface resets it.
func (s *Server) serveRequest(linkCtx, ctx context.Context, l *Link, id uint32, h requestHead, body []byte) {
	req, err := http.NewRequestWithContext(ctx, h.Method, "http://surface"+h.Path, bytes.NewReader(body))
	if err != nil {
		_ = l.Send(linkCtx, frame(frameAbort, id, []byte("bad request")))
		return
	}
	req.Header = http.Header(h.Header)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.RemoteAddr = "surface"
	req.ContentLength = int64(len(body))
	w := &responseWriter{ctx: ctx, linkCtx: linkCtx, l: l, id: id, header: http.Header{}}
	defer func() {
		if p := recover(); p != nil {
			s.log().Error("surface request panicked", "path", h.Path, "panic", p)
			_ = l.Send(linkCtx, frame(frameAbort, id, []byte("internal error")))
		}
	}()
	s.Handler.ServeHTTP(w, req)
	w.finish()
}

// responseWriter sends a handler's response as frames.
type responseWriter struct {
	ctx     context.Context // the request's: once it's done, nothing more is sent
	linkCtx context.Context // the link's: what frames are sent with
	l       *Link
	id      uint32
	header  http.Header
	status  int
	sent    bool // the head
	buf     []byte
	err     error
}

func (w *responseWriter) Header() http.Header { return w.header }

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.WriteHeader(http.StatusOK)
	w.buf = append(w.buf, p...)
	for len(w.buf) >= maxChunk && w.err == nil {
		w.sendHead()
		w.send(frameBody, w.buf[:maxChunk])
		w.buf = w.buf[maxChunk:]
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

// Flush sends what's been written; Connect flushes after each streamed message.
func (w *responseWriter) Flush() {
	w.WriteHeader(http.StatusOK)
	w.sendHead()
	for len(w.buf) > 0 && w.err == nil {
		n := min(len(w.buf), maxChunk)
		w.send(frameBody, w.buf[:n])
		w.buf = w.buf[n:]
	}
}

func (w *responseWriter) sendHead() {
	if w.sent || w.err != nil {
		return
	}
	w.sent = true
	b, _ := json.Marshal(responseHead{Status: w.status, Header: w.header})
	w.send(frameHead, b)
}

func (w *responseWriter) send(typ byte, payload []byte) {
	if w.err == nil {
		w.err = w.ctx.Err()
	}
	if w.err == nil {
		w.err = w.l.Send(w.linkCtx, frame(typ, w.id, payload))
	}
}

func (w *responseWriter) finish() {
	w.Flush()
	w.send(frameDone, nil)
}

var _ http.Flusher = (*responseWriter)(nil)
var _ io.Writer = (*responseWriter)(nil)
