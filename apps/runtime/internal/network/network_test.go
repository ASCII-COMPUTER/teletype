package network

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

func newStore(t *testing.T, seed byte) *kb.Store {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	s, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func admit(t *testing.T, by *kb.Store, networkID string, node identity.NodeID, name string) {
	t.Helper()
	p, _ := json.Marshal(MemberAddedPayload{NetworkID: networkID, Node: node.String(), Name: name})
	if _, err := by.Append(context.Background(), KindMemberAdded, p); err != nil {
		t.Fatal(err)
	}
}

func syncAll(t *testing.T, stores ...*kb.Store) {
	t.Helper()
	for _, a := range stores {
		for _, b := range stores {
			if a != b {
				if _, err := kb.Sync(context.Background(), a, b); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestMembershipChain(t *testing.T) {
	ctx := context.Background()
	a, b, c, outsider := newStore(t, 1), newStore(t, 2), newStore(t, 3), newStore(t, 4)
	id, err := Found(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	admit(t, a, id, b.Self(), "b")               // founder admits b
	admit(t, b, id, c.Self(), "c")               // b admits c
	admit(t, outsider, id, outsider.Self(), "x") // non-member admits itself: ignored
	syncAll(t, a, b, c, outsider)

	m, err := Load(ctx, c, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.Founder != a.Self() {
		t.Fatalf("founder = %s", m.Founder.Short())
	}
	for _, s := range []*kb.Store{a, b, c} {
		if !m.Has(s.Self()) {
			t.Errorf("%s missing from membership", s.Self().Short())
		}
	}
	if m.Has(outsider.Self()) {
		t.Error("outsider admitted itself")
	}
	if m.Members[c.Self()].AddedBy != b.Self() {
		t.Error("c should be added by b")
	}
}

func TestForgedFoundingIgnored(t *testing.T) {
	ctx := context.Background()
	a, mallory := newStore(t, 1), newStore(t, 9)
	id, _ := Found(ctx, a)
	// Mallory claims to have founded the same network ID with some nonce.
	p, _ := json.Marshal(CreatedPayload{NetworkID: id, Nonce: "00"})
	mallory.Append(ctx, KindCreated, p)
	syncAll(t, a, mallory)

	m, _ := Load(ctx, mallory, id)
	if m.Founder != a.Self() || m.Has(mallory.Self()) {
		t.Fatalf("forged founding accepted: founder=%s", m.Founder.Short())
	}
}

func TestProfilesOnlyFromSelf(t *testing.T) {
	ctx := context.Background()
	a, b := newStore(t, 1), newStore(t, 2)
	id, _ := Found(ctx, a)
	admit(t, a, id, b.Self(), "b-initial")
	pb, _ := json.Marshal(ProfilePayload{NetworkID: id, Name: "laptop", Addrs: []string{"10.0.0.2:7341"}})
	b.Append(ctx, KindNodeProfile, pb)
	pa, _ := json.Marshal(ProfilePayload{NetworkID: id, Name: "hijacked"})
	// A profile written by a about b would be authored by a, so it describes a only.
	a.Append(ctx, KindNodeProfile, pa)
	syncAll(t, a, b)

	m, _ := Load(ctx, a, id)
	if got := m.Members[b.Self()]; got.Name != "laptop" || len(got.Addrs) != 1 {
		t.Fatalf("b profile = %+v", got)
	}
	if m.Members[a.Self()].Name != "hijacked" {
		t.Fatal("a's own profile not applied")
	}
}

func TestInviteRoundTripAndRedeem(t *testing.T) {
	reg := NewInvites()
	secret, exp, err := reg.New(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	inviter, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	code, err := EncodeInvite(&teletypev1.Invite{
		NetworkId: "abcdef0123456789", Inviter: inviter.ID().String(),
		Addrs: []string{"192.168.1.5:7341"}, Secret: secret, ExpiresUnix: exp.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pasted with a line break in the middle.
	inv, id, err := DecodeInvite(code[:20]+"\n  "+code[20:], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if id != inviter.ID() || !bytes.Equal(inv.GetSecret(), secret) {
		t.Fatal("invite round trip mismatch")
	}
	if _, _, err := DecodeInvite(code, exp.Add(time.Second)); !errors.Is(err, ErrInviteExpired) {
		t.Fatalf("expired invite: %v", err)
	}
	if _, _, err := DecodeInvite("tt-invite-!!!", time.Now()); !errors.Is(err, ErrBadInvite) {
		t.Fatalf("garbage invite: %v", err)
	}

	if !reg.Redeem(secret, time.Now()) {
		t.Fatal("valid secret rejected")
	}
	if reg.Redeem(secret, time.Now()) {
		t.Fatal("secret redeemed twice")
	}
	s2, _, _ := reg.New(time.Minute)
	if reg.Redeem(s2, time.Now().Add(2*time.Minute)) {
		t.Fatal("expired secret accepted")
	}
}
