package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness/harnesstest"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

const testBridgeURL = "http://127.0.0.1:7340/mcp"

// newHarnessNode is a test node whose external harness is the fake.
func newHarnessNode(t *testing.T, rules policy.Rules, fake *harnesstest.Fake) *testNode {
	t.Helper()
	return newHarnessCfg(t, rules, func(c *Config) {
		c.Harness = fake.Host()
		c.BridgeURL = testBridgeURL
		c.Self.Capabilities = append(c.Self.Capabilities, harness.Capability(harness.ClaudeCode))
	})
}

func toolEvents(evs []Event) []string {
	var out []string
	for _, e := range evs {
		switch e.Kind {
		case EventToolCall:
			out = append(out, "call "+e.Tool+" "+string(e.Decision))
		case EventApproval:
			out = append(out, "approval "+e.Tool+" "+string(e.Decision))
		case EventToolResult:
			out = append(out, "result "+e.Tool)
		}
	}
	return out
}

func TestHarnessTurn(t *testing.T) {
	ctx := context.Background()
	var h *testNode
	var bridgeErr error
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		c.Send(harness.Message{Type: "ready", Session: "cc-1", Model: "claude-test", Auth: "ANTHROPIC_API_KEY"})
		c.Send(harness.Message{Type: "text_delta", Text: "Let me look."})
		c.Send(harness.Message{Type: "assistant", Text: "Let me look."})
		// Reads run straight away; Claude Code's bookkeeping and TELETYPE's own tools
		// (which the bridge decides) aren't shown here.
		if d, _ := c.Ask("t1", "Read", `{"file_path":"/etc/hosts"}`); !d.Allow {
			return
		}
		c.Send(harness.Message{Type: "tool_result", ID: "t1", Text: "127.0.0.1 localhost"})
		c.Ask("t2", "TodoWrite", `{"todos":[]}`)
		c.Send(harness.Message{Type: "tool_result", ID: "t2", Text: "ok"})
		c.Ask("t3", "mcp__teletype__kb_search", `{"query":"hosts"}`)
		// The bridge token works during the turn, for this session.
		id, b, err := h.m.BridgeSession(ctx, s.MCP.Token)
		if err == nil && (b.Instructions != "" || len(b.Tools) == 0) {
			err = errors.New("unexpected bridge")
		}
		if err == nil {
			_, _, err = h.m.CallBridged(ctx, id, "kb_search", json.RawMessage(`{"query":"hosts"}`))
		}
		bridgeErr = err
		c.Send(harness.Message{Type: "tool_result", ID: "t3", Text: "[]"})
		// Commands ask.
		if d, _ := c.Ask("t4", "Bash", `{"command":"systemctl restart nginx"}`); d.Allow {
			c.Send(harness.Message{Type: "tool_result", ID: "t4", Text: "restarted"})
		}
		c.Send(harness.Message{Type: "assistant", Text: "Restarted nginx."})
		c.Finish("Restarted nginx.")
	}}
	h = newHarnessNode(t, policy.Rules{}, fake)

	in, err := h.m.Create(ctx, CreateOptions{Model: "claude-code:opus"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Send(ctx, in.ID, "restart nginx"); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, h.m, in.ID, func(e Event) bool { return e.Kind == EventToolCall && e.Tool == "Bash" })
	ask := evs[len(evs)-1]
	if ask.Decision != policy.Ask || !strings.Contains(string(ask.Input), "nginx") {
		t.Fatalf("Bash call = %+v", ask)
	}
	waitStatus(t, h.m, in.ID, StatusWaiting)
	if err := h.m.Respond(in.ID, "t4", true, false); err != nil {
		t.Fatal(err)
	}
	evs = collect(t, h.m, in.ID, isDone)
	if bridgeErr != nil {
		t.Fatalf("bridge: %v", bridgeErr)
	}
	done := evs[len(evs)-1]
	if done.Kind != EventDone || done.Text != "end_turn" || done.Model != "claude-test" || done.Usage.InputTokens != 10 {
		t.Fatalf("done = %+v", done)
	}
	want := []string{"call Read allow", "result Read", "call kb_search allow", "result kb_search", "call Bash ask", "approval Bash allow", "result Bash"}
	if got := toolEvents(evs); !slices.Equal(got, want) {
		t.Fatalf("tool events = %v", got)
	}
	waitStatus(t, h.m, in.ID, StatusIdle)

	start := fake.Starts()[0]
	if start.Harness != harness.ClaudeCode || start.Model != "opus" || start.Prompt != "restart nginx" || start.WorkDir != h.dir || start.Resume != "" {
		t.Fatalf("start = %+v", start)
	}
	if start.MCP == nil || start.MCP.Name != "teletype" || start.MCP.URL != testBridgeURL || len(start.MCP.Token) != 64 {
		t.Fatalf("mcp = %+v", start.MCP)
	}
	if !slices.Contains(start.Disallowed, "AskUserQuestion") || !strings.Contains(start.System, `on the node "test"`) || !strings.Contains(start.System, "kb_search") {
		t.Fatalf("start = %+v", start)
	}
	// The token ended with the turn.
	if _, _, err := h.m.BridgeSession(ctx, start.MCP.Token); !errors.Is(err, ErrBridgeToken) {
		t.Fatalf("token after the turn: %v", err)
	}

	// Calls are audited under the TELETYPE tool whose policy covered them.
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 10})
	var bash map[string]any
	for _, a := range audits {
		var rec map[string]any
		json.Unmarshal(a.Payload, &rec)
		if rec["harness_tool"] == "Bash" {
			bash = rec
		}
	}
	if bash == nil || bash["tool"] != "shell" || bash["harness"] != "claude-code" || bash["decision"] != "allow" {
		t.Fatalf("audit = %v", bash)
	}

	// The next turn resumes Claude Code's own session.
	if err := h.m.Send(ctx, in.ID, "and check it"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, in.ID, StatusWaiting)
	h.m.Respond(in.ID, "t4", false, false)
	waitStatus(t, h.m, in.ID, StatusIdle)
	if s := fake.Starts()[1]; s.Resume != "cc-1" || s.Prompt != "and check it" {
		t.Fatalf("second start = %+v", s)
	}
}

