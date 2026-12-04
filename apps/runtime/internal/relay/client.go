package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	relayv1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/relay/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Errors.
var (
	ErrNotConnected = errors.New("relay: not connected")
	ErrPeerOffline  = errors.New("relay: peer is not connected to the relay")
	ErrClosed       = errors.New("relay: client closed")
)

const (
	pingInterval = 25 * time.Second
	pongTimeout  = 70 * time.Second
	// streamQueue bounds buffered incoming chunks per stream. A stream whose reader
	// falls this far behind is reset rather than stalling every other stream.
	streamQueue = 512
)

// ConnectURL builds the signed WebSocket URL for joining a network on the relay.
func ConnectURL(base, networkID string, ident *identity.Identity, now time.Time) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("relay url %q: scheme must be https, wss, http or ws", base)
	}
	node := ident.ID().String()
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := ident.Sign([]byte(ConnectMessage(networkID, node, ts)))
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/networks/" + url.PathEscape(networkID) + "/connect"
	u.RawQuery = url.Values{
		"node": {node},
		"ts":   {ts},
		"sig":  {base64.RawURLEncoding.EncodeToString(sig)},
	}.Encode()
	return u.String(), nil
}

// ConnectMessage is the string a node signs to connect. It must match the relay
// (apps/relay/src/core.ts).
func ConnectMessage(networkID, nodeID, ts string) string {
	return "teletype-relay-v1\n" + networkID + "\n" + nodeID + "\n" + ts
}

// Config configures a Client.
type Config struct {
	URL       string
	NetworkID string
	Identity  *identity.Identity
	Log       *slog.Logger
	// OnReject, if set, is called when the relay refuses a connection.
	OnReject func(*Rejected)
	// OnGuest, if set, is called when the relay lets this node in only as a guest (its
	// control plane doesn't know the node yet; the connection is time-limited).
	OnGuest func()
}

type streamKey struct {
	peer       identity.NodeID
	id         uint32
	openedByMe bool
}

// Client maintains the connection to the relay and multiplexes streams over it.
type Client struct {
	cfg Config
	log *slog.Logger

	mu        sync.Mutex
	ws        *websocket.Conn
	role      string
	connected chan struct{} // closed while connected; replaced on disconnect
	lastErr   error
	streams   map[streamKey]*stream
	nextID    uint32
	closed    bool

	accept chan net.Conn
	done   chan struct{}
}

// NewClient creates a client. Call Run to connect.
func NewClient(cfg Config) *Client {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Client{
		cfg:       cfg,
		log:       cfg.Log,
		connected: make(chan struct{}),
		streams:   map[streamKey]*stream{},
		accept:    make(chan net.Conn, 16),
		done:      make(chan struct{}),
	}
}

// URL returns the relay URL this client connects to.
func (c *Client) URL() string { return c.cfg.URL }

// NetworkID returns the network this client joined on the relay.
func (c *Client) NetworkID() string { return c.cfg.NetworkID }

// Role is what the relay let this node in as: "member", "surface", "guest", or "" (a
// relay without a control plane, or not connected).
func (c *Client) Role() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ws == nil {
		return ""
	}
	return c.role
}

// RefusedRetry is how long a node waits after the relay refused it for a reason that
// won't change soon (a full plan, an unpaired key).
var RefusedRetry = 10 * time.Minute

// Rejected is the relay refusing a connection.
type Rejected struct {
	Status  int
	Code    string // e.g. "relay_limit", "revoked", "too_many_guests"
	Message string
}

func (r *Rejected) Error() string {
	if r.Message != "" {
		return "relay refused the connection: " + r.Message
	}
	return fmt.Sprintf("relay rejected connection: %d %s", r.Status, http.StatusText(r.Status))
}

// Lasting reports whether retrying soon is pointless.
func (r *Rejected) Lasting() bool {
	return r.Status == http.StatusPaymentRequired || r.Code == "revoked"
}

