// Package mcp is a small Model Context Protocol server: tools over the Streamable
// HTTP transport, answering every request with a single JSON response.
//
// It implements the subset TELETYPE needs to offer its tools to other agents
// (Claude Code, Codex, any MCP client): initialize, ping, tools/list, tools/call and
// cancellation. The server never streams, so GET (a server-to-client stream) is
// refused with 405, which the transport allows.
package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Versions are the protocol versions the server speaks, newest first.
var Versions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// SessionHeader carries the MCP session ID.
const SessionHeader = "Mcp-Session-Id"

// ClientInfo is what a client says about itself when it connects.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Tool is a tool definition as clients see it.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations *Annotations    `json:"annotations,omitempty"`
}

// Annotations are hints about a tool's behaviour.
type Annotations struct {
	ReadOnlyHint    bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// Result is a tool call's outcome. IsError results are shown to the model as failures
// (unlike protocol errors, which mean the call couldn't be made at all).
type Result struct {
	Text    string
	IsError bool
}

// Conn is one client's MCP session.
type Conn interface {
	// Instructions are returned at initialize, for the client's model.
	Instructions() string
	Tools(ctx context.Context) ([]Tool, error)
	// Call runs a tool. An error means the call couldn't be made (e.g. an unknown tool).
	Call(ctx context.Context, name string, args json.RawMessage) (Result, error)
	// Close is called when the client ends the session or it expires.
	Close()
}

// Server serves MCP over HTTP.
type Server struct {
	Name    string
	Version string
	// Open starts a session for a client's initialize request. r is that request (its
	// headers and query can scope the session).
	Open func(r *http.Request, client ClientInfo) (Conn, error)
	// IdleTimeout drops sessions unused for this long (default 24h).
	IdleTimeout time.Duration
	// MaxSessions caps open sessions; the least recently used is dropped (default 256).
	MaxSessions int

	mu       sync.Mutex
	sessions map[string]*session
}

type session struct {
	conn     Conn
	lastUsed time.Time
	// inflight cancels running requests by JSON-RPC id, for notifications/cancelled.
	inflight map[string]context.CancelFunc
}

// JSON-RPC.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

func (e *rpcError) Error() string { return e.Message }

func errorf(code int, format string, args ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// maxBody caps a request body; tool arguments are small.
const maxBody = 4 << 20

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Browsers send Origin; only pages served from this machine may call in. (The
	// caller also checks Host, against DNS rebinding.)
	if o := r.Header.Get("Origin"); o != "" && !loopbackOrigin(o) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodDelete:
		id := r.Header.Get(SessionHeader)
		if id == "" {
			http.Error(w, "missing "+SessionHeader, http.StatusBadRequest)
			return
		}
		if !s.drop(id) {
			http.Error(w, "unknown session", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxBody {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var msg message
	if err := json.Unmarshal(body, &msg); err != nil {
		// Batches (JSON arrays) were removed from the protocol; they land here too.
		writeJSON(w, http.StatusBadRequest, response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: errorf(codeParse, "expected one JSON-RPC message: %v", err)})
		return
	}
	if msg.JSONRPC != "2.0" {
		writeJSON(w, http.StatusBadRequest, response{JSONRPC: "2.0", ID: nullID(msg.ID), Error: errorf(codeInvalidRequest, `jsonrpc must be "2.0"`)})
		return
	}

	if msg.Method == "initialize" {
		s.initialize(w, r, msg)
		return
	}
	id := r.Header.Get(SessionHeader)
	if id == "" {
		http.Error(w, "missing "+SessionHeader+"; initialize first", http.StatusBadRequest)
		return
	}
	sess := s.get(id)
	if sess == nil {
		// The transport's signal to start a new session (e.g. after a restart).
		http.Error(w, "unknown or expired session", http.StatusNotFound)
		return
	}
	if msg.Method == "" || len(msg.ID) == 0 {
		// A notification or a response to us (we send no requests): accepted.
		if msg.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &p) == nil {
				s.cancel(id, string(p.RequestID))
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	key := string(msg.ID)
	s.track(id, key, cancel)
	defer s.untrack(id, key)

	result, rerr := s.handle(ctx, sess.conn, msg)
	res := response{JSONRPC: "2.0", ID: msg.ID, Result: result}
	if rerr != nil {
		res.Result, res.Error = nil, rerr
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) initialize(w http.ResponseWriter, r *http.Request, msg message) {
	if len(msg.ID) == 0 {
		writeJSON(w, http.StatusBadRequest, response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: errorf(codeInvalidRequest, "initialize must be a request")})
		return
	}
	var p struct {
		ProtocolVersion string     `json:"protocolVersion"`
		ClientInfo      ClientInfo `json:"clientInfo"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		writeJSON(w, http.StatusOK, response{JSONRPC: "2.0", ID: msg.ID, Error: errorf(codeInvalidParams, "initialize: %v", err)})
		return
	}
	version := Versions[0]
	if slices.Contains(Versions, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	conn, err := s.Open(r, p.ClientInfo)
	if err != nil {
		writeJSON(w, http.StatusOK, response{JSONRPC: "2.0", ID: msg.ID, Error: errorf(codeInvalidParams, "%v", err)})
		return
	}
	id := newID()
	s.add(id, conn)
	result := map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
	}
	if ins := conn.Instructions(); ins != "" {
		result["instructions"] = ins
	}
	w.Header().Set(SessionHeader, id)
	writeJSON(w, http.StatusOK, response{JSONRPC: "2.0", ID: msg.ID, Result: result})
}

func (s *Server) handle(ctx context.Context, c Conn, msg message) (any, *rpcError) {
	switch msg.Method {
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		ts, err := c.Tools(ctx)
		if err != nil {
			return nil, errorf(codeInternal, "%v", err)
		}
		if ts == nil {
			ts = []Tool{}
		}
		return map[string]any{"tools": ts}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil || p.Name == "" {
			return nil, errorf(codeInvalidParams, "tools/call needs a tool name")
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		res, err := c.Call(ctx, p.Name, p.Arguments)
		if err != nil {
			var re *rpcError
			if errors.As(err, &re) {
				return nil, re
			}
			return nil, errorf(codeInvalidParams, "%v", err)
		}
		return map[string]any{
			"content": []map[string]string{{"type": "text", "text": res.Text}},
			"isError": res.IsError,
		}, nil
	}
	return nil, errorf(codeMethodNotFound, "method %q not supported", msg.Method)
}

// UnknownTool is the error a Conn returns for a tool it doesn't have.
func UnknownTool(name string) error {
	return errorf(codeInvalidParams, "unknown tool %q", name)
}

func (s *Server) add(id string, c Conn) {
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]*session{}
	}
	s.sessions[id] = &session{conn: c, lastUsed: time.Now(), inflight: map[string]context.CancelFunc{}}
	dropped := s.expireLocked()
	s.mu.Unlock()
	for _, c := range dropped {
		c.Close()
	}
}

// expireLocked removes idle sessions and, over the cap, the least recently used.
func (s *Server) expireLocked() []Conn {
	idle := s.IdleTimeout
	if idle <= 0 {
		idle = 24 * time.Hour
	}
	limit := s.MaxSessions
	if limit <= 0 {
		limit = 256
	}
	var dropped []Conn
	for id, sess := range s.sessions {
		if time.Since(sess.lastUsed) > idle && len(sess.inflight) == 0 {
			dropped = append(dropped, sess.conn)
			delete(s.sessions, id)
		}
	}
	for len(s.sessions) > limit {
		oldest := ""
		for id, sess := range s.sessions {
			if oldest == "" || sess.lastUsed.Before(s.sessions[oldest].lastUsed) {
				oldest = id
			}
		}
		dropped = append(dropped, s.sessions[oldest].conn)
		delete(s.sessions, oldest)
	}
	return dropped
}

func (s *Server) get(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess != nil {
		sess.lastUsed = time.Now()
	}
	return sess
}

func (s *Server) drop(id string) bool {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	if ok {
		delete(s.sessions, id)
		for _, cancel := range sess.inflight {
			cancel()
		}
	}
	s.mu.Unlock()
	if ok {
		sess.conn.Close()
	}
	return ok
}

// Close ends every session.
func (s *Server) Close() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.drop(id)
	}
}

func (s *Server) track(id, key string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil {
		sess.inflight[key] = cancel
	}
}

func (s *Server) untrack(id, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil {
		delete(sess.inflight, key)
		sess.lastUsed = time.Now()
	}
}

func (s *Server) cancel(id, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil {
		if cancel, ok := sess.inflight[key]; ok {
			cancel()
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func nullID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func loopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
