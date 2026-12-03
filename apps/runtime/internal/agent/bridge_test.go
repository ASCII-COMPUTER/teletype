package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

func bridgeNames(b Bridge) []string {
	var out []string
	for _, t := range b.Tools {
		out = append(out, t.Name)
	}
	return out
}

type callResult struct {
	out   string
	isErr bool
	err   error
}

// callAsync runs a bridged call in the background.
func callAsync(m *Manager, id, name, input string) <-chan callResult {
	ch := make(chan callResult, 1)
	go func() {
		out, isErr, err := m.CallBridged(context.Background(), id, name, json.RawMessage(input))
		ch <- callResult{out, isErr, err}
	}()
	return ch
}

func isAsk(e Event) bool { return e.Kind == EventToolCall && e.Decision == policy.Ask && e.Via == nil }

func TestBridgeClientSession(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{})
	putSpec(t, h, specialist.Spec{ID: "helper", Description: "Disks and storage."})
	h.kb.Append(ctx, "service.deployed", []byte(`{"service":"api","host":"server"}`))

	b, err := h.m.BridgeFor(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := bridgeNames(b); !slices.Equal(got, []string{"delegate", "kb_record", "kb_search", "memory_save"}) {
		t.Fatalf("bridge tools = %v", got)
	}
	if !strings.Contains(b.Instructions, "kb_search") || !strings.Contains(b.Instructions, "- @helper: Disks and storage. (runs on test)") {
		t.Fatalf("instructions:\n%s", b.Instructions)
	}

	in, err := h.m.OpenClient(ctx, "Claude Code", "")
	if err != nil {
		t.Fatal(err)
	}
	if in.Model != "mcp:claude-code" || in.Title != "MCP client: claude-code" || in.Status != StatusIdle {
		t.Fatalf("client session = %+v", in)
	}
	// It's driven by the client, not by messages; and nobody else can make one.
	if err := h.m.Send(ctx, in.ID, "hello"); !errors.Is(err, ErrClientSession) {
		t.Fatalf("Send = %v", err)
	}
	if _, err := h.m.Create(ctx, CreateOptions{Model: "mcp:x"}); err == nil {
		t.Fatal("created an mcp session without a client")
	}

	// Reads run straight away.
	out, isErr, err := h.m.CallBridged(ctx, in.ID, "kb_search", json.RawMessage(`{"query":"api"}`))
	if err != nil || isErr || !strings.Contains(out, `"host": "server"`) {
		t.Fatalf("kb_search = %q %v %v", out, isErr, err)
	}
	// Only bridged tools: the client has its own files and shell.
	if _, _, err := h.m.CallBridged(ctx, in.ID, "shell", json.RawMessage(`{"command":"id"}`)); !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("shell = %v", err)
	}

	// Writes ask, in TELETYPE, like any other session's.
	res := callAsync(h.m, in.ID, "kb_record", `{"kind":"service.deployed","data":{"service":"web","host":"vps"}}`)
	evs := collect(t, h.m, in.ID, isAsk)
	ask := evs[len(evs)-1]
	waitStatus(t, h.m, in.ID, StatusWaiting)
	if err := h.m.Respond(in.ID, ask.CallID, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-res
	if r.err != nil || r.isErr {
		t.Fatalf("kb_record = %+v", r)
	}
	waitStatus(t, h.m, in.ID, StatusIdle)
	entries, _ := h.kb.List(ctx, kb.Filter{Kind: "service.deployed", Text: "vps", Limit: 10})
	if len(entries) != 1 {
		t.Fatalf("recorded %d entries", len(entries))
	}
	// Audited with the client's name.
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 10})
	if len(audits) == 0 || !strings.Contains(string(audits[0].Payload), `"client":"claude-code"`) {
		t.Fatalf("audit = %v", audits)
	}

	// Denied calls come back as failures, not protocol errors.
	res = callAsync(h.m, in.ID, "kb_record", `{"kind":"note","data":{"x":1}}`)
	evs = collect(t, h.m, in.ID, func(e Event) bool { return isAsk(e) && e.CallID != ask.CallID })
	h.m.Respond(in.ID, evs[len(evs)-1].CallID, false, false)
	if r := <-res; r.err != nil || !r.isErr || !strings.Contains(r.out, "denied") {
		t.Fatalf("denied kb_record = %+v", r)
	}

	// Cancel stops a call waiting for approval.
	res = callAsync(h.m, in.ID, "memory_save", `{"text":"x"}`)
	if r := <-res; r.isErr {
		t.Fatalf("memory_save (auto-allowed) = %+v", r)
	}
	res = callAsync(h.m, in.ID, "kb_record", `{"kind":"note","data":{"y":2}}`)
	waitStatus(t, h.m, in.ID, StatusWaiting)
	h.m.Cancel(in.ID)
	if r := <-res; !r.isErr || !strings.Contains(r.out, "cancelled") {
		t.Fatalf("cancelled kb_record = %+v", r)
	}
	waitStatus(t, h.m, in.ID, StatusIdle)
}

