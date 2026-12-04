// Package relaytest is an in-process relay that speaks the same protocol as the
// Cloudflare relay (apps/relay), for tests.
package relaytest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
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
	conns map[string]map[identity.NodeID]*conn
	admit func(network string, node identity.NodeID) Admission
	cloud http.Handler
}

// Admission is the control plane's answer about a connection: a role to let it in as,
// or a refusal (Status set).
type Admission struct {
	Role    string
	Status  int
	Code    string
	Message string
}

// SetAdmit makes the relay ask f about each connection, as the hosted relay asks its
// control plane.
func (s *Server) SetAdmit(f func(network string, node identity.NodeID) Admission) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admit = f
}

// SetCloud serves /v1/cloud/ with h, as the hosted relay passes it to the control plane.
func (s *Server) SetCloud(h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cloud = h
}

// conn is a node's connection. It's registered before the WebSocket handshake
// completes, as the real relay does, so a node that has connected is routable at once;
// frames to it wait for ready.
type conn struct {
	ready chan struct{}
	ws    *websocket.Conn // nil if the handshake failed
}

// New starts a relay on a loopback port. Close it when done.
func New() *Server {
	s := &Server{conns: map[string]map[identity.NodeID]*conn{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Disconnect drops every connection, as if the relay restarted.
func (s *Server) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, nodes := range s.conns {
		for _, c := range nodes {
			<-c.ready
			if c.ws != nil {
				c.ws.CloseNow()
			}
		}
	}
	s.conns = map[string]map[identity.NodeID]*conn{}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	admit, cloud := s.admit, s.cloud
	s.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/v1/cloud/") && cloud != nil {
		cloud.ServeHTTP(w, r)
		return
	}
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
	role := "member"
	if admit != nil {
		a := admit(network, node)
		if a.Status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(a.Status)
			json.NewEncoder(w).Encode(map[string]string{"code": a.Code, "message": a.Message})
			return
		}
		role = a.Role
	}
	w.Header().Set("X-Teletype-Role", role)
	me := &conn{ready: make(chan struct{})}
	s.mu.Lock()
	if s.conns[network] == nil {
		s.conns[network] = map[identity.NodeID]*conn{}
	}
	old := s.conns[network][node]
	s.conns[network][node] = me
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.conns[network][node] == me {
			delete(s.conns[network], node)
		}
		s.mu.Unlock()
	}()
	ws, err := websocket.Accept(w, r, nil)
	if err == nil {
		ws.SetReadLimit(2 << 20)
		me.ws = ws
	}
	close(me.ready)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	if old != nil {
		<-old.ready
		if old.ws != nil {
			old.ws.Close(4000, "replaced by a newer connection")
		}
	}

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
		if out != nil {
			<-out.ready
		}
		if out == nil || out.ws == nil {
			s.sendError(ws, "peer_offline", f.GetPeer())
			continue
		}
		f.Peer = node.String()
		b, _ := proto.Marshal(&f)
		_ = out.ws.Write(ctx, websocket.MessageBinary, b)
	}
}

func (s *Server) sendError(ws *websocket.Conn, code, peer string) {
	payload, _ := proto.Marshal(&relayv1.RelayError{Code: code, Peer: peer})
	b, _ := proto.Marshal(&relayv1.Frame{Payload: payload})
	_ = ws.Write(context.Background(), websocket.MessageBinary, b)
}