// rejection reads why the relay refused: JSON {code, message} from the control plane,
// or plain text.
func rejection(resp *http.Response) *Rejected {
	r := &Rejected{Status: resp.StatusCode}
	if resp.Body == nil {
		return r
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil {
		r.Code, r.Message = e.Code, e.Message
	} else {
		r.Message = strings.TrimSpace(string(body))
	}
	return r
}

// Connected reports whether the relay connection is currently up.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws != nil
}

// LastError returns the most recent connection error, if any.
func (c *Client) LastError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastErr
}

// WaitConnected blocks until the relay connection is up or ctx ends.
func (c *Client) WaitConnected(ctx context.Context) error {
	c.mu.Lock()
	ch := c.connected
	up := c.ws != nil
	c.mu.Unlock()
	if up {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		if err := c.LastError(); err != nil {
			return fmt.Errorf("%w (last error: %v)", ctx.Err(), err)
		}
		return ctx.Err()
	case <-c.done:
		return ErrClosed
	}
}

// Run connects to the relay and keeps reconnecting with backoff until ctx ends.
func (c *Client) Run(ctx context.Context) {
	defer c.shutdown()
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.lastErr = err
		c.mu.Unlock()
		if time.Since(start) > time.Minute {
			backoff = time.Second // the connection was healthy for a while
		}
		wait := backoff + time.Duration(rand.Int64N(int64(backoff/2)+1))
		var rej *Rejected
		if errors.As(err, &rej) && rej.Lasting() {
			// The plan is full or this key is unpaired: asking every minute won't change that.
			wait = RefusedRetry + time.Duration(rand.Int64N(int64(RefusedRetry/4)))
		}
		c.log.Debug("relay disconnected", "url", c.cfg.URL, "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (c *Client) shutdown() {
	c.mu.Lock()
	c.closed = true
	streams := c.streams
	c.streams = map[streamKey]*stream{}
	c.mu.Unlock()
	for _, s := range streams {
		s.terminate(ErrClosed, false)
	}
	close(c.done)
}

// session runs one connection until it fails.
func (c *Client) session(ctx context.Context) error {
	u, err := ConnectURL(c.cfg.URL, c.cfg.NetworkID, c.cfg.Identity, time.Now())
	if err != nil {
		return err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ws, resp, err := websocket.Dial(dialCtx, u, nil)
	cancel()
	if err != nil {
		if resp != nil {
			rej := rejection(resp)
			if c.cfg.OnReject != nil {
				c.cfg.OnReject(rej)
			}
			return rej
		}
		return err
	}
	ws.SetReadLimit(2 << 20)
	defer ws.CloseNow()
	role := resp.Header.Get("X-Teletype-Role")
	if role == "guest" && c.cfg.OnGuest != nil {
		go c.cfg.OnGuest()
	}

	c.mu.Lock()
	c.ws = ws
	c.role = role
	c.lastErr = nil
	close(c.connected)
	c.mu.Unlock()
	c.log.Info("connected to relay", "url", c.cfg.URL)

	sessCtx, stop := context.WithCancel(ctx)
	defer stop()
	lastPong := time.Now()
	var pongMu sync.Mutex
	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-t.C:
				pongMu.Lock()
				stale := time.Since(lastPong) > pongTimeout
				pongMu.Unlock()
				if stale {
					ws.Close(websocket.StatusGoingAway, "pong timeout")
					return
				}
				wctx, cancel := context.WithTimeout(sessCtx, 10*time.Second)
				_ = ws.Write(wctx, websocket.MessageText, []byte("ping"))
				cancel()
			}
		}
	}()

	defer c.disconnected()
	for {
		typ, data, err := ws.Read(sessCtx)
		if err != nil {
			return err
		}
		if typ == websocket.MessageText {
			if string(data) == "pong" {
				pongMu.Lock()
				lastPong = time.Now()
				pongMu.Unlock()
			}
			continue
		}
		pongMu.Lock()
		lastPong = time.Now() // any traffic proves the connection is alive
		pongMu.Unlock()
		c.handleFrame(data)
	}
}

// disconnected fails every open stream; TLS sessions on top of them will error out and
// callers redial.
func (c *Client) disconnected() {
	c.mu.Lock()
	c.ws = nil
	c.connected = make(chan struct{})
	streams := c.streams
	c.streams = map[streamKey]*stream{}
	c.mu.Unlock()
	for _, s := range streams {
		s.terminate(ErrNotConnected, false)
	}
}

