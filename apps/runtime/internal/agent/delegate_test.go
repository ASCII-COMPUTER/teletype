package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

func result(evs []Event, callID string) *Event {
	for i := range evs {
		if evs[i].Kind == EventToolResult && evs[i].CallID == callID {
			return &evs[i]
		}
	}
	return nil
}

func isRelayedAsk(e Event) bool {
	return e.Kind == EventToolCall && e.Via != nil && e.Decision == policy.Ask
}

func TestDelegateTask(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{},
		toolCall("d1", "delegate", `{"to":"helper","task":"list the disks"}`), // parent
		toolCall("c1", "shell", `{"command":"echo disk-a"}`),                    // child
		text("You have disk-a."),                                                 // child's answer
		text("Helper says you have disk-a."),                                     // parent
	)
	putSpec(t, h, specialist.Spec{ID: "helper", Description: "Disks and storage."})

	s, _ := h.m.Create(ctx, CreateOptions{})
	if err := h.m.Send(ctx, s.ID, "what disks do I have?"); err != nil {
		t.Fatal(err)
	}
	// Delegating asks first (by default), like any tool that does something.
	waitPending(t, h.m, s.ID, "d1")
	first := h.p.lastRequest()
	if !strings.Contains(first.System, "- @helper: Disks and storage. (runs on test)") || !slices.Contains(defNames(first.Tools), "delegate") {
		t.Fatalf("the parent doesn't know about its team:\n%s\n%v", first.System, defNames(first.Tools))
	}
	h.m.Respond(s.ID, "d1", true, false)

	// The helper's shell call asks; the approval shows up in the parent and is answered there.
	evs := collect(t, h.m, s.ID, isRelayedAsk)
	ask := evs[len(evs)-1]
	if ask.Tool != "shell" || ask.Via.Specialist != "helper" || ask.Via.Node != "test" || !strings.HasSuffix(ask.CallID, "/c1") {
		t.Fatalf("relayed ask = %+v", ask)
	}
	waitStatus(t, h.m, s.ID, StatusWaiting)
	if err := h.m.Respond(s.ID, ask.CallID, true, false); err != nil {
		t.Fatal(err)
	}
	evs = collect(t, h.m, s.ID, isDone)
	if r := result(evs, "d1"); r == nil || r.IsError || r.Text != "You have disk-a." {
		t.Fatalf("delegate result = %+v", r)
	}
	var started, mirroredResult bool
	for _, e := range evs {
		started = started || (e.Kind == EventDelegation && e.Via.Session == ask.Via.Session && e.Text == "task")
		mirroredResult = mirroredResult || (e.Kind == EventToolResult && e.Via != nil && strings.Contains(e.Text, "disk-a"))
	}
	if !started || !mirroredResult {
		t.Fatalf("parent events = %v", kinds(evs))
	}

	// The child is an ordinary session that records who delegated it.
	child, err := h.m.Info(ask.Via.Session)
	if err != nil {
		t.Fatal(err)
	}
	if d := child.Delegation; d == nil || d.ParentSession != s.ID || d.Depth != 1 || child.Specialist != "helper" || !slices.Contains(d.Tools, "shell") {
		t.Fatalf("child = %+v (delegation %+v)", child, child.Delegation)
	}
	h.p.mu.Lock()
	childPrompt := h.p.requests[1].System
	h.p.mu.Unlock()
	if !strings.Contains(childPrompt, "delegated to you by the general agent") {
		t.Fatalf("child prompt:\n%s", childPrompt)
	}
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 10})
	var delegatedAudit bool
	for _, a := range audits {
		delegatedAudit = delegatedAudit || strings.Contains(string(a.Payload), `"delegated_by":"`+s.ID+`"`)
	}
	if !delegatedAudit {
		t.Fatal("the child's tool call wasn't audited with delegated_by")
	}
}