func TestHarnessPolicy(t *testing.T) {
	ctx := context.Background()
	decisions := map[string]harness.Decision{}
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		for i, call := range [][2]string{
			{"Bash", `{"command":"ls"}`},
			{"Write", `{"file_path":"/tmp/x","content":"x"}`},
			{"Glob", `{"pattern":"*"}`},
			{"WebSearch", `{"query":"nginx"}`},
		} {
			d, _ := c.Ask(string(rune('a'+i)), call[0], call[1])
			decisions[call[0]] = d
		}
		c.Finish("done")
	}}
	// The node denies shell; the specialist only has file tools.
	h := newHarnessNode(t, policy.Rules{Deny: []string{"shell"}, Allow: []string{"fs_write"}}, fake)
	putSpec(t, h, specialist.Spec{ID: "files", Model: "claude-code", Tools: []string{"fs_*"}})

	in, err := h.m.Start(ctx, StartOptions{Text: "@files tidy up"})
	if err != nil {
		t.Fatal(err)
	}
	if in.Model != "claude-code" {
		t.Fatalf("model = %q", in.Model)
	}
	collect(t, h.m, in.ID, isDone)
	if d := decisions["Bash"]; d.Allow || !strings.Contains(d.Message, "isn't available") {
		t.Fatalf("Bash = %+v", d)
	}
	if !decisions["Write"].Allow || !decisions["Glob"].Allow {
		t.Fatalf("decisions = %+v", decisions)
	}
	if d := decisions["WebSearch"]; d.Allow {
		t.Fatalf("WebSearch (not one of @files' tools) = %+v", d)
	}

	// Without the specialist, the node's policy decides.
	clear(decisions)
	in, _ = h.m.Create(ctx, CreateOptions{Model: "claude-code"})
	h.m.Send(ctx, in.ID, "go")
	evs := collect(t, h.m, in.ID, isDone)
	if d := decisions["Bash"]; d.Allow || !strings.Contains(d.Message, "denied") {
		t.Fatalf("Bash = %+v", d)
	}
	if !decisions["WebSearch"].Allow {
		t.Fatalf("decisions = %+v", decisions)
	}
	if got := toolEvents(evs); !slices.Contains(got, "call Bash deny") || !slices.Contains(got, "call WebSearch allow") {
		t.Fatalf("tool events = %v", got)
	}
}