func (c *Client) handleFrame(data []byte) {
	var f relayv1.Frame
	if err := proto.Unmarshal(data, &f); err != nil {
		c.log.Debug("relay: undecodable frame", "err", err)
		return
	}
	if f.GetPeer() == "" {
		var re relayv1.RelayError
		if err := proto.Unmarshal(f.GetPayload(), &re); err == nil {
			c.handleRelayError(&re)
		}
		return
	}
	peer, err := identity.ParseNodeID(f.GetPeer())
	if err != nil {
		return
	}
	m, err := decodeMux(f.GetPayload())
	if err != nil {
		c.log.Debug("relay: bad mux message", "peer", peer.Short(), "err", err)
		return
	}
	// A message from the opener is for a stream the peer opened, and vice versa.
	key := streamKey{peer: peer, id: m.stream, openedByMe: !m.fromOpener}

	switch m.typ {
	case msgOpen:
		if !m.fromOpener {
			return
		}
		s := c.newStream(key)
		if s == nil {
			return
		}
		select {
		case c.accept <- s.userConn():
		default:
			c.log.Warn("relay: accept queue full, resetting stream", "peer", peer.Short())
			s.terminate(errors.New("accept queue full"), true)
		}
	case msgData:
		c.mu.Lock()
		s := c.streams[key]
		c.mu.Unlock()
		if s == nil {
			return
		}
		s.deliver(m.data)
	case msgClose:
		c.mu.Lock()
		s := c.streams[key]
		c.mu.Unlock()
		if s != nil {
			s.remoteClosed()
		}
	}
}

func (c *Client) handleRelayError(re *relayv1.RelayError) {
	c.log.Debug("relay error", "code", re.GetCode(), "message", re.GetMessage(), "peer", re.GetPeer())
	if re.GetCode() != "peer_offline" || re.GetPeer() == "" {
		return
	}
	peer, err := identity.ParseNodeID(re.GetPeer())
	if err != nil {
		return
	}
	c.mu.Lock()
	var dead []*stream
	for k, s := range c.streams {
		if k.peer == peer {
			dead = append(dead, s)
		}
	}
	c.mu.Unlock()
	for _, s := range dead {
		s.terminate(ErrPeerOffline, false)
	}
}

// send writes one mux message to a peer through the relay.
func (c *Client) send(ctx context.Context, peer identity.NodeID, m muxMsg) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws == nil {
		return ErrNotConnected
	}
	b, err := proto.Marshal(&relayv1.Frame{Peer: peer.String(), Payload: encodeMux(m)})
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageBinary, b)
}

// Dial opens a stream to peer through the relay.
func (c *Client) Dial(ctx context.Context, peer identity.NodeID) (net.Conn, error) {
	if err := c.WaitConnected(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.nextID++
	key := streamKey{peer: peer, id: c.nextID, openedByMe: true}
	c.mu.Unlock()
	s := c.newStream(key)
	if s == nil {
		return nil, ErrClosed
	}
	if err := c.send(ctx, peer, muxMsg{typ: msgOpen, fromOpener: true, stream: key.id}); err != nil {
		s.terminate(err, false)
		return nil, err
	}
	return s.userConn(), nil
}

// Listener returns a net.Listener yielding streams that peers open to this node.
func (c *Client) Listener() net.Listener { return listener{c} }

type listener struct{ c *Client }

func (l listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.c.accept:
		return conn, nil
	case <-l.c.done:
		return nil, net.ErrClosed
	}
}

func (l listener) Close() error   { return nil } // the Client's lifetime is controlled by Run's ctx
func (l listener) Addr() net.Addr { return Addr{Relay: l.c.cfg.URL} }

// Addr identifies the relay route to a peer.
type Addr struct {
	Relay string
	Peer  identity.NodeID
}

func (a Addr) Network() string { return "teletype-relay" }
func (a Addr) String() string {
	if a.Peer.IsZero() {
		return "relay:" + a.Relay
	}
	return "relay:" + a.Relay + "#" + a.Peer.Short()
}
