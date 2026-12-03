// Package identity manages a node's Ed25519 keypair.
//
// The public key is the node's ID: it is the node's network address and the key that
// signs every knowledge-base entry the node writes. There are no accounts.
package identity

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base32"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Prefix is prepended to the base32 encoding of a node's public key.
const Prefix = "tt1"

const pemType = "TELETYPE NODE KEY"

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NodeID is a node's Ed25519 public key.
type NodeID [ed25519.PublicKeySize]byte

// String renders the ID as "tt1" + lowercase unpadded base32.
func (id NodeID) String() string {
	return Prefix + strings.ToLower(b32.EncodeToString(id[:]))
}

// Short returns a short, human-friendly form for logs and UIs. Not unique; never use
// it as an identifier.
func (id NodeID) Short() string {
	s := id.String()
	return s[:len(Prefix)+8]
}

// PublicKey returns the ID as an ed25519.PublicKey.
func (id NodeID) PublicKey() ed25519.PublicKey { return ed25519.PublicKey(id[:]) }

// IsZero reports whether the ID is unset.
func (id NodeID) IsZero() bool { return id == NodeID{} }

// ParseNodeID parses the output of NodeID.String.
func ParseNodeID(s string) (NodeID, error) {
	var id NodeID
	rest, ok := strings.CutPrefix(s, Prefix)
	if !ok {
		return id, fmt.Errorf("node id %q: missing %q prefix", s, Prefix)
	}
	raw, err := b32.DecodeString(strings.ToUpper(rest))
	if err != nil {
		return id, fmt.Errorf("node id %q: %w", s, err)
	}
	if len(raw) != len(id) {
		return id, fmt.Errorf("node id %q: decoded to %d bytes, want %d", s, len(raw), len(id))
	}
	copy(id[:], raw)
	return id, nil
}

// NodeIDFromBytes converts a raw 32-byte public key.
func NodeIDFromBytes(b []byte) (NodeID, error) {
	var id NodeID
	if len(b) != len(id) {
		return id, fmt.Errorf("node id: got %d bytes, want %d", len(b), len(id))
	}
	copy(id[:], b)
	return id, nil
}

// Verify checks an Ed25519 signature made by the node with the given ID.
func Verify(id NodeID, msg, sig []byte) bool {
	return len(sig) == ed25519.SignatureSize && ed25519.Verify(id.PublicKey(), msg, sig)
}

// Identity is a node's private key.
type Identity struct {
	priv ed25519.PrivateKey
	id   NodeID
}

// Generate creates a new random identity.
func Generate() (*Identity, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return fromPrivate(priv), nil
}

// FromSeed derives an identity from a 32-byte seed. Intended for tests.
func FromSeed(seed []byte) (*Identity, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("seed: got %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return fromPrivate(ed25519.NewKeyFromSeed(seed)), nil
}

func fromPrivate(priv ed25519.PrivateKey) *Identity {
	var id NodeID
	copy(id[:], priv.Public().(ed25519.PublicKey))
	return &Identity{priv: priv, id: id}
}

// ID returns the node ID (public key).
func (i *Identity) ID() NodeID { return i.id }

// Sign signs msg with the node key.
func (i *Identity) Sign(msg []byte) []byte { return ed25519.Sign(i.priv, msg) }

// Signer exposes the node key as a crypto.Signer, e.g. for self-signed TLS
// certificates. The key itself never leaves this package's types.
func (i *Identity) Signer() crypto.Signer { return i.priv }

// LoadOrCreate reads the identity at path, generating and saving a new one if the file
// does not exist. created reports whether a new identity was generated.
func LoadOrCreate(path string) (ident *Identity, created bool, err error) {
	ident, err = Load(path)
	if err == nil {
		return ident, false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	ident, err = Generate()
	if err != nil {
		return nil, false, err
	}
	if err := ident.Save(path); err != nil {
		return nil, false, err
	}
	return ident, true, nil
}

// Load reads an identity from a PEM file.
func Load(path string) (*Identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != pemType {
		return nil, fmt.Errorf("%s: not a %s PEM file", path, pemType)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: key is %T, want ed25519", path, key)
	}
	return fromPrivate(priv), nil
}

// Save writes the identity as a PEM file readable only by the current user. It refuses
// to overwrite an existing file, so a node key is never silently replaced.
func (i *Identity) Save(path string) error {
	der, err := x509.MarshalPKCS8PrivateKey(i.priv)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := pem.Encode(f, &pem.Block{Type: pemType, Bytes: der}); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
