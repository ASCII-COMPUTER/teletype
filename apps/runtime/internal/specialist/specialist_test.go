package specialist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

func openKB(t *testing.T, seed byte) *kb.Store {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	s, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// replicate copies every entry of src into dst, as sync would.
func replicate(t *testing.T, src, dst *kb.Store) {
	t.Helper()
	ctx := context.Background()
	entries, err := src.EntriesAfter(ctx, src.Self(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, err := dst.Ingest(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLastWriterWinsAcrossNodes(t *testing.T) {
	ctx := context.Background()
	a, b := openKB(t, 1), openKB(t, 2)
	if _, err := Put(ctx, a, Spec{ID: "coding", Instructions: "v1"}); err != nil {
		t.Fatal(err)
	}
	replicate(t, a, b)
	// b edits after seeing a's version, so its HLC is later.
	if _, err := Put(ctx, b, Spec{ID: "coding", Instructions: "v2"}); err != nil {
		t.Fatal(err)
	}
	Put(ctx, b, Spec{ID: "netadmin"})
	replicate(t, b, a)

	for _, s := range []*kb.Store{a, b} {
		list, err := List(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 || list[0].ID != "coding" || list[0].Instructions != "v2" || list[0].Author != b.Self() {
			t.Fatalf("list = %+v", list)
		}
	}

	if err := Delete(ctx, a, "coding"); err != nil {
		t.Fatal(err)
	}
	replicate(t, a, b)
	if _, ok, _ := Get(ctx, b, "coding"); ok {
		t.Fatal("deleted specialist still listed")
	}
	if err := Delete(ctx, b, "coding"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	// Re-creating after a delete works.
	Put(ctx, b, Spec{ID: "coding", Instructions: "v3"})
	if d, ok, _ := Get(ctx, b, "coding"); !ok || d.Instructions != "v3" {
		t.Fatalf("recreated = %+v, %v", d, ok)
	}
}

func TestValidate(t *testing.T) {
	ok := []Spec{
		{ID: "coding"},
		{ID: "net-admin-2", Model: "ollama:qwen3", Tools: []string{"fs_*", "shell"}, Requires: []string{"docker", "os:linux"}},
	}
	for _, s := range ok {
		if err := s.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v", s, err)
		}
	}
	bad := []Spec{
		{ID: ""}, {ID: "Coding"}, {ID: "2fast"}, {ID: "has space"},
		{ID: "x", Model: "no-provider"},
		{ID: "x", Tools: []string{"fs.read"}},
		{ID: "x", Requires: []string{"Docker!"}},
	}
	for _, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("Validate(%+v) passed", s)
		}
	}
	if _, err := Put(context.Background(), openKB(t, 1), Spec{ID: "Bad"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Put(invalid) = %v", err)
	}
}

func TestParseMention(t *testing.T) {
	for in, want := range map[string][3]string{
		"@coding fix the build": {"coding", "fix the build", "y"},
		"  @net-admin\nrestart": {"net-admin", "restart", "y"},
		"@coding":               {"coding", "", "y"},
		"email @coding":         {"", "email @coding", ""},
		"@coding, hi":           {"", "@coding, hi", ""},
		"@Coding hi":            {"", "@Coding hi", ""},
	} {
		id, rest, ok := ParseMention(in)
		if id != want[0] || rest != want[1] || ok != (want[2] == "y") {
			t.Errorf("ParseMention(%q) = %q, %q, %v", in, id, rest, ok)
		}
	}
}

func TestRunsOn(t *testing.T) {
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	n := Node{ID: ident.ID(), Name: "Server", Capabilities: []string{"docker", "os:linux"}}
	cases := []struct {
		spec Spec
		ok   bool
	}{
		{Spec{}, true},
		{Spec{Requires: []string{"docker"}}, true},
		{Spec{Requires: []string{"docker", "kubectl"}}, false},
		{Spec{Node: "server"}, true},
		{Spec{Node: ident.ID().String()}, true},
		{Spec{Node: "laptop"}, false},
	}
	for _, c := range cases {
		if ok, why := c.spec.RunsOn(n); ok != c.ok {
			t.Errorf("RunsOn(%+v) = %v (%s)", c.spec, ok, why)
		}
	}
	caps := DetectCapabilities([]string{" GPU ", "docker", ""})
	if !slices.Contains(caps, "os:"+runtime.GOOS) || !slices.Contains(caps, "gpu") || !slices.IsSorted(caps) {
		t.Fatalf("caps = %v", caps)
	}
}

func TestMemories(t *testing.T) {
	ctx := context.Background()
	s := openKB(t, 1)
	add := func(spec, text string) {
		b, _ := json.Marshal(tools.MemoryPayload{Specialist: spec, Text: text})
		s.Append(ctx, tools.MemoryKind, b)
	}
	add("", "general one")
	add("coding", "coding one")
	add("coding", "coding two")
	mems, err := Memories(ctx, s, "coding", 10)
	if err != nil || len(mems) != 2 || mems[0].Text != "coding two" {
		t.Fatalf("memories = %+v, %v", mems, err)
	}
	if mems, _ := Memories(ctx, s, "coding", 1); len(mems) != 1 {
		t.Fatalf("limit ignored: %+v", mems)
	}
}
