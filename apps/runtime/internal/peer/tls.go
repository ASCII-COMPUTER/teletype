// Package peer connects nodes to each other: mutually authenticated TLS pinned to node
// keys, the node-to-node PeerService, pairing, and background knowledge-base sync.
package peer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Every node presents a self-signed X.509 certificate for its Ed25519 node key. Peers
// don't use certificate authorities: they pin the expected node ID (the public key)
// instead. The TLS 1.3 handshake proves possession of the key, so a connection that
// passes these checks is end-to-end authenticated to that node, whatever route or
// relay carried it.

// Certificate creates a fresh self-signed certificate for the node key.
func Certificate(ident *identity.Identity) (tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: ident.ID().String()},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, ident.ID().PublicKey(), ident.Signer())
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: ident.Signer(), Leaf: leaf}, nil
}

// NodeIDFromCert extracts the node ID from a peer's certificate.
func NodeIDFromCert(cert *x509.Certificate) (identity.NodeID, error) {
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return identity.NodeID{}, fmt.Errorf("peer certificate key is %T, want ed25519", cert.PublicKey)
	}
	return identity.NodeIDFromBytes(pub)
}

func peerNodeID(rawCerts [][]byte) (identity.NodeID, error) {
	if len(rawCerts) == 0 {
		return identity.NodeID{}, errors.New("peer presented no certificate")
	}
	cert, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return identity.NodeID{}, err
	}
	return NodeIDFromCert(cert)
}

// ServerConfig accepts any peer that proves it owns an Ed25519 node key. Whether that
// node may do anything is decided per request (see PeerFromContext).
func ServerConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequireAnyClientCert,
		NextProtos:   []string{"h2", "http/1.1"},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			_, err := peerNodeID(rawCerts)
			return err
		},
	}
}

// ErrWrongPeer means the remote end proved ownership of a different node key than the
// one we dialed.
var ErrWrongPeer = errors.New("peer presented a different node key than expected")

// ClientConfig connects only to the node with the expected ID.
func ClientConfig(cert tls.Certificate, expect identity.NodeID) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
		// Chain verification is replaced by key pinning below. The handshake itself
		// still verifies the server's signature over the transcript.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("peer presented no certificate")
			}
			got, err := NodeIDFromCert(cs.PeerCertificates[0])
			if err != nil {
				return err
			}
			if got != expect {
				return fmt.Errorf("%w: dialed %s, got %s", ErrWrongPeer, expect.Short(), got.Short())
			}
			return nil
		},
	}
}

type peerKey struct{}

// PeerFromContext returns the authenticated node ID of the caller of a peer RPC.
func PeerFromContext(ctx context.Context) (identity.NodeID, bool) {
	id, ok := ctx.Value(peerKey{}).(identity.NodeID)
	return id, ok
}

// withPeerID puts the TLS-authenticated caller's node ID into the request context.
func withPeerID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusUnauthorized)
			return
		}
		id, err := NodeIDFromCert(r.TLS.PeerCertificates[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, id)))
	})
}
