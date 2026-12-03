// Package relaytest is an in-process relay that speaks the same protocol as the
// Cloudflare relay (apps/relay), for tests.
package relaytest

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	relayv1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/relay/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/relay"
)

var connectPath = regexp.MustCompile(`^/v1/networks/([a-z0-9][a-z0-9-]{7,63})/connect$`)

// Server is a test relay.
type Server struct {
	*httptest.Server
	mu    sync.Mutex
	conns map[string]map[identity.NodeID]*websocket.Conn
}

// New starts a relay on a loopback port. Close it when done.
func New() *Server {
	s := &Server{conns: map[string]map[identity.NodeID]*websocket.Conn{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Disconnect drops every connection, as if the relay restarted.
func (s *Server) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, nodes := range s.conns {
		for _, c := range nodes {
			c.CloseNow()
		}
	}
	s.conns = map[string]map[identity.NodeID]*websocket.Conn{}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	m := connectPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	network := m[1]
	q := r.URL.Query()
	node, err := identity.ParseNodeID(q.Get("node"))
	if err != nil {
		http.Error(w, "invalid node id", http.StatusBadRequest)
		return
	}
	ts, err := strconv.ParseInt(q.Get("ts"), 10, 64)
	if err != nil || time.Since(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		http.Error(w, "timestamp outside allowed window", http.StatusUnauthorized)
		return
	}
	sig, err := base64.RawURLEncoding.DecodeString(q.Get("sig"))
	if err != nil || !identity.Verify(node, []byte(relay.ConnectMessage(network, q.Get("node"), q.Get("ts"))), sig) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(2 << 20)

	s.mu.Lock()
	if s.conns[network] == nil {
		s.conns[network] = map[identity.NodeID]*websocket.Conn{}
	}
	if old := s.conns[network][node]; old != nil {
		old.Close(4000, "replaced by a newer connection")
	}
	s.conns[network][node] = ws
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.conns[network][node] == ws {
			delete(s.conns[network], node)
		}
		s.mu.Unlock()
		ws.CloseNow()
	}()

	ctx := context.Background()
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageText {
			if string(data) == "ping" {
				_ = ws.Write(ctx, websocket.MessageText, []byte("pong"))
			}
			continue
		}
		var f relayv1.Frame
		if proto.Unmarshal(data, &f) != nil {
			s.sendError(ws, "bad_frame", "")
			continue
		}
		dest, err := identity.ParseNodeID(f.GetPeer())
		if err != nil || dest == node {
			s.sendError(ws, "bad_peer", f.GetPeer())
			continue
		}
		s.mu.Lock()
		out := s.conns[network][dest]
		s.mu.Unlock()
		if out == nil {
			s.sendError(ws, "peer_offline", f.GetPeer())
			continue
		}
		f.Peer = node.String()
		b, _ := proto.Marshal(&f)
		_ = out.Write(ctx, websocket.MessageBinary, b)
	}
}

func (s *Server) sendError(ws *websocket.Conn, code, peer string) {
	payload, _ := proto.Marshal(&relayv1.RelayError{Code: code, Peer: peer})
	b, _ := proto.Marshal(&relayv1.Frame{Payload: payload})
	_ = ws.Write(context.Background(), websocket.MessageBinary, b)
}