func TestBridgePolicyAndSpecialists(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{Deny: []string{"kb_record"}})
	putSpec(t, h, specialist.Spec{ID: "librarian", Instructions: "Keep the catalogue tidy.", Tools: []string{"kb_search"}})
	putSpec(t, h, specialist.Spec{ID: "gpu", Requires: []string{"nvidia-smi"}})

	b, err := h.m.BridgeFor(ctx, "librarian")
	if err != nil {
		t.Fatal(err)
	}
	// The specialist's tools narrow the bridge; memory is always its own.
	if got := bridgeNames(b); !slices.Equal(got, []string{"kb_search", "memory_save"}) {
		t.Fatalf("librarian's bridge = %v", got)
	}
	if !strings.Contains(b.Instructions, "(@librarian)") || !strings.Contains(b.Instructions, "Keep the catalogue tidy.") {
		t.Fatalf("instructions:\n%s", b.Instructions)
	}
	var pe *PlacementError
	if _, err := h.m.BridgeFor(ctx, "gpu"); !errors.As(err, &pe) {
		t.Fatalf("placement = %v", err)
	}

	in, err := h.m.OpenClient(ctx, "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	// The node's policy applies.
	out, isErr, err := h.m.CallBridged(ctx, in.ID, "kb_record", json.RawMessage(`{"kind":"note","data":{"x":1}}`))
	if err != nil || !isErr || !strings.Contains(out, "denied") {
		t.Fatalf("denied by policy = %q %v %v", out, isErr, err)
	}

	// Memory saved by a specialist's client is that specialist's.
	lib, _ := h.m.OpenClient(ctx, "codex", "librarian")
	if lib.Specialist != "librarian" || lib.Title != "MCP client: codex as @librarian" {
		t.Fatalf("specialist client session = %+v", lib)
	}
	if _, isErr, err := h.m.CallBridged(ctx, lib.ID, "memory_save", json.RawMessage(`{"text":"The catalogue lives in /srv/cat."}`)); err != nil || isErr {
		t.Fatal("memory_save failed", err)
	}
	mems, _ := h.m.Memories(ctx, "librarian", 10)
	if len(mems) != 1 || mems[0].Text != "The catalogue lives in /srv/cat." {
		t.Fatalf("memories = %+v", mems)
	}
}

func TestBridgeDelegation(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{Allow: []string{tools.DelegateName}})
	putSpec(t, h, specialist.Spec{ID: "helper", Description: "Disks and storage."})
	in, _ := h.m.OpenClient(ctx, "claude-code", "")

	// A direct call as @helper: delegation is allowed here, and the read runs.
	out, isErr, err := h.m.CallBridged(ctx, in.ID, "delegate", json.RawMessage(`{"to":"helper","tool":"kb_search","input":{"query":"disks"}}`))
	if err != nil || isErr {
		t.Fatalf("delegate = %q %v %v", out, isErr, err)
	}
	_, evs, _ := h.m.Get(ctx, in.ID)
	var childID string
	for _, e := range evs {
		if e.Kind == EventDelegation && e.Via != nil && e.Via.Specialist == "helper" {
			childID = e.Via.Session
		}
	}
	if childID == "" {
		t.Fatalf("events = %v", kinds(evs))
	}
	child, _ := h.m.Info(childID)
	if child.Delegation == nil || child.Delegation.ParentSession != in.ID {
		t.Fatalf("child = %+v", child)
	}
}
