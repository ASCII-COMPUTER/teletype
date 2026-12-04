package cloud

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// The fixture apps/cloud's tests verify too, so both sides agree on what a network's
// entries prove. Regenerate with UPDATE_FIXTURES=1 go test ./internal/cloud/.
var fixturePath = filepath.Join("..", "..", "..", "cloud", "testdata", "membership.json")

type fixture struct {
	NetworkID string  `json:"networkId"`
	Entries   []Entry `json:"entries"`
	Expect    struct {
		Founder  string   `json:"founder"`
		Members  []string `json:"members"`
		Surfaces []string `json:"surfaces"`
		Invalid  []int    `json:"invalid"`
	} `json:"expect"`
}

func ident(t *testing.T, seed byte) *identity.Identity {
	t.Helper()
	id, err := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// logs builds signed, hash-chained entries with fixed clocks.
type logs struct {
	t     *testing.T
	heads map[identity.NodeID]*kb.Entry
	hlc   uint64
	out   []*kb.Entry
}

func (l *logs) add(by *identity.Identity, kind string, payload any) *kb.Entry {
	b, err := json.Marshal(payload)
	if err != nil {
		l.t.Fatal(err)
	}
	l.hlc += 1 << 16
	e := &kb.Entry{Author: by.ID(), Seq: 1, HLC: 1_800_000_000_000<<16 + l.hlc, Kind: kind, Payload: b}
	if prev := l.heads[by.ID()]; prev != nil {
		e.Seq, e.Prev = prev.Seq+1, prev.Hash()
	}
	e.Signature = by.Sign(e.SignedBytes())
	l.heads[by.ID()] = e
	l.out = append(l.out, e)
	return e
}

func buildFixture(t *testing.T) fixture {
	a, b, c := ident(t, 1), ident(t, 2), ident(t, 3)
	outsider, outsider2, y := ident(t, 7), ident(t, 8), ident(t, 12)
	s, tt, u := ident(t, 9), ident(t, 10), ident(t, 11)
	surfaceID := func(i *identity.Identity) string { id := i.ID(); return hex.EncodeToString(id[:]) }

	nonce := bytes.Repeat([]byte{0x11}, 16)
	netID := network.DeriveID(a.ID(), nonce)
	l := &logs{t: t, heads: map[identity.NodeID]*kb.Entry{}}
	l.add(a, network.KindCreated, network.CreatedPayload{NetworkID: netID, Nonce: hex.EncodeToString(nonce)})
	l.add(a, network.KindMemberAdded, network.MemberAddedPayload{NetworkID: netID, Node: b.ID().String(), Name: "server", Addrs: []string{"10.0.0.2:7341"}})
	l.add(b, network.KindMemberAdded, network.MemberAddedPayload{NetworkID: netID, Node: c.ID().String(), Name: "laptop"})
	l.add(a, surface.KindPaired, surface.PairedPayload{Surface: surfaceID(s), Name: "Pixel 9", Platform: "android"})
	l.add(a, surface.KindPaired, surface.PairedPayload{Surface: surfaceID(tt), Name: "Old phone", Platform: "ios"})
	l.add(c, surface.KindRevoked, surface.RevokedPayload{Surface: surfaceID(tt)})
	// Ignored: an outsider admitting someone and pairing a device.
	l.add(outsider, network.KindMemberAdded, network.MemberAddedPayload{NetworkID: netID, Node: outsider2.ID().String()})
	l.add(outsider, surface.KindPaired, surface.PairedPayload{Surface: surfaceID(u)})
	// Rejected: a forged admission (its signature doesn't match).
	forged := l.add(a, network.KindMemberAdded, network.MemberAddedPayload{NetworkID: netID, Node: y.ID().String()})
	forged.Signature = slices.Clone(forged.Signature)
	forged.Signature[0] ^= 0xff
	// Ignored: another network a founded, and b claiming to have founded this one.
	l.add(a, network.KindCreated, network.CreatedPayload{NetworkID: network.DeriveID(a.ID(), bytes.Repeat([]byte{0x22}, 16)), Nonce: hex.EncodeToString(bytes.Repeat([]byte{0x22}, 16))})
	l.add(b, network.KindCreated, network.CreatedPayload{NetworkID: netID, Nonce: hex.EncodeToString(nonce)})

	f := fixture{NetworkID: netID}
	for _, e := range l.out {
		f.Entries = append(f.Entries, EncodeEntry(e))
	}
	f.Expect.Founder = a.ID().String()
	f.Expect.Members = []string{a.ID().String(), b.ID().String(), c.ID().String()}
	slices.Sort(f.Expect.Members)
	f.Expect.Surfaces = []string{surfaceID(s)}
	f.Expect.Invalid = []int{8}
	return f
}

func TestFixture(t *testing.T) {
	f := buildFixture(t)
	want, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("UPDATE_FIXTURES") != "" {
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fixturePath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("%v (run with UPDATE_FIXTURES=1 to create it)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
		t.Fatalf("%s is out of date; regenerate with UPDATE_FIXTURES=1", fixturePath)
	}

	// What the node itself concludes from these entries.
	var valid []*kb.Entry
	var invalid []int
	for i, w := range f.Entries {
		e, err := DecodeEntry(w)
		if err != nil {
			t.Fatal(err)
		}
		if e.Verify() != nil {
			invalid = append(invalid, i)
			continue
		}
		valid = append(valid, e)
	}
	if !slices.Equal(invalid, f.Expect.Invalid) {
		t.Errorf("invalid = %v, want %v", invalid, f.Expect.Invalid)
	}
	m := network.Derive(valid, f.NetworkID)
	if m.Founder.String() != f.Expect.Founder {
		t.Errorf("founder = %s", m.Founder)
	}
	var members []string
	for id := range m.Members {
		members = append(members, id.String())
	}
	slices.Sort(members)
	if !slices.Equal(members, f.Expect.Members) {
		t.Errorf("members = %v, want %v", members, f.Expect.Members)
	}
	paired, revoked := map[string]bool{}, map[string]bool{}
	for _, e := range valid {
		if !m.Has(e.Author) {
			continue
		}
		switch e.Kind {
		case surface.KindPaired:
			var p surface.PairedPayload
			json.Unmarshal(e.Payload, &p)
			paired[p.Surface] = true
		case surface.KindRevoked:
			var p surface.RevokedPayload
			json.Unmarshal(e.Payload, &p)
			revoked[p.Surface] = true
		}
	}
	var surfaces []string
	for s := range paired {
		if !revoked[s] {
			surfaces = append(surfaces, s)
		}
	}
	if !slices.Equal(surfaces, f.Expect.Surfaces) {
		t.Errorf("surfaces = %v, want %v", surfaces, f.Expect.Surfaces)
	}
}

func TestEntryRoundTrip(t *testing.T) {
	f := buildFixture(t)
	for _, w := range f.Entries {
		e, err := DecodeEntry(w)
		if err != nil {
			t.Fatal(err)
		}
		if EncodeEntry(e) != w {
			t.Fatalf("round trip changed %+v", w)
		}
	}
	for _, bad := range []Entry{
		{Author: "nope", HLC: "1"},
		{Author: f.Entries[0].Author, HLC: "x"},
		{Author: f.Entries[0].Author, HLC: "1", Prev: "zz"},
		{Author: f.Entries[0].Author, HLC: "1", Payload: "%%%"},
	} {
		if _, err := DecodeEntry(bad); err == nil {
			t.Errorf("DecodeEntry(%+v) succeeded", bad)
		}
	}
}
