// Package backup makes encrypted backups of the knowledge base on the hosted relay's
// control plane, and restores them.
//
// Everything hangs off one 256-bit key, which the user holds as a recovery code
// ("tt-backup-…"). From it come the vault ID (where the backups are), a restore token
// (the cloud stores only its SHA-256) and the AES-256-GCM key that seals snapshots. The
// cloud sees ciphertext, sizes and times; the code alone is enough to restore, with no
// member node left.
package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// CodePrefix starts every recovery code.
const CodePrefix = "tt-backup-"

// Key is a network's backup key.
type Key [32]byte

var codeEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewKey makes a random key.
func NewKey() (Key, error) {
	var k Key
	_, err := rand.Read(k[:])
	return k, err
}

func (k Key) checksum() []byte {
	h := sha256.Sum256(append([]byte("teletype-backup-code\x00"), k[:]...))
	return h[:2]
}

// Code is the key as a recovery code: the prefix, then the key and a 2-byte checksum in
// lowercase base32, in groups of five.
func (k Key) Code() string {
	raw := codeEncoding.EncodeToString(append(k[:], k.checksum()...))
	raw = strings.ToLower(raw)
	var groups []string
	for i := 0; i < len(raw); i += 5 {
		groups = append(groups, raw[i:min(i+5, len(raw))])
	}
	return CodePrefix + strings.Join(groups, "-")
}

// ErrBadCode means a recovery code didn't parse or its checksum failed (a typo).
var ErrBadCode = errors.New("that isn't a valid recovery code; check it for typos")

// ParseCode reads a recovery code, ignoring case, spaces and dashes.
func ParseCode(s string) (Key, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("-", "", " ", "", "\n", "", "\r", "", "\t", "").Replace(s)
	// The prefix, however it was separated: "ttbackup" and 55 code characters.
	if prefix := strings.ReplaceAll(CodePrefix, "-", ""); len(s) == len(prefix)+55 {
		s = strings.TrimPrefix(s, prefix)
	}
	raw, err := codeEncoding.DecodeString(strings.ToUpper(s))
	var k Key
	if err != nil || len(raw) != len(k)+2 {
		return k, ErrBadCode
	}
	copy(k[:], raw)
	if string(k.checksum()) != string(raw[len(k):]) {
		return Key{}, ErrBadCode
	}
	return k, nil
}

func (k Key) derive(info string, n int) []byte {
	out, err := hkdf.Key(sha256.New, k[:], nil, "teletype-backup-v1 "+info, n)
	if err != nil {
		panic(err) // only for impossible lengths
	}
	return out
}

// VaultID names where the network's backups are: 32 hex chars.
func (k Key) VaultID() string { return hex.EncodeToString(k.derive("vault", 16)) }

// Token opens the vault for a restore.
func (k Key) Token() string { return base64.RawURLEncoding.EncodeToString(k.derive("token", 32)) }

// AuthHash is what the cloud keeps of the token: hex SHA-256 of it.
func (k Key) AuthHash() string {
	h := sha256.Sum256([]byte(k.Token()))
	return hex.EncodeToString(h[:])
}

// sealed is "TTBK", a version byte, a 12-byte nonce, then AES-256-GCM ciphertext. The
// header and vault ID are authenticated as associated data.
const (
	magic       = "TTBK"
	sealVersion = 1
	headerLen   = len(magic) + 1 + 12
)

func (k Key) aead() cipher.AEAD {
	block, err := aes.NewCipher(k.derive("seal", 32))
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return g
}

func (k Key) ad(header []byte) []byte {
	return append(append([]byte{}, header...), k.VaultID()...)
}

// Seal encrypts a snapshot.
func (k Key) Seal(plain []byte) ([]byte, error) {
	out := make([]byte, headerLen, headerLen+len(plain)+16)
	copy(out, magic)
	out[len(magic)] = sealVersion
	if _, err := rand.Read(out[len(magic)+1 : headerLen]); err != nil {
		return nil, err
	}
	return k.aead().Seal(out, out[len(magic)+1:headerLen], plain, k.ad(out[:headerLen])), nil
}

// ErrNotOurs means a sealed snapshot didn't open with this key (or was damaged).
var ErrNotOurs = errors.New("backup: snapshot doesn't open with this recovery code, or is damaged")

// Open decrypts a sealed snapshot.
func (k Key) Open(sealed []byte) ([]byte, error) {
	if len(sealed) < headerLen+16 || string(sealed[:len(magic)]) != magic {
		return nil, ErrNotOurs
	}
	if v := sealed[len(magic)]; v != sealVersion {
		return nil, fmt.Errorf("backup: snapshot format %d is newer than this node understands", v)
	}
	plain, err := k.aead().Open(nil, sealed[len(magic)+1:headerLen], sealed[headerLen:], k.ad(sealed[:headerLen]))
	if err != nil {
		return nil, ErrNotOurs
	}
	return plain, nil
}
