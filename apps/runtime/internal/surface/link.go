// Package surface is the link between a node and its surfaces: phones, desktop apps
// and browsers that pair with a node to use it. Surfaces aren't members of the
// network, and they can't pin self-signed TLS certificates (browsers and React Native
// can't), so the link is encrypted end to end inside whatever carries it: a WebSocket
// straight to the node's peer port, or a stream through the relay.
//
// The channel is Noise IK (Noise_IK_25519_ChaChaPoly_SHA256): the surface knows the
// node's key from the pairing code and proves its own, so both ends are authenticated
// in one round trip. Static keys are the Ed25519 identities converted to X25519. HTTP
// requests travel over the channel as frames (see frames.go), so the node serves its
// ordinary Connect API to surfaces.
package surface

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha512"
	"errors"
	"fmt"
	"sync"
	"time"

	"filippo.io/edwards25519"
	"github.com/flynn/noise"
)

// Prologue binds handshakes to this protocol and version.
const Prologue = "teletype-surface-v1"

// MaxMessage is the largest message on the link, ciphertext included (Noise's limit).
const MaxMessage = noise.MaxMsgLen

var suite = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashSHA256)

// handshakeTimeout bounds the handshake, so idle connections don't linger.
const handshakeTimeout = 15 * time.Second

// Errors.
var (
	ErrClosed    = errors.New("surface link closed")
	ErrHandshake = errors.New("surface handshake failed")
)

// MsgConn carries whole messages: WebSocket messages, or length-prefixed messages on a
// relayed stream.
type MsgConn interface {
	ReadMessage(ctx context.Context) ([]byte, error)
	WriteMessage(ctx context.Context, b []byte) error
	Close() error
}

// StaticKey is the X25519 key pair for an Ed25519 private key, as libsodium's
// crypto_sign_ed25519_sk_to_curve25519 derives it.
func StaticKey(priv ed25519.PrivateKey) (noise.DHKey, error) {
	h := sha512.Sum512(priv.Seed())
	sk := h[:32]
	sk[0] &= 248
	sk[31] &= 127
	sk[31] |= 64
	k, err := ecdh.X25519().NewPrivateKey(sk)
	if err != nil {
		return noise.DHKey{}, err
	}
	return noise.DHKey{Private: sk, Public: k.PublicKey().Bytes()}, nil
}

// PublicKey is the X25519 form of an Ed25519 public key.
func PublicKey(pub ed25519.PublicKey) ([]byte, error) {
	p, err := new(edwards25519.Point).SetBytes(pub)
	if err != nil {
		return nil, fmt.Errorf("not an Ed25519 public key: %w", err)
	}
	return p.BytesMontgomery(), nil
}

// Link is an established, encrypted channel. One goroutine may Recv while others Send.
type Link struct {
	conn MsgConn
	// Remote is the other end's X25519 static key.
	Remote []byte

	wmu sync.Mutex
	enc *noise.CipherState
	dec *noise.CipherState
}

// Accept performs the responder's side of the handshake (the node's).
func Accept(ctx context.Context, c MsgConn, static noise.DHKey) (*Link, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   suite,
		Pattern:       noise.HandshakeIK,
		Initiator:     false,
		Prologue:      []byte(Prologue),
		StaticKeypair: static,
	})
	if err != nil {
		return nil, err
	}
	msg, err := c.ReadMessage(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := hs.ReadMessage(nil, msg); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHandshake, err)
	}
	out, cs1, cs2, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHandshake, err)
	}
	if err := c.WriteMessage(ctx, out); err != nil {
		return nil, err
	}
	// cs1 encrypts initiator to responder, cs2 the other way.
	return &Link{conn: c, Remote: hs.PeerStatic(), enc: cs2, dec: cs1}, nil
}

// Dial performs the initiator's side of the handshake (the surface's), to a node whose
// X25519 static key is peer.
func Dial(ctx context.Context, c MsgConn, static noise.DHKey, peer []byte) (*Link, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   suite,
		Pattern:       noise.HandshakeIK,
		Initiator:     true,
		Prologue:      []byte(Prologue),
		StaticKeypair: static,
		PeerStatic:    peer,
	})
	if err != nil {
		return nil, err
	}
	out, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := c.WriteMessage(ctx, out); err != nil {
		return nil, err
	}
	msg, err := c.ReadMessage(ctx)
	if err != nil {
		return nil, err
	}
	_, cs1, cs2, err := hs.ReadMessage(nil, msg)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHandshake, err)
	}
	return &Link{conn: c, Remote: peer, enc: cs1, dec: cs2}, nil
}

// Send encrypts and sends one message (at most MaxMessage-16 bytes of plaintext).
func (l *Link) Send(ctx context.Context, plaintext []byte) error {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	if l.enc == nil {
		return ErrClosed
	}
	// Encrypting uses up a nonce, so a message that's encrypted must be sent, or the
	// other end can't decrypt anything after it: check ctx first, and end the link if
	// the write fails anyway.
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := l.enc.Encrypt(nil, nil, plaintext)
	if err != nil {
		return err
	}
	if err := l.conn.WriteMessage(ctx, out); err != nil {
		l.enc = nil
		l.conn.Close()
		return err
	}
	return nil
}

// Recv receives and decrypts one message. Only one goroutine may call it.
func (l *Link) Recv(ctx context.Context) ([]byte, error) {
	msg, err := l.conn.ReadMessage(ctx)
	if err != nil {
		return nil, err
	}
	b, err := l.dec.Decrypt(nil, nil, msg)
	if err != nil {
		return nil, fmt.Errorf("surface link: %w", err)
	}
	return b, nil
}

// Close closes the underlying connection.
func (l *Link) Close() error { return l.conn.Close() }