func TestHarnessCancel(t *testing.T) {
	ctx := context.Background()
	interrupted := make(chan bool, 1)
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		c.Ask("t1", "Bash", `{"command":"make deploy"}`)
		<-c.Interrupted()
		interrupted <- true
	}}
	h := newHarnessNode(t, policy.Rules{}, fake)
	in, _ := h.m.Create(ctx, CreateOptions{Model: "claude-code"})
	h.m.Send(ctx, in.ID, "deploy")
	waitPending(t, h.m, in.ID, "t1")
	h.m.Cancel(in.ID)
	evs := collect(t, h.m, in.ID, isDone)
	if e := evs[len(evs)-1]; e.Kind != EventDone || e.Text != "cancelled" {
		t.Fatalf("last event = %+v", e)
	}
	if !<-interrupted {
		t.Fatal("not interrupted")
	}
	waitStatus(t, h.m, in.ID, StatusIdle)
}

func TestHarnessFailures(t *testing.T) {
	ctx := context.Background()
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		c.Send(harness.Message{Type: "error", Text: "Claude Code isn't signed in"})
	}}
	h := newHarnessNode(t, policy.Rules{}, fake)
	in, _ := h.m.Create(ctx, CreateOptions{Model: "claude-code"})
	h.m.Send(ctx, in.ID, "hi")
	evs := collect(t, h.m, in.ID, isDone)
	if e := evs[len(evs)-1]; e.Kind != EventError || e.Text != "claude-code: Claude Code isn't signed in" {
		t.Fatalf("last event = %+v", e)
	}

	// A node without the harness can't run its sessions or specialists.
	plain := newHarness(t, policy.Rules{})
	if _, err := plain.m.Create(ctx, CreateOptions{Model: "claude-code"}); !errors.Is(err, ErrNoHarness) {
		t.Fatalf("Create = %v", err)
	}
	putSpec(t, plain, specialist.Spec{ID: "coder", Model: "claude-code:opus"})
	var pe *PlacementError
	if _, err := plain.m.Create(ctx, CreateOptions{Specialist: "coder"}); !errors.As(err, &pe) || !strings.Contains(pe.Reason, "harness:claude-code") {
		t.Fatalf("placement = %v", err)
	}
	if _, _, err := plain.m.BridgeSession(ctx, ""); !errors.Is(err, ErrBridgeToken) {
		t.Fatalf("empty token = %v", err)
	}
}

