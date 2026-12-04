package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// script is a fake provider that replays canned responses and records requests.
type script struct {
	mu        sync.Mutex
	responses []*llm.Response
	requests  []llm.Request
	block     chan struct{} // if set, Stream waits on it (or ctx) first
}

func (s *script) Name() string { return "fake" }

func (s *script) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	if len(s.responses) == 0 {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "(no more script)"}}}, Stop: llm.StopEndTurn}, nil
	}
	res := s.responses[0]
	s.responses = s.responses[1:]
	if onEvent != nil {
		onEvent(llm.Event{Kind: llm.EventText, Text: res.Message.Text()})
	}
	return res, nil
}

func (s *script) lastRequest() llm.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[len(s.requests)-1]
}

func text(t string) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: t}}}, Stop: llm.StopEndTurn, Model: "fake-1"}
}

func toolCall(id, name, input string) *llm.Response {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockText, Text: "Let me check."},
			{Type: llm.BlockToolUse, ID: id, Name: name, Input: json.RawMessage(input)},
		}},
		Stop:  llm.StopToolUse,
		Usage: llm.Usage{InputTokens: 10, OutputTokens: 5},
	}
}

type testNode struct {
	m      *Manager
	p      *script
	kb     *kb.Store
	store  *Store
	dir    string
	dbPath string
	tweak  func(*Config)
}

func newHarness(t *testing.T, rules policy.Rules, responses ...*llm.Response) *testNode {
	t.Helper()
	return newHarnessCfg(t, rules, nil, responses...)
}

// newHarnessCfg is newHarness with a hook to adjust the manager config.
func newHarnessCfg(t *testing.T, rules policy.Rules, tweak func(*Config), responses ...*llm.Response) *testNode {
	t.Helper()
	dir := t.TempDir()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	kbs, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kbs.Close() })
	h := &testNode{p: &script{responses: responses}, kb: kbs, dir: dir, dbPath: filepath.Join(dir, "agent.db"), tweak: tweak}
	h.open(t, rules)
	return h
}

func (h *testNode) open(t *testing.T, rules policy.Rules) {
	t.Helper()
	store, err := OpenStore(h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	reg := llm.NewRegistry()
	reg.Add(h.p)
	cfg := Config{Store: store, KB: h.kb, Providers: reg, DefaultModel: "fake:model", WorkDir: h.dir, Policy: rules, NodeName: "test"}
	cfg.Self = specialist.Node{ID: h.kb.Self(), Name: "test", Capabilities: []string{"os:linux", "docker"}}
	// Distillation would take responses from the script; tests that want it turn it on.
	cfg.DisableAutoRunbooks = true
	if h.tweak != nil {
		h.tweak(&cfg)
	}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.m, h.store = m, store
	t.Cleanup(func() { m.Close(); store.Close() })
}

// collect watches a session and returns stored events until one matches stop.
func collect(t *testing.T, m *Manager, id string, stop func(Event) bool) []Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, ch, err := m.Watch(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []Event
	for u := range ch {
		if u.Event == nil || u.Event.Seq == 0 {
			continue
		}
		out = append(out, *u.Event)
		if stop(*u.Event) {
			return out
		}
	}
	t.Fatalf("watch ended before the expected event; got %v", kinds(out))
	return nil
}

func kinds(evs []Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, string(e.Kind))
	}
	return out
}

func isDone(e Event) bool { return e.Kind == EventDone || e.Kind == EventError }

func waitStatus(t *testing.T, m *Manager, id string, want Status) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		in, _, err := m.Get(context.Background(), id)
		if err == nil && in.Status == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session never became %s", want)
}

// waitPending waits until callID is waiting for approval.
func waitPending(t *testing.T, m *Manager, id, callID string) {
	t.Helper()
	s, err := m.load(id)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		_, ok := s.pending[callID]
		s.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never waited for approval", callID)
}

