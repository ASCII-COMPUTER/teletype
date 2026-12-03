package network

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Member is one node in the network.
type Member struct {
	ID      identity.NodeID
	Name    string
	Addrs   []string
	Relays  []string
	Founder bool
	// AddedBy is the member that admitted this node (zero for the founder).
	AddedBy identity.NodeID
	// Profile fields, from the node's own latest node.profile entry.
	OS, Arch, Version string
	Capabilities      []string
}

// Membership is the member list of one network, derived from the knowledge base.
type Membership struct {
	NetworkID string
	Founder   identity.NodeID
	Members   map[identity.NodeID]*Member
}

// Has reports whether id is a member.
func (m *Membership) Has(id identity.NodeID) bool {
	_, ok := m.Members[id]
	return ok
}

// Sorted returns members ordered founder first, then by name and ID.
func (m *Membership) Sorted() []*Member {
	out := make([]*Member, 0, len(m.Members))
	for _, mem := range m.Members {
		out = append(out, mem)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Founder != out[j].Founder {
			return out[i].Founder
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out
}

// Load derives the membership of networkID from the store.
func Load(ctx context.Context, store *kb.Store, networkID string) (*Membership, error) {
	entries, err := store.ListKinds(ctx, KindCreated, KindMemberAdded, KindNodeProfile)
	if err != nil {
		return nil, err
	}
	return Derive(entries, networkID), nil
}

// Derive computes membership from network entries (in any order). Entries that are
// malformed, belong to another network, or are authored by non-members are ignored.
func Derive(entries []*kb.Entry, networkID string) *Membership {
	m := &Membership{NetworkID: networkID, Members: map[identity.NodeID]*Member{}}
	if networkID == "" {
		return m
	}

	// 1. The founder: the author whose key and nonce hash to the network ID.
	for _, e := range entries {
		if e.Kind != KindCreated {
			continue
		}
		var p CreatedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.NetworkID != networkID {
			continue
		}
		nonce, err := hex.DecodeString(p.Nonce)
		if err != nil || DeriveID(e.Author, nonce) != networkID {
			continue
		}
		m.Founder = e.Author
		m.Members[e.Author] = &Member{ID: e.Author, Founder: true}
		break
	}
	if m.Founder.IsZero() {
		return m
	}

	// 2. Admissions. An admission only counts if its author is already a member, and
	// entries can arrive in any order, so iterate until nothing changes.
	type admission struct {
		by identity.NodeID
		p  MemberAddedPayload
		id identity.NodeID
	}
	var pending []admission
	for _, e := range entries {
		if e.Kind != KindMemberAdded {
			continue
		}
		var p MemberAddedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.NetworkID != networkID {
			continue
		}
		id, err := identity.ParseNodeID(p.Node)
		if err != nil {
			continue
		}
		pending = append(pending, admission{by: e.Author, p: p, id: id})
	}
	for changed := true; changed; {
		changed = false
		rest := pending[:0]
		for _, a := range pending {
			if !m.Has(a.by) {
				rest = append(rest, a)
				continue
			}
			if !m.Has(a.id) {
				m.Members[a.id] = &Member{ID: a.id, Name: a.p.Name, Addrs: a.p.Addrs, Relays: a.p.Relays, AddedBy: a.by}
				changed = true
			}
		}
		pending = rest
	}

	// 3. Profiles: a node's own latest node.profile wins. Entries are processed in HLC
	// order, so sort first.
	profiles := make([]*kb.Entry, 0)
	for _, e := range entries {
		if e.Kind == KindNodeProfile {
			profiles = append(profiles, e)
		}
	}
	sort.SliceStable(profiles, func(i, j int) bool { return profiles[i].HLC < profiles[j].HLC })
	for _, e := range profiles {
		mem, ok := m.Members[e.Author]
		if !ok {
			continue
		}
		var p ProfilePayload
		if json.Unmarshal(e.Payload, &p) != nil || p.NetworkID != networkID {
			continue
		}
		if p.Name != "" {
			mem.Name = p.Name
		}
		if len(p.Addrs) > 0 {
			mem.Addrs = p.Addrs
		}
		mem.Relays = p.Relays
		mem.OS, mem.Arch, mem.Version = p.OS, p.Arch, p.Version
		mem.Capabilities = p.Capabilities
	}
	return m
}

// LatestOwnProfile returns this node's most recent node.profile for the network, if any.
func LatestOwnProfile(entries []*kb.Entry, self identity.NodeID, networkID string) (*ProfilePayload, bool) {
	var latest *ProfilePayload
	var latestHLC uint64
	for _, e := range entries {
		if e.Kind != KindNodeProfile || e.Author != self || e.HLC < latestHLC {
			continue
		}
		var p ProfilePayload
		if json.Unmarshal(e.Payload, &p) != nil || p.NetworkID != networkID {
			continue
		}
		latest, latestHLC = &p, e.HLC
	}
	return latest, latest != nil
}