func TestHarnessCodex(t *testing.T) {
	ctx := context.Background()
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		c.Send(harness.Message{Type: "ready", Session: "th-1", Model: "gpt-test", Auth: "ChatGPT Plus"})
		// Codex runs known-safe reads without asking; TELETYPE shows and audits them.
		c.Send(harness.Message{Type: "tool_use", ID: "c1", Tool: "exec", Input: json.RawMessage(`{"command":"cat /etc/hosts"}`), Text: "Codex ran this without asking: its read-only sandbox allows it."})
		c.Send(harness.Message{Type: "tool_result", ID: "c1", Text: "127.0.0.1 localhost"})
		// TELETYPE's own tools stay with the bridge.
		c.Send(harness.Message{Type: "tool_use", ID: "k1", Tool: "mcp__teletype__kb_search", Input: json.RawMessage(`{}`)})
		c.Send(harness.Message{Type: "tool_result", ID: "k1", Text: "[]"})
		if d, _ := c.Ask("c2", "exec", `{"command":"systemctl restart nginx","cwd":"/"}`); d.Allow {
			c.Send(harness.Message{Type: "tool_result", ID: "c2", Text: ""})
		}
		if d, _ := c.Ask("f1", "apply_patch", `{"changes":[{"path":"/etc/nginx/nginx.conf","kind":"update","diff":"-a\n+b"}]}`); !d.Allow {
			c.Send(harness.Message{Type: "tool_result", ID: "f1", Text: "Declined.", IsError: true})
		}
		c.Finish("Restarted nginx; the edit was denied.")
	}}
	h := newHarnessNode(t, policy.Rules{}, fake)
	in, err := h.m.Create(ctx, CreateOptions{Model: "codex:gpt-test"})
	if err != nil {
		t.Fatal(err)
	}
	h.m.Send(ctx, in.ID, "restart nginx")
	collect(t, h.m, in.ID, func(e Event) bool { return e.Kind == EventToolCall && e.CallID == "c2" })
	h.m.Respond(in.ID, "c2", true, false)
	collect(t, h.m, in.ID, func(e Event) bool { return e.Kind == EventToolCall && e.CallID == "f1" })
	h.m.Respond(in.ID, "f1", false, false)
	evs := collect(t, h.m, in.ID, isDone)
	if done := evs[len(evs)-1]; done.Kind != EventDone || done.Model != "claude-test" {
		t.Fatalf("done = %+v", done)
	}
	all := evs // watching from the start replays the whole turn
	want := []string{"call exec allow", "result exec", "call exec ask", "approval exec allow", "result exec", "call apply_patch ask", "approval apply_patch deny", "result apply_patch"}
	if got := toolEvents(all); !slices.Equal(got, want) {
		t.Fatalf("tool events = %v", got)
	}
	for _, e := range all {
		if e.Kind == EventToolCall && e.CallID == "c1" && !strings.Contains(e.Text, "without asking") {
			t.Fatalf("unasked call = %+v", e)
		}
	}
	if s := fake.Starts()[0]; s.Harness != harness.Codex || s.Model != "gpt-test" {
		t.Fatalf("start = %+v", s)
	}

	// Codex's calls are audited under the TELETYPE tools whose policy covers them.
	audits, _ := h.kb.List(ctx, kb.Filter{Kind: AuditKind, Limit: 20})
	got := map[string]string{}
	for _, a := range audits {
		var rec map[string]any
		json.Unmarshal(a.Payload, &rec)
		if ht, _ := rec["harness_tool"].(string); ht != "" {
			got[ht+" "+rec["decision"].(string)] = rec["tool"].(string)
		}
	}
	if got["exec allow"] != "shell" || got["apply_patch deny"] != "fs_edit" || len(got) != 2 {
		t.Fatalf("audits = %v", got)
	}
}

func TestHarnessStatuses(t *testing.T) {
	ctx := context.Background()
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		if s.Harness == harness.Codex {
			c.Send(harness.Message{Type: "status", SignedIn: true, Account: "ChatGPT Pro"})
		} else {
			c.Send(harness.Message{Type: "status", Text: "Claude Code isn't signed in."})
		}
	}}
	h := newHarnessNode(t, policy.Rules{}, fake)
	sts := h.m.HarnessStatuses(ctx)
	if len(sts) != 2 || sts[0].Harness != harness.ClaudeCode || sts[0].SignedIn || sts[1].Account != "ChatGPT Pro" || !sts[1].SignedIn {
		t.Fatalf("statuses = %+v", sts)
	}
	plain := newHarness(t, policy.Rules{})
	for _, st := range plain.m.HarnessStatuses(ctx) {
		if st.SignedIn || !strings.Contains(st.Problem, "harness-host") {
			t.Fatalf("no harness-host: %+v", st)
		}
	}
}