func TestTurnWithReadOnlyTool(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{}, toolCall("c1", "fs_list", `{}`), text("Your directory has notes.txt."))
	os.WriteFile(filepath.Join(h.dir, "notes.txt"), []byte("hi"), 0o644)

	s, err := h.m.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Send(ctx, s.ID, "What's in my directory?"); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, h.m, s.ID, isDone)
	want := []string{"user", "assistant", "tool_call", "tool_result", "assistant", "done"}
	if strings.Join(kinds(evs), ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", kinds(evs), want)
	}
	if evs[2].Decision != policy.Allow || !strings.Contains(evs[3].Text, "notes.txt") {
		t.Fatalf("tool call/result = %+v / %+v", evs[2], evs[3])
	}
	if evs[5].Usage == nil || evs[5].Usage.InputTokens != 10 {
		t.Fatalf("usage not accumulated: %+v", evs[5].Usage)
	}
	waitStatus(t, h.m, s.ID, StatusIdle)

	// The second model call saw the tool result; the system prompt and tools were sent.
	req := h.p.lastRequest()
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser || last.Blocks[0].Type != llm.BlockToolResult || last.Blocks[0].ToolUseID != "c1" {
		t.Fatalf("tool result not passed back: %+v", last)
	}
	if !strings.Contains(req.System, "TELETYPE") || len(req.Tools) == 0 {
		t.Fatal("request missing system prompt or tools")
	}

	// The session got a title, and the tool call was audited in the knowledge base.
	in, _, _ := h.m.Get(ctx, s.ID)
	if in.Title != "What's in my directory?" || in.Status != StatusIdle {
		t.Fatalf("session = %+v", in)
	}
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 10})
	if len(audits) != 1 || !strings.Contains(string(audits[0].Payload), `"fs_list"`) {
		t.Fatalf("audit entries = %d", len(audits))
	}
}

func TestApprovals(t *testing.T) {
	ctx := context.Background()
	asked := make(chan Event, 10)
	h := newHarnessCfg(t, policy.Rules{}, func(c *Config) {
		c.OnAsk = func(in Info, ev Event) {
			if in.ID == "" {
				t.Error("OnAsk without the session")
			}
			asked <- ev
		}
	},
		toolCall("c1", "fs_write", `{"path":"a.txt","content":"one"}`),
		toolCall("c2", "fs_write", `{"path":"b.txt","content":"two"}`),
		toolCall("c3", "fs_write", `{"path":"c.txt","content":"three"}`),
		toolCall("c4", "fs_write", `{"path":"d.txt","content":"four"}`),
		text("done"),
	)
	s, _ := h.m.Create(ctx, CreateOptions{})
	if err := h.m.Send(ctx, s.ID, "write files"); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Send(ctx, s.ID, "again"); err != ErrBusy {
		t.Fatalf("second Send during a turn = %v, want ErrBusy", err)
	}

	// c1: approved once.
	waitPending(t, h.m, s.ID, "c1")
	if err := h.m.Respond(s.ID, "nope", true, false); err != ErrNoApproval {
		t.Fatalf("Respond(unknown) = %v", err)
	}
	if err := h.m.Respond(s.ID, "c1", true, false); err != nil {
		t.Fatal(err)
	}
	// c2: denied.
	waitPending(t, h.m, s.ID, "c2")
	if err := h.m.Respond(s.ID, "c2", false, false); err != nil {
		t.Fatal(err)
	}
	// c3: approved for the rest of the session, so c4 runs without asking.
	waitPending(t, h.m, s.ID, "c3")
	if err := h.m.Respond(s.ID, "c3", true, true); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, h.m, s.ID, isDone)

	for name, want := range map[string]bool{"a.txt": true, "b.txt": false, "c.txt": true, "d.txt": true} {
		_, err := os.Stat(filepath.Join(h.dir, name))
		if (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", name, err == nil, want)
		}
	}
	var asks, approvals int
	for _, e := range evs {
		if e.Kind == EventToolCall && e.Decision == policy.Ask {
			asks++
		}
		if e.Kind == EventApproval {
			approvals++
		}
	}
	if asks != 3 || approvals != 3 {
		t.Fatalf("asks=%d approvals=%d, want 3 and 3 (c4 was pre-approved)", asks, approvals)
	}
	// OnAsk heard each call that waited, and only those.
	var calls []string
	for range 3 {
		select {
		case ev := <-asked:
			calls = append(calls, ev.CallID)
		case <-time.After(5 * time.Second):
			t.Fatalf("OnAsk calls = %v", calls)
		}
	}
	slices.Sort(calls)
	if strings.Join(calls, ",") != "c1,c2,c3" || len(asked) != 0 {
		t.Fatalf("OnAsk calls = %v (+%d)", calls, len(asked))
	}
}

