package surface

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// PairingPrefix starts every pairing code.
const PairingPrefix = "tt-pair-"

// PairingTTL is how long a pairing code works.
const PairingTTL = 10 * time.Minute

// Pairing code errors.
var (
	ErrBadPairing     = errors.New("invalid pairing code")
	ErrPairingExpired = errors.New("pairing code has expired")
)

// EncodePairing renders a pairing as a code (and QR code content).
func EncodePairing(p *teletypev1.SurfacePairing) (string, error) {
	b, err := proto.Marshal(p)
	if err != nil {
		return "", err
	}
	return PairingPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// DecodePairing parses and checks a pairing code. Whitespace is ignored.
func DecodePairing(code string, now time.Time) (*teletypev1.SurfacePairing, identity.NodeID, error) {
	var node identity.NodeID
	code = strings.Join(strings.Fields(code), "")
	raw, ok := strings.CutPrefix(code, PairingPrefix)
	if !ok {
		return nil, node, fmt.Errorf("%w: missing %q prefix", ErrBadPairing, PairingPrefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, node, fmt.Errorf("%w: %v", ErrBadPairing, err)
	}
	var p teletypev1.SurfacePairing
	if err := proto.Unmarshal(b, &p); err != nil {
		return nil, node, fmt.Errorf("%w: %v", ErrBadPairing, err)
	}
	if node, err = identity.ParseNodeID(p.GetNodeId()); err != nil {
		return nil, node, fmt.Errorf("%w: %v", ErrBadPairing, err)
	}
	switch {
	case len(p.GetSecret()) != 32:
		return nil, node, fmt.Errorf("%w: bad secret", ErrBadPairing)
	case len(p.GetAddrs()) == 0 && len(p.GetRelays()) == 0:
		return nil, node, fmt.Errorf("%w: no way to reach the node", ErrBadPairing)
	case now.Unix() > p.GetExpiresUnix():
		return nil, node, ErrPairingExpired
	}
	return &p, node, nil
}
