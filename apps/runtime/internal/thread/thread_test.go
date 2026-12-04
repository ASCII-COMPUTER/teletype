package thread

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

func TestSummarize(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"Deployed it. Two migrations ran.\n\nSummary: Deployed api v2.3 to staging.", "Deployed api v2.3 to staging."},
		{"Done.\n**Summary:** Fixed the flaky test.", "Fixed the flaky test."},
		{"TL;DR: nothing to do\nmore text", "nothing to do"},
		{"## Result\n\nThe **build** passed. Logs are below.", "Result"},
		{"```\ncode\n```", "code"},
		{"The `api` service is up! It took 3 tries.", "The api service is up!"},
		{"", ""},
		{strings.Repeat("a", 300), strings.Repeat("a", 159) + "…"},
	} {
		if got := Summarize(c.in); got != c.want {
			t.Errorf("Summarize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := SubjectFrom("  Check the card\nand report back"); got != "Check the card" {
		t.Errorf("SubjectFrom = %q", got)
	}
}

func testStore(t *testing.T, seed byte) *kb.Store {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	s, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestLoad(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 1)
	add := func(kind string, v any) {
		t.Helper()
		if _, err := Append(ctx, s, kind, v); err != nil {
			t.Fatal(err)
		}
	}
	// A message for a thread whose open hasn't arrived is kept for when it does; one for
	// a thread that never opens is dropped.
	add(KindMessage, Message{Thread: "b", Role: RoleUser, Body: "early"})
	add(KindOpen, Open{ID: "a", Subject: "first"})
	add(KindMessage, Message{Thread: "a", Role: RoleUser, Body: "hello"})
	add(KindAssign, Assign{Thread: "a", Session: "s1", By: "send"})
	add(KindOpen, Open{ID: "b", Subject: "second"})
	add(KindMessage, Message{Thread: "ghost", Role: RoleUser, Body: "lost"})

	all, err := Load(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != "b" || all[1].ID != "a" {
		t.Fatalf("threads = %+v", all)
	}
	b, a := all[0], all[1]
	if len(b.Messages) != 1 || b.Messages[0].Body != "early" {
		t.Fatalf("b = %+v", b)
	}
	if cur, ok := a.Current(); !ok || cur.Session != "s1" {
		t.Fatalf("a's session = %+v", cur)
	}
	if a.Unread() {
		t.Fatal("no reply yet, but unread")
	}

	// A reply is unread until read; done holds until something new arrives.
	add(KindMessage, Message{Thread: "a", Role: RoleAgent, Body: "hi", Summary: "hi", Outcome: OutcomeDone})
	a, _ = Get(ctx, s, "a")
	if !a.Unread() || a.Done() {
		t.Fatalf("after reply: unread %v done %v", a.Unread(), a.Done())
	}
	add(KindState, State{Thread: "a", ReadThrough: a.Updated(), DoneThrough: a.Updated()})
	a, _ = Get(ctx, s, "a")
	if a.Unread() || !a.Done() {
		t.Fatalf("after done: unread %v done %v", a.Unread(), a.Done())
	}
	add(KindMessage, Message{Thread: "a", Role: RoleUser, Body: "more"})
	a, _ = Get(ctx, s, "a")
	if a.Done() {
		t.Fatal("a new message didn't reopen it")
	}

	// The latest state wins, across nodes too.
	other := testStore(t, 2)
	es, _ := s.ListKinds(ctx, Kinds...)
	for _, e := range es {
		if _, err := other.Ingest(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Append(ctx, other, KindState, State{Thread: "a", Pinned: true}); err != nil {
		t.Fatal(err)
	}
	a, _ = Get(ctx, other, "a")
	if !a.State.Pinned || a.State.DoneThrough != 0 {
		t.Fatalf("state = %+v", a.State)
	}
	if !strings.Contains(Transcript(a), "--- An agent wrote:\nhi") {
		t.Fatalf("transcript = %s", Transcript(a))
	}
	if _, err := Get(ctx, s, "nope"); err == nil {
		t.Fatal("found a missing thread")
	}
}