func TestPolicyRules(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{Allow: []string{"fs_*"}, Deny: []string{"shell"}},
		toolCall("c1", "fs_write", `{"path":"a.txt","content":"one"}`),
		toolCall("c2", "shell", `{"command":"echo hi"}`),
		text("ok"),
	)
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "go")
	evs := collect(t, h.m, s.ID, isDone)
	var results []Event
	for _, e := range evs {
		if e.Kind == EventToolResult {
			results = append(results, e)
		}
	}
	if len(results) != 2 || results[0].IsError || !results[1].IsError {
		t.Fatalf("results = %+v", results)
	}
}

func TestInvalidInputAndTruncatedCallsDontRun(t *testing.T) {
	ctx := context.Background()
	truncated := toolCall("c2", "fs_write", `{"path":"t.txt","content":"partial`)
	truncated.Stop = llm.StopMaxTokens
	h := newHarness(t, policy.Rules{Allow: []string{"*"}},
		toolCall("c1", "fs_write", `{"path":"x.txt"}`), // missing content
		truncated,
		text("ok"),
	)
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "go")
	collect(t, h.m, s.ID, isDone)
	for _, name := range []string{"x.txt", "t.txt"} {
		if _, err := os.Stat(filepath.Join(h.dir, name)); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	// Both calls were answered with errors so the conversation stays valid.
	req := h.p.lastRequest()
	var errs int
	for _, m := range req.Messages {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolResult && b.IsError {
				errs++
			}
		}
	}
	if errs != 2 {
		t.Fatalf("error results = %d, want 2", errs)
	}
}

func TestCancelWhileWaitingThenContinue(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{}, toolCall("c1", "shell", `{"command":"echo hi"}`), text("fine"))
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "run something")
	waitPending(t, h.m, s.ID, "c1")
	if err := h.m.Cancel(s.ID); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, h.m, s.ID, isDone)
	if last := evs[len(evs)-1]; last.Kind != EventDone || last.Text != "cancelled" {
		t.Fatalf("last event = %+v", last)
	}
	waitStatus(t, h.m, s.ID, StatusIdle)

	if err := h.m.Send(ctx, s.ID, "never mind"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, s.ID, StatusIdle)
	// Every tool_use in the transcript has a result.
	assertWellFormed(t, h.p.lastRequest().Messages)
}

func TestRestartMarksInterruptedAndRecovers(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{}, toolCall("c1", "shell", `{"command":"echo hi"}`), text("ok"))
	s, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, s.ID, "run something")
	waitPending(t, h.m, s.ID, "c1")

	// Simulate a crash: the store still says "waiting" when the node comes back.
	h.m.Close()
	h.store.setStatus(ctx, s.ID, StatusWaiting)
	h.store.Close()
	h.open(t, policy.Rules{})

	in, evs, err := h.m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if in.Status != StatusIdle || evs[len(evs)-1].Kind != EventError {
		t.Fatalf("after restart: status %s, last event %+v", in.Status, evs[len(evs)-1])
	}
	if err := h.m.Send(ctx, s.ID, "continue"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, s.ID, StatusIdle)
	assertWellFormed(t, h.p.lastRequest().Messages)
}

