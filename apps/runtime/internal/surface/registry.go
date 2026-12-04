package surface

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Pairings are KB entries, so every node accepts a surface paired with any of them.
const (
	KindPaired  = "surface.paired"
	KindRevoked = "surface.revoked"
)

// PairedPayload records a surface's pairing.
type PairedPayload struct {
	// Surface is its Ed25519 public key, hex.
	Surface  string `json:"surface"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// RevokedPayload records that a surface may no longer connect. Revocation is
// permanent: a device pairs again with a new key.
type RevokedPayload struct {
	Surface string `json:"surface"`
}

// Surface is a paired device.
type Surface struct {
	// ID is its Ed25519 public key, hex.
	ID       string
	Name     string
	Platform string
	PairedBy identity.NodeID
	PairedAt time.Time
	// Key is its X25519 static key, which it proves on every link.
	Key []byte
}

// Errors.
var (
	ErrRevoked    = errors.New("this device was unpaired; reset it and pair again")
	ErrNotSurface = errors.New("not a surface key")
)

// Registry reads and records pairings.
type Registry struct {
	Store *kb.Store
	// Trusted reports whether a node's entries about surfaces count: this node's own,
	// and other members'.
	Trusted func(ctx context.Context, author identity.NodeID) bool

	mu     sync.Mutex
	cached []Surface
	at     time.Time
}

// cacheFor bounds how stale a lookup can be, e.g. after another node revokes a surface.
const cacheFor = 5 * time.Second

// ParseID checks a surface ID and returns its Ed25519 key.
func ParseID(id string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(strings.TrimSpace(id))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, ErrNotSurface
	}
	if _, err := PublicKey(b); err != nil {
		return nil, ErrNotSurface
	}
	return b, nil
}

// List returns the paired surfaces, most recently paired first.
func (r *Registry) List(ctx context.Context) ([]Surface, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached != nil && time.Since(r.at) < cacheFor {
		return r.cached, nil
	}
	entries, err := r.Store.ListKinds(ctx, KindPaired, KindRevoked)
	if err != nil {
		return nil, err
	}
	revoked := map[string]bool{}
	paired := map[string]Surface{}
	trusted := r.trusted()
	for _, e := range entries {
		if !trusted(ctx, e.Author) {
			continue
		}
		switch e.Kind {
		case KindRevoked:
			var p RevokedPayload
			if json.Unmarshal(e.Payload, &p) == nil {
				revoked[strings.ToLower(p.Surface)] = true
			}
		case KindPaired:
			var p PairedPayload
			if json.Unmarshal(e.Payload, &p) != nil {
				continue
			}
			pub, err := ParseID(p.Surface)
			if err != nil {
				continue
			}
			key, _ := PublicKey(pub)
			id := hex.EncodeToString(pub)
			at := kb.HLCTime(e.HLC)
			// The latest pairing names the device.
			if prev, ok := paired[id]; ok && prev.PairedAt.After(at) {
				continue
			}
			paired[id] = Surface{ID: id, Name: p.Name, Platform: p.Platform, PairedBy: e.Author, PairedAt: at, Key: key}
		}
	}
	out := []Surface{}
	for id, s := range paired {
		if !revoked[id] {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Surface) int { return b.PairedAt.Compare(a.PairedAt) })
	r.cached, r.at = out, time.Now()
	return out, nil
}

// Lookup finds the paired surface with an X25519 key.
func (r *Registry) Lookup(ctx context.Context, key []byte) (Surface, bool) {
	if len(key) == 0 {
		return Surface{}, false
	}
	list, err := r.List(ctx)
	if err != nil {
		return Surface{}, false
	}
	for _, s := range list {
		if bytes.Equal(s.Key, key) {
			return s, true
		}
	}
	return Surface{}, false
}

// Get finds a paired surface by ID.
func (r *Registry) Get(ctx context.Context, id string) (Surface, bool) {
	list, err := r.List(ctx)
	if err != nil {
		return Surface{}, false
	}
	id = strings.ToLower(strings.TrimSpace(id))
	for _, s := range list {
		if s.ID == id {
			return s, true
		}
	}
	return Surface{}, false
}

// Pair records a surface, identified by its Ed25519 key, whose link proved X25519 key
// linkKey. A revoked surface can't pair again.
func (r *Registry) Pair(ctx context.Context, id ed25519.PublicKey, linkKey []byte, name, platform string) (Surface, error) {
	key, err := PublicKey(id)
	if err != nil {
		return Surface{}, ErrNotSurface
	}
	if !bytes.Equal(key, linkKey) {
		return Surface{}, fmt.Errorf("%w: it doesn't match the link's key", ErrNotSurface)
	}
	hexID := hex.EncodeToString(id)
	if r.isRevoked(ctx, hexID) {
		return Surface{}, ErrRevoked
	}
	b, _ := json.Marshal(PairedPayload{Surface: hexID, Name: clip(name, 80), Platform: clip(platform, 40)})
	if _, err := r.Store.Append(ctx, KindPaired, b); err != nil {
		return Surface{}, err
	}
	r.invalidate()
	s, ok := r.Get(ctx, hexID)
	if !ok {
		return Surface{}, errors.New("the pairing wasn't recorded")
	}
	return s, nil
}

// Revoke unpairs a surface, on every node.
func (r *Registry) Revoke(ctx context.Context, id string) error {
	pub, err := ParseID(id)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(RevokedPayload{Surface: hex.EncodeToString(pub)})
	if _, err := r.Store.Append(ctx, KindRevoked, b); err != nil {
		return err
	}
	r.invalidate()
	return nil
}

func (r *Registry) isRevoked(ctx context.Context, id string) bool {
	entries, err := r.Store.ListKinds(ctx, KindRevoked)
	if err != nil {
		return false
	}
	trusted := r.trusted()
	for _, e := range entries {
		var p RevokedPayload
		if trusted(ctx, e.Author) && json.Unmarshal(e.Payload, &p) == nil && strings.EqualFold(p.Surface, id) {
			return true
		}
	}
	return false
}

// trusted memoizes Trusted for one pass over the entries.
func (r *Registry) trusted() func(context.Context, identity.NodeID) bool {
	seen := map[identity.NodeID]bool{}
	return func(ctx context.Context, id identity.NodeID) bool {
		ok, done := seen[id]
		if !done {
			ok = r.Trusted(ctx, id)
			seen[id] = ok
		}
		return ok
	}
}

func (r *Registry) invalidate() {
	r.mu.Lock()
	r.cached = nil
	r.mu.Unlock()
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}
