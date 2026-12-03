package identity

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeIDRoundTrip(t *testing.T) {
	ident, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	s := ident.ID().String()
	if !strings.HasPrefix(s, Prefix) || s != strings.ToLower(s) {
		t.Fatalf("unexpected encoding %q", s)
	}
	got, err := ParseNodeID(s)
	if err != nil {
		t.Fatal(err)
	}
	if got != ident.ID() {
		t.Fatalf("round trip mismatch")
	}
}

func TestParseNodeIDRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "tt1", "xx1abc", "tt1!!!!", "tt1" + strings.Repeat("a", 10)} {
		if _, err := ParseNodeID(s); err == nil {
			t.Errorf("ParseNodeID(%q) succeeded, want error", s)
		}
	}
}

func TestSignVerify(t *testing.T) {
	ident, _ := FromSeed(bytes.Repeat([]byte{7}, 32))
	msg := []byte("hello")
	sig := ident.Sign(msg)
	if !Verify(ident.ID(), msg, sig) {
		t.Fatal("valid signature rejected")
	}
	if Verify(ident.ID(), []byte("hellp"), sig) {
		t.Fatal("signature accepted for different message")
	}
	other, _ := FromSeed(bytes.Repeat([]byte{8}, 32))
	if Verify(other.ID(), msg, sig) {
		t.Fatal("signature accepted for different key")
	}
}

// TestCrossLanguageVector pins the node ID encoding and relay connect signature. The
// relay's TypeScript tests (apps/relay/src/core.test.ts) assert the same values.
func TestCrossLanguageVector(t *testing.T) {
	ident, _ := FromSeed(bytes.Repeat([]byte{7}, 32))
	const wantID = "tt15jfgyy7ctrjavpxvkb5rglwf7gkuo5vox27hxescd3vgsfcg2iwa"
	if got := ident.ID().String(); got != wantID {
		t.Fatalf("node id = %s, want %s", got, wantID)
	}
	msg := "teletype-relay-v1\ntest-network-0001\n" + wantID + "\n1767225600"
	const wantSig = "atzIB_q3_pQ5M1fsug8hizelHXqtLSIHixi70K_LsCcmCLInaSfNmohGtCW8rNeiwpN0A9nUEkhDh-HaCjcKBA"
	if got := base64.RawURLEncoding.EncodeToString(ident.Sign([]byte(msg))); got != wantSig {
		t.Fatalf("signature = %s, want %s", got, wantSig)
	}
}

func TestLoadOrCreatePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.key")
	a, created, err := LoadOrCreate(path)
	if err != nil || !created {
		t.Fatalf("first LoadOrCreate: created=%v err=%v", created, err)
	}
	b, created, err := LoadOrCreate(path)
	if err != nil || created {
		t.Fatalf("second LoadOrCreate: created=%v err=%v", created, err)
	}
	if a.ID() != b.ID() {
		t.Fatal("identity changed across loads")
	}
	if err := a.Save(path); err == nil {
		t.Fatal("Save overwrote an existing key")
	}
}