func TestWatchStreamsDeltasAndStatus(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, policy.Rules{}, text("hello there"))
	h.p.block = make(chan struct{})
	s, _ := h.m.Create(ctx, CreateOptions{})
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, ch, err := h.m.Watch(wctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.m.Send(ctx, s.ID, "hi")
	close(h.p.block)
	var sawDelta, sawRunning, sawIdle bool
	for u := range ch {
		if u.Info != nil {
			sawRunning = sawRunning || u.Info.Status == StatusRunning
			sawIdle = sawIdle || (sawRunning && u.Info.Status == StatusIdle)
		}
		if u.Event != nil && u.Event.Kind == EventTextDelta && u.Event.Seq == 0 {
			sawDelta = true
		}
		if sawDelta && sawIdle {
			return
		}
	}
	t.Fatalf("delta=%v running=%v idle=%v", sawDelta, sawRunning, sawIdle)
}

func TestUnknownModelRejected(t *testing.T) {
	h := newHarness(t, policy.Rules{})
	if _, err := h.m.Create(context.Background(), CreateOptions{Model: "nope:model"}); err == nil {
		t.Fatal("created a session with an unknown provider")
	}
}

// assertWellFormed checks every tool_use is answered by a tool_result in the next
// message.
func assertWellFormed(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		uses := m.ToolUses()
		if len(uses) == 0 {
			continue
		}
		if i+1 >= len(msgs) {
			t.Fatalf("message %d: tool_use without a following message", i)
		}
		answered := map[string]bool{}
		for _, b := range msgs[i+1].Blocks {
			if b.Type == llm.BlockToolResult {
				answered[b.ToolUseID] = true
			}
		}
		for _, u := range uses {
			if !answered[u.ID] {
				t.Fatalf("message %d: tool_use %s has no result", i, u.ID)
			}
		}
	}
}

func TestRemotePolicyAndOrigin(t *testing.T) {
	ctx := context.Background()
	h := newHarnessCfg(t, policy.Rules{Allow: []string{"shell"}}, func(c *Config) {
		c.RemotePolicy = policy.Rules{Deny: []string{"shell"}}
	},
		toolCall("c1", "shell", `{"command":"echo local"}`), text("ok"),
		toolCall("c2", "shell", `{"command":"echo remote"}`), text("ok"),
	)
	local, _ := h.m.Create(ctx, CreateOptions{})
	h.m.Send(ctx, local.ID, "go")
	evs := collect(t, h.m, local.ID, isDone)
	for _, e := range evs {
		if e.Kind == EventToolCall && e.Decision != policy.Allow {
			t.Fatalf("local session's call: %+v", e)
		}
	}

	remote, err := h.m.Create(ctx, CreateOptions{Origin: "node-b"})
	if err != nil {
		t.Fatal(err)
	}
	h.m.Send(ctx, remote.ID, "go")
	evs = collect(t, h.m, remote.ID, isDone)
	var denied bool
	for _, e := range evs {
		if e.Kind == EventToolCall {
			denied = e.Decision == policy.Deny
		}
	}
	if !denied {
		t.Fatalf("remote_policy didn't apply: %v", kinds(evs))
	}

	// Sessions are listed by origin, and the audit names who asked.
	all, _ := h.m.List(ctx, 10)
	fromB, _ := h.m.ListFrom(ctx, "node-b", 10)
	if len(all) != 2 || len(fromB) != 1 || fromB[0].ID != remote.ID || fromB[0].Origin != "node-b" {
		t.Fatalf("all = %d, from node-b = %+v", len(all), fromB)
	}
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 10})
	var byB int
	for _, a := range audits {
		if strings.Contains(string(a.Payload), `"requested_by":"node-b"`) {
			byB++
		}
	}
	if len(audits) != 2 || byB != 1 {
		t.Fatalf("audits = %d, requested by node-b = %d", len(audits), byB)
	}
}
