package network

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// InvitePrefix starts every invite code.
const InvitePrefix = "tt-invite-"

// Invite errors.
var (
	ErrBadInvite     = errors.New("invalid invite code")
	ErrInviteExpired = errors.New("invite has expired")
)

// EncodeInvite renders an invite as a copy-pasteable code.
func EncodeInvite(inv *teletypev1.Invite) (string, error) {
	b, err := proto.Marshal(inv)
	if err != nil {
		return "", err
	}
	return InvitePrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// DecodeInvite parses and validates an invite code. Whitespace (e.g. from line
// wrapping when the code was pasted) is ignored.
func DecodeInvite(code string, now time.Time) (*teletypev1.Invite, identity.NodeID, error) {
	var inviter identity.NodeID
	code = strings.Join(strings.Fields(code), "")
	raw, ok := strings.CutPrefix(code, InvitePrefix)
	if !ok {
		return nil, inviter, fmt.Errorf("%w: missing %q prefix", ErrBadInvite, InvitePrefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, inviter, fmt.Errorf("%w: %v", ErrBadInvite, err)
	}
	var inv teletypev1.Invite
	if err := proto.Unmarshal(b, &inv); err != nil {
		return nil, inviter, fmt.Errorf("%w: %v", ErrBadInvite, err)
	}
	if inviter, err = identity.ParseNodeID(inv.GetInviter()); err != nil {
		return nil, inviter, fmt.Errorf("%w: %v", ErrBadInvite, err)
	}
	switch {
	case inv.GetNetworkId() == "":
		return nil, inviter, fmt.Errorf("%w: missing network id", ErrBadInvite)
	case len(inv.GetSecret()) != 32:
		return nil, inviter, fmt.Errorf("%w: bad secret", ErrBadInvite)
	case len(inv.GetAddrs()) == 0:
		return nil, inviter, fmt.Errorf("%w: no addresses", ErrBadInvite)
	case now.Unix() > inv.GetExpiresUnix():
		return nil, inviter, ErrInviteExpired
	}
	return &inv, inviter, nil
}

// Invites tracks outstanding invite secrets on the inviting node. Secrets are kept in
// memory only (as hashes), so restarting the node revokes every pending invite.
type Invites struct {
	mu      sync.Mutex
	pending map[[sha256.Size]byte]time.Time
}

// NewInvites returns an empty registry.
func NewInvites() *Invites {
	return &Invites{pending: map[[sha256.Size]byte]time.Time{}}
}

// New creates a one-time secret valid for ttl.
func (r *Invites) New(ttl time.Duration) (secret []byte, expires time.Time, err error) {
	secret = make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, time.Time{}, err
	}
	expires = time.Now().Add(ttl)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending[sha256.Sum256(secret)] = expires
	return secret, expires, nil
}

// Redeem consumes a secret. It reports false if the secret is unknown, already used,
// or expired.
func (r *Invites) Redeem(secret []byte, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, exp := range r.pending {
		if now.After(exp) {
			delete(r.pending, k)
		}
	}
	key := sha256.Sum256(secret)
	if _, ok := r.pending[key]; !ok {
		return false
	}
	delete(r.pending, key)
	return true
}
