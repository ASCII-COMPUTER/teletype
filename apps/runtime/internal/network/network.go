// Package network defines a TELETYPE network: the set of nodes that share one
// knowledge base.
//
// Membership lives in the knowledge base itself, so it replicates like everything else:
//
//   - network.created: written once by the founder. The network ID is a hash of the
//     founder's key and a nonce, so nobody else can claim to have founded it.
//   - network.member.added: an existing member admits a new node (after it redeems an
//     invite). Only entries authored by members count.
//   - node.profile: each node publishes its own name and peer addresses.
package network

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Entry kinds that define membership.
const (
	KindCreated     = "network.created"
	KindMemberAdded = "network.member.added"
	KindNodeProfile = "node.profile"
)

// CreatedPayload is the payload of a network.created entry.
type CreatedPayload struct {
	NetworkID string `json:"network_id"`
	Nonce     string `json:"nonce"` // hex
}

// MemberAddedPayload is the payload of a network.member.added entry.
type MemberAddedPayload struct {
	NetworkID string   `json:"network_id"`
	Node      string   `json:"node"`
	Name      string   `json:"name,omitempty"`
	Addrs     []string `json:"addrs,omitempty"`
	Relays    []string `json:"relays,omitempty"`
}

// ProfilePayload is the payload of a node.profile entry. Only a node's own profile
// entries describe it.
type ProfilePayload struct {
	NetworkID string   `json:"network_id"`
	Name      string   `json:"name,omitempty"`
	Addrs     []string `json:"addrs,omitempty"`
	Relays    []string `json:"relays,omitempty"`
	OS        string   `json:"os,omitempty"`
	Arch      string   `json:"arch,omitempty"`
	Version   string   `json:"version,omitempty"`
	// Capabilities are what the node offers specialists (see specialist.DetectCapabilities).
	Capabilities []string `json:"capabilities,omitempty"`
}

const idDomain = "teletype-network-v1\x00"

// DeriveID computes a network ID from its founder and nonce: 32 lowercase hex chars.
func DeriveID(founder identity.NodeID, nonce []byte) string {
	h := sha256.New()
	h.Write([]byte(idDomain))
	h.Write(founder[:])
	h.Write(nonce)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Found creates a new network with this node as its founder by appending a
// network.created entry. It returns the new network ID.
func Found(ctx context.Context, store *kb.Store) (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	id := DeriveID(store.Self(), nonce)
	payload, err := json.Marshal(CreatedPayload{NetworkID: id, Nonce: hex.EncodeToString(nonce)})
	if err != nil {
		return "", err
	}
	if _, err := store.Append(ctx, KindCreated, payload); err != nil {
		return "", err
	}
	return id, nil
}

// State is this node's local record of which network it belongs to (network.json in
// the data directory). It isn't replicated.
type State struct {
	path  string
	mu    sync.RWMutex
	id    string
	relay string
}

type stateFile struct {
	NetworkID string `json:"network_id"`
	// RelayURL is the relay learned from the invite this node joined with. A relay set
	// in the node config takes precedence.
	RelayURL string `json:"relay_url,omitempty"`
}

// LoadState reads network.json from dataDir; a missing file means no network yet.
func LoadState(dataDir string) (*State, error) {
	s := &State{path: filepath.Join(dataDir, "network.json")}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f stateFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	s.id, s.relay = f.NetworkID, f.RelayURL
	return s, nil
}

// ID returns the current network ID, or "" if none.
func (s *State) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.id
}

// Relay returns the relay URL learned when joining, or "".
func (s *State) Relay() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.relay
}

// Set records the network ID and relay URL and persists them.
func (s *State) Set(id, relay string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(stateFile{NetworkID: id, RelayURL: relay}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.id, s.relay = id, relay
	return nil
}