func TestDelegationRunsWithRequesterPermissions(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{Allow: []string{"delegate"}},
		toolCall("d1", "delegate", `{"to":"helper","tool":"shell","input":{"command":"echo hi"}}`),
		toolCall("d2", "delegate", `{"to":"helper","tool":"fs_write","input":{"path":"x.txt","content":"x"}}`),
		toolCall("d3", "delegate", `{"to":"helper","tool":"fs_list","input":{}}`),
		toolCall("d4", "delegate", `{"to":"helper","task":"x","tool":"fs_list"}`),
		text("ok"),
	)
	putSpec(t, h, specialist.Spec{ID: "ops", Tools: []string{"fs_*", "delegate"}, Policy: policy.Rules{Deny: []string{"fs_write"}}})
	putSpec(t, h, specialist.Spec{ID: "helper"}) // may use anything itself

	s, _ := h.m.Create(ctx, CreateOptions{Specialist: "ops"})
	h.m.Send(ctx, s.ID, "go")
	evs := collect(t, h.m, s.ID, isDone)
	// ops can't use shell, so neither can work it delegates.
	if r := result(evs, "d1"); r == nil || !r.IsError || !strings.Contains(r.Text, "unknown tool") {
		t.Fatalf("d1 = %+v", r)
	}
	// ops's policy denies fs_write, and that carries over.
	if r := result(evs, "d2"); r == nil || !r.IsError || !strings.Contains(r.Text, "denied") {
		t.Fatalf("d2 = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "x.txt")); err == nil {
		t.Fatal("a denied direct call wrote the file")
	}
	if r := result(evs, "d3"); r == nil || r.IsError {
		t.Fatalf("d3 = %+v", r)
	}
	if r := result(evs, "d4"); r == nil || !r.IsError || !strings.Contains(r.Text, "either") {
		t.Fatalf("d4 = %+v", r)
	}
}

func TestDelegateApprovedDirectCall(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{},
		toolCall("d1", "delegate", `{"to":"helper","tool":"fs_write","input":{"path":"x.txt","content":"hello"}}`),
		text("ok"),
	)
	putSpec(t, h, specialist.Spec{ID: "helper"})
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "go")
	waitPending(t, h.m, s.ID, "d1")
	// The user saw the exact call when approving the delegation, so it isn't asked twice.
	h.m.Respond(s.ID, "d1", true, false)
	evs := collect(t, h.m, s.ID, isDone)
	for _, e := range evs {
		if isRelayedAsk(e) {
			t.Fatalf("asked again: %+v", e)
		}
	}
	if r := result(evs, "d1"); r == nil || r.IsError {
		t.Fatalf("d1 = %+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(h.dir, "x.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("file = %q, %v", b, err)
	}
}

func TestDelegationLimitsAndCancel(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{},
		text("alone"),
		text("deep"),
		toolCall("d1", "delegate", `{"to":"helper","task":"run something"}`),
		toolCall("c1", "shell", `{"command":"echo hi"}`),
	)
	// With no specialists to delegate to, the tool isn't offered.
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "hi")
	collect(t, h.m, s.ID, isDone)
	if slices.Contains(defNames(h.p.lastRequest().Tools), "delegate") {
		t.Fatal("delegate offered with nobody to delegate to")
	}

	putSpec(t, h, specialist.Spec{ID: "helper"})
	putSpec(t, h, specialist.Spec{ID: "other"})
	if _, err := h.m.Create(ctx, CreateOptions{Delegation: &Delegation{ParentSession: "x", Depth: MaxDelegationDepth + 1}}); !errors.Is(err, ErrTooDeep) {
		t.Fatalf("too deep: %v", err)
	}
	// At the maximum depth, a session can't delegate further.
	deep, _ := h.m.Create(ctx, CreateOptions{Specialist: "helper", Delegation: &Delegation{ParentSession: "x", Depth: MaxDelegationDepth}})
	h.m.Send(ctx, deep.ID, "hi")
	collect(t, h.m, deep.ID, isDone)
	if slices.Contains(defNames(h.p.lastRequest().Tools), "delegate") {
		t.Fatal("delegate offered at the maximum depth")
	}

	// Cancelling the parent stops the delegated session.
	parent, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, parent.ID, "go")
	waitPending(t, h.m, parent.ID, "d1")
	h.m.Respond(parent.ID, "d1", true, false)
	evs := collect(t, h.m, parent.ID, isRelayedAsk)
	childID := evs[len(evs)-1].Via.Session
	h.m.Cancel(parent.ID)
	evs = collect(t, h.m, parent.ID, isDone)
	if r := result(evs, "d1"); r == nil || !r.IsError || !strings.Contains(r.Text, "cancelled") {
		t.Fatalf("d1 = %+v", r)
	}
	childEvs := collect(t, h.m, childID, isDone)
	if last := childEvs[len(childEvs)-1]; last.Kind != EventDone || last.Text != "cancelled" {
		t.Fatalf("child ended with %+v", last)
	}
	waitStatus(t, h.m, childID, StatusIdle)
	waitStatus(t, h.m, parent.ID, StatusIdle)
}
