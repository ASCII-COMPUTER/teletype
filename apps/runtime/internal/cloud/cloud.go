// Package cloud is a node's client for TELETYPE's hosted control plane (apps/cloud),
// reached at the hosted relay's origin under /v1/cloud/.
//
// There are no accounts: the network is the account. A node proves who it is by signing
// each request with its node key, and proves the network's membership with the signed
// KB entries that define it (network.created, network.member.added, surface.paired,
// surface.revoked), which the cloud verifies exactly as nodes do. The cloud keeps only
// what those entries say about membership (who admitted whom, which devices are paired),
// never addresses, names or anything else in the KB.
//
// The relay asks the cloud before accepting a connection: members take one of the
// network's relay seats (the plan says how many), paired devices are always let in, and
// anyone else may connect briefly as a guest (to redeem an invite).
package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// Kinds are the KB entry kinds the cloud is sent: the ones that define membership.
// Never node.profile (addresses) or surface.push (tokens).
var Kinds = []string{network.KindCreated, network.KindMemberAdded, surface.KindPaired, surface.KindRevoked}

// PathPrefix is where the cloud API lives on the relay's origin.
const PathPrefix = "/v1/cloud/"

// Entry is a KB entry on the wire: bytes as standard base64, the HLC as a decimal
// string (it doesn't fit a JSON number).
type Entry struct {
	Author    string `json:"author"`
	Seq       uint64 `json:"seq"`
	Prev      string `json:"prev"` // hex; empty for seq 1
	HLC       string `json:"hlc"`
	Kind      string `json:"kind"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// EncodeEntry converts a KB entry for the wire.
func EncodeEntry(e *kb.Entry) Entry {
	prev := ""
	if e.Prev != (kb.Hash{}) {
		prev = hex.EncodeToString(e.Prev[:])
	}
	return Entry{
		Author:    e.Author.String(),
		Seq:       e.Seq,
		Prev:      prev,
		HLC:       strconv.FormatUint(e.HLC, 10),
		Kind:      e.Kind,
		Payload:   base64.StdEncoding.EncodeToString(e.Payload),
		Signature: base64.StdEncoding.EncodeToString(e.Signature),
	}
}

// DecodeEntry converts a wire entry back. It doesn't verify it.
func DecodeEntry(w Entry) (*kb.Entry, error) {
	author, err := identity.ParseNodeID(w.Author)
	if err != nil {
		return nil, err
	}
	e := &kb.Entry{Author: author, Seq: w.Seq, Kind: w.Kind}
	if w.Prev != "" {
		b, err := hex.DecodeString(w.Prev)
		if err != nil || len(b) != len(e.Prev) {
			return nil, errors.New("bad prev")
		}
		copy(e.Prev[:], b)
	}
	if e.HLC, err = strconv.ParseUint(w.HLC, 10, 64); err != nil {
		return nil, errors.New("bad hlc")
	}
	if e.Payload, err = base64.StdEncoding.DecodeString(w.Payload); err != nil {
		return nil, errors.New("bad payload")
	}
	if e.Signature, err = base64.StdEncoding.DecodeString(w.Signature); err != nil {
		return nil, errors.New("bad signature")
	}
	return e, nil
}

// RequestMessage is the string a node signs for a cloud request. path starts at
// PathPrefix, whatever the relay URL's own path. It must match apps/cloud/src/auth.ts.
func RequestMessage(method, path, ts string, body []byte) string {
	sum := sha256.Sum256(body)
	return "teletype-cloud-v1\n" + method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(sum[:])
}

// Error is an error the cloud returned.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("cloud: %d %s", e.Status, e.Code)
}

// Client calls the cloud for one node of one network.
type Client struct {
	// Base is the hosted relay's URL (http(s) or ws(s)); the API is under its origin.
	Base      string
	NetworkID string
	Identity  *identity.Identity
	HTTP      *http.Client
	Now       func() time.Time
}

func (c *Client) url(path string) (string, error) {
	u, err := url.Parse(c.Base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "https"
	case "http", "ws":
		u.Scheme = "http"
	default:
		return "", fmt.Errorf("relay url %q: scheme must be https, wss, http or ws", c.Base)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = ""
	return u.String(), nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return c.send(ctx, method, path, body, "application/json", out)
}

// send makes a signed request with a raw body.
func (c *Client) send(ctx context.Context, method, path string, body []byte, contentType string, out any) error {
	full, err := c.url(path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, full, bytes.NewReader(body))
	if err != nil {
		return err
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	ts := strconv.FormatInt(now().Unix(), 10)
	node := c.Identity.ID().String()
	sig := c.Identity.Sign([]byte(RequestMessage(method, path, ts, body)))
	req.Header.Set("X-Teletype-Node", node)
	req.Header.Set("X-Teletype-Timestamp", ts)
	req.Header.Set("X-Teletype-Signature", base64.RawURLEncoding.EncodeToString(sig))
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	hc := c.HTTP
	if hc == nil {
		timeout := 30 * time.Second
		if len(body) > 1<<20 {
			timeout = 10 * time.Minute // a backup on a slow link
		}
		hc = &http.Client{Timeout: timeout}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Code == "" && e.Message == "" {
			e.Message = fmt.Sprintf("cloud: %s", res.Status)
		}
		return &Error{Status: res.StatusCode, Code: e.Code, Message: e.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("cloud: bad response: %w", err)
	}
	return nil
}

func (c *Client) networkPath(rest string) string {
	return PathPrefix + "networks/" + url.PathEscape(c.NetworkID) + rest
}

// Registered is the cloud's view of a network after a registration.
type Registered struct {
	NetworkID string `json:"networkId"`
	Members   int    `json:"members"`
	Surfaces  int    `json:"surfaces"`
	// Accepted and Rejected count the entries sent: rejected ones failed verification.
	Accepted int `json:"accepted"`
	Rejected int `json:"rejected"`
}

// Register sends the network's membership entries.
func (c *Client) Register(ctx context.Context, entries []*kb.Entry) (*Registered, error) {
	wire := make([]Entry, len(entries))
	for i, e := range entries {
		wire[i] = EncodeEntry(e)
	}
	var out Registered
	if err := c.do(ctx, http.MethodPost, c.networkPath("/membership"), map[string]any{"entries": wire}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Seat is a member holding one of the network's relay seats.
type Seat struct {
	Node     string `json:"node"`
	Since    int64  `json:"since"`    // unix seconds
	LastSeen int64  `json:"lastSeen"` // unix seconds
	// Active seats count against the plan; a seat unused for a while lapses.
	Active bool `json:"active"`
}

// Plan is the network's plan and how much of it is in use.
type Plan struct {
	NetworkID string `json:"networkId"`
	Plan      string `json:"plan"`   // "free", or the paid plan's name
	Status    string `json:"status"` // e.g. "active", "past_due", "canceled"
	// RelayNodes is how many members may use the hosted relay: Free + Paid.
	RelayNodes struct {
		Free    int `json:"free"`
		Paid    int `json:"paid"`
		Allowed int `json:"allowed"`
		Used    int `json:"used"`
	} `json:"relayNodes"`
	Seats []Seat `json:"seats"`
	// SeatIdleDays is how long a seat may go unused before it lapses.
	SeatIdleDays int `json:"seatIdleDays"`
	Billing      struct {
		// Available: the cloud sells seats. Subscribed: the network has a subscription
		// (current or ended), so it has a billing portal.
		Available  bool `json:"available"`
		Subscribed bool `json:"subscribed"`
	} `json:"billing"`
}

// Upgrade is the answer to BuySeats: a checkout to pay, or a changed subscription.
type Upgrade struct {
	URL     string `json:"url"`
	Changed bool   `json:"changed"`
}

// BuySeats sets the network's paid relay seats. Without a subscription, the cloud
// returns a checkout URL; with one, it changes the subscription.
func (c *Client) BuySeats(ctx context.Context, seats int) (*Upgrade, error) {
	var out Upgrade
	if err := c.do(ctx, http.MethodPost, c.networkPath("/billing/upgrade"), map[string]int{"seats": seats}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BillingPortal returns a link to the network's billing portal.
func (c *Client) BillingPortal(ctx context.Context, returnURL string) (string, error) {
	in := map[string]string{}
	if returnURL != "" {
		in["returnUrl"] = returnURL
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.do(ctx, http.MethodPost, c.networkPath("/billing/portal"), in, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// Plan returns the network's plan.
func (c *Client) Plan(ctx context.Context) (*Plan, error) {
	var out Plan
	if err := c.do(ctx, http.MethodGet, c.networkPath(""), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ReleaseSeat frees a member's relay seat (e.g. a machine that's gone).
func (c *Client) ReleaseSeat(ctx context.Context, node string) error {
	return c.do(ctx, http.MethodDelete, c.networkPath("/seats/"+url.PathEscape(node)), nil, nil)
}

// MembershipEntries lists the entries the cloud is sent.
func MembershipEntries(ctx context.Context, store *kb.Store) ([]*kb.Entry, error) {
	return store.ListKinds(ctx, Kinds...)
}
