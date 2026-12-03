// Package kb implements TELETYPE's shared knowledge base.
//
// The knowledge base is a set of append-only logs, one per node. Each node is the only
// writer to its own log, so logs never conflict. Entries are hash-chained and signed by
// the author's node key; any node can verify any entry it receives, whichever route or
// relay it came through. Nodes replicate by exchanging version vectors and pulling
// what they're missing (see Sync).
package kb

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Limits on entry contents.
const (
	MaxKindLen    = 128
	MaxPayloadLen = 1 << 20 // 1 MiB
)

// signingDomain separates KB signatures from any other use of the node key.
const signingDomain = "teletype-kb-entry-v1\x00"

// Hash is a SHA-256 digest of an entry's signed bytes.
type Hash [sha256.Size]byte

// Entry is one record in a node's log.
type Entry struct {
	Author    identity.NodeID
	Seq       uint64 // 1-based position in the author's log
	Prev      Hash   // hash of entry Seq-1; zero for Seq 1
	HLC       uint64
	Kind      string
	Payload   []byte
	Signature []byte
}

// SignedBytes returns the canonical encoding covered by the signature. Changing it is
// a breaking protocol change: bump signingDomain.
func (e *Entry) SignedBytes() []byte {
	b := make([]byte, 0, len(signingDomain)+32+8+32+8+2*binary.MaxVarintLen64+len(e.Kind)+len(e.Payload))
	b = append(b, signingDomain...)
	b = append(b, e.Author[:]...)
	b = binary.BigEndian.AppendUint64(b, e.Seq)
	b = append(b, e.Prev[:]...)
	b = binary.BigEndian.AppendUint64(b, e.HLC)
	b = binary.AppendUvarint(b, uint64(len(e.Kind)))
	b = append(b, e.Kind...)
	b = binary.AppendUvarint(b, uint64(len(e.Payload)))
	b = append(b, e.Payload...)
	return b
}

// Hash returns the entry's hash, which the next entry in the log references as Prev.
func (e *Entry) Hash() Hash { return sha256.Sum256(e.SignedBytes()) }

// Validation errors.
var (
	ErrBadSignature = errors.New("kb: invalid signature")
	ErrInvalidEntry = errors.New("kb: invalid entry")
)

// ValidateFields checks everything except the signature.
func (e *Entry) ValidateFields() error {
	switch {
	case e.Author.IsZero():
		return fmt.Errorf("%w: missing author", ErrInvalidEntry)
	case e.Seq == 0:
		return fmt.Errorf("%w: seq must be >= 1", ErrInvalidEntry)
	case e.Seq == 1 && e.Prev != Hash{}:
		return fmt.Errorf("%w: first entry must have empty prev", ErrInvalidEntry)
	case e.Seq > 1 && e.Prev == Hash{}:
		return fmt.Errorf("%w: entry %d missing prev", ErrInvalidEntry, e.Seq)
	case e.HLC == 0:
		return fmt.Errorf("%w: missing hlc", ErrInvalidEntry)
	}
	return ValidateContent(e.Kind, e.Payload)
}

// ValidateContent checks a kind and payload before they are written.
func ValidateContent(kind string, payload []byte) error {
	switch {
	case kind == "":
		return fmt.Errorf("%w: kind is required", ErrInvalidEntry)
	case len(kind) > MaxKindLen:
		return fmt.Errorf("%w: kind longer than %d bytes", ErrInvalidEntry, MaxKindLen)
	case !utf8.ValidString(kind):
		return fmt.Errorf("%w: kind is not valid UTF-8", ErrInvalidEntry)
	case len(payload) > MaxPayloadLen:
		return fmt.Errorf("%w: payload larger than %d bytes", ErrInvalidEntry, MaxPayloadLen)
	}
	return nil
}

// Verify checks the entry's fields and its author's signature.
func (e *Entry) Verify() error {
	if err := e.ValidateFields(); err != nil {
		return err
	}
	if !identity.Verify(e.Author, e.SignedBytes(), e.Signature) {
		return ErrBadSignature
	}
	return nil
}
