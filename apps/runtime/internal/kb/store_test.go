package kb

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

func newNode(t *testing.T, seed byte) *Store {
	t.Helper()
	ident, err := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func appendN(t *testing.T, s *Store, n int) []*Entry {
	t.Helper()
	var out []*Entry
	for i := 0; i < n; i++ {
		e, err := s.Append(context.Background(), "note", []byte(`{"i":`+string(rune('0'+i%10))+`}`))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func TestAppendBuildsSignedChain(t *testing.T) {
	s := newNode(t, 1)
	entries := appendN(t, s, 5)
	for i, e := range entries {
		if e.Seq != uint64(i+1) {
			t.Fatalf("entry %d has seq %d", i, e.Seq)
		}
		if err := e.Verify(); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		if i > 0 {
			if e.Prev != entries[i-1].Hash() {
				t.Fatalf("entry %d prev does not chain", i)
			}
			if e.HLC <= entries[i-1].HLC {
				t.Fatalf("entry %d hlc did not increase", i)
			}
		}
	}
}

func TestTamperingIsDetected(t *testing.T) {
	s := newNode(t, 1)
	e := appendN(t, s, 1)[0]
	e.Payload = []byte(`{"evil":true}`)
	if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("Verify after tamper = %v, want ErrBadSignature", err)
	}
}

func TestSyncReplicatesAllLogs(t *testing.T) {
	ctx := context.Background()
	a, b, c := newNode(t, 1), newNode(t, 2), newNode(t, 3)
	appendN(t, a, 300) // more than one SyncBatch
	appendN(t, b, 3)

	// a <-> b exchange.
	if _, err := Sync(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(ctx, b, a); err != nil {
		t.Fatal(err)
	}
	// c only talks to b, but still learns a's log through it.
	res, err := Sync(ctx, c, b)
	if err != nil {
		t.Fatal(err)
	}
	if res.Ingested != 303 {
		t.Fatalf("c ingested %d entries, want 303", res.Ingested)
	}
	vv, _ := c.VersionVector(ctx)
	if vv[a.Self()] != 300 || vv[b.Self()] != 3 {
		t.Fatalf("c version vector = %v", vv)
	}
	// Re-sync is a no-op.
	res, err = Sync(ctx, c, b)
	if err != nil || res.Ingested != 0 {
		t.Fatalf("second sync ingested %d, err %v", res.Ingested, err)
	}
}

func TestIngestRejectsGapsAndForeignOwnLog(t *testing.T) {
	ctx := context.Background()
	a, b := newNode(t, 1), newNode(t, 2)
	entries := appendN(t, a, 3)
	if _, err := b.Ingest(ctx, entries[1]); !errors.Is(err, ErrGap) {
		t.Fatalf("out-of-order ingest = %v, want ErrGap", err)
	}
	if _, err := a.Ingest(ctx, entries[0]); !errors.Is(err, ErrOwnLog) {
		t.Fatalf("ingest own entry = %v, want ErrOwnLog", err)
	}
}

func TestIngestDetectsFork(t *testing.T) {
	ctx := context.Background()
	// Two stores sharing one key: what a cloned or stolen key looks like.
	a1, a2, b := newNode(t, 1), newNode(t, 1), newNode(t, 2)
	e1, _ := a1.Append(ctx, "note", []byte("one"))
	e2, _ := a2.Append(ctx, "note", []byte("two")) // same author, same seq, different content
	if _, err := b.Ingest(ctx, e1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Ingest(ctx, e2); !errors.Is(err, ErrFork) {
		t.Fatalf("conflicting ingest = %v, want ErrFork", err)
	}
	if added, err := b.Ingest(ctx, e1); err != nil || added {
		t.Fatalf("duplicate ingest: added=%v err=%v", added, err)
	}
}

func TestStorePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{9}, 32))
	path := filepath.Join(t.TempDir(), "kb.db")
	s, err := Open(path, ident)
	if err != nil {
		t.Fatal(err)
	}
	first := appendN(t, s, 2)
	s.Close()

	s, err = Open(path, ident)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e, err := s.Append(ctx, "note", nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.Seq != 3 || e.Prev != first[1].Hash() || e.HLC <= first[1].HLC {
		t.Fatalf("after reopen got seq=%d, chain ok=%v", e.Seq, e.Prev == first[1].Hash())
	}
	list, err := s.List(ctx, Filter{Kind: "note", Limit: 10})
	if err != nil || len(list) != 3 || list[0].Seq != 3 {
		t.Fatalf("List = %d entries (err %v), want newest first", len(list), err)
	}
}

func TestClockNeverGoesBackwards(t *testing.T) {
	now := time.UnixMilli(1_000_000)
	c := &Clock{now: func() time.Time { return now }}
	a := c.Now()
	now = now.Add(-time.Second) // wall clock jumps back
	b := c.Now()
	if b <= a {
		t.Fatalf("clock went backwards: %d then %d", a, b)
	}
	c.Observe(b + 1000)
	if d := c.Now(); d <= b+1000 {
		t.Fatalf("Observe not respected: %d", d)
	}
	c.Observe(physical(now.Add(time.Hour))) // absurd future timestamp is ignored
	if e := c.Now(); HLCTime(e).After(now.Add(time.Minute)) {
		t.Fatalf("clock dragged into the future: %v", HLCTime(e))
	}
}
