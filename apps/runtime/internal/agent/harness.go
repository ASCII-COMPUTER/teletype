package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// External harnesses (Claude Code and Codex) run a session's turns in their own loop,
// with their own tools and the user's own sign-in to them. TELETYPE stays in charge of
// what they do: each tool call they ask about is decided here (the policy, the
// specialist's tools, the user's approval), and is shown, audited and distilled into
// runbooks like the native harness's calls. Calls a harness makes without asking
// (Codex's known-safe, read-only commands) are shown and audited as they happen.
// TELETYPE's own tools reach them through the MCP bridge, which a per-turn token ties
// to the session.

// Errors.
var (
	ErrNoHarness   = errors.New("harness isn't available on this node (it needs harness-host and the harness's CLI)")
	ErrBridgeToken = errors.New("unknown or expired bridge token")
)

// BridgeServer is the name harnesses know TELETYPE's MCP server by.
const BridgeServer = "teletype"

// Harnesses lists the external harnesses this node can run.
func (m *Manager) Harnesses() []string {
	var out []string
	for _, n := range harness.Names {
		if m.cfg.Harness.Has(n) {
			out = append(out, n)
		}
	}
	return out
}

// HarnessStatuses checks every external harness TELETYPE knows, in parallel: whether
// it's installed here and signed in.
func (m *Manager) HarnessStatuses(ctx context.Context) []harness.Status {
	out := make([]harness.Status, len(harness.Names))
	var wg sync.WaitGroup
	for i, n := range harness.Names {
		if m.cfg.Harness == nil {
			out[i] = harness.Status{Harness: n, Problem: "harness-host isn't installed on this node (set harness_host or TELETYPE_HARNESS_HOST)"}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = m.cfg.Harness.Status(ctx, n)
		}()
	}
	wg.Wait()
	return out
}

func isHarnessModel(model string) bool {
	_, _, ok := harness.Parse(model)
	return ok
}

// harnessTools maps harnesses' tools to the TELETYPE tools whose policy covers them:
// a rule for "shell" covers Claude Code's Bash and Codex's commands too. Other tools
// keep their own name, and the default policy asks before running them.
var harnessTools = map[string]string{
	// Claude Code
	"Bash":         "shell",
	"PowerShell":   "shell",
	"Read":         "fs_read",
	"Grep":         "fs_read",
	"LSP":          "fs_read",
	"Glob":         "fs_list",
	"Write":        "fs_write",
	"Edit":         "fs_edit",
	"MultiEdit":    "fs_edit",
	"NotebookEdit": "fs_edit",
	"WebFetch":     "web_fetch",
	"WebSearch":    "web_search",
	// Codex (as harness-host names its calls)
	"exec":        "shell",
	"apply_patch": "fs_edit",
}

// harnessReadOnly are mapped tools that aren't native tools but don't change anything.
var harnessReadOnly = map[string]bool{"web_search": true}

// harnessInternal are a harness's own bookkeeping tools: they change nothing outside
// the session, and calls made by the subagents they start are decided one by one.
// They run without being shown or audited.
var harnessInternal = map[string]bool{
	"Agent": true, "Task": true, "TodoWrite": true, "TaskCreate": true, "TaskGet": true,
	"TaskList": true, "TaskUpdate": true, "TaskStop": true, "ToolSearch": true,
	"EnterPlanMode": true, "ExitPlanMode": true, "Skill": true, "ListAgents": true,
	"ListMcpResourcesTool": true, "ReadMcpResourceTool": true, "ReadMcpResourceDirTool": true,
	"WaitForMcpServers": true,
}

// harnessDisallowed are taken away from harnesses: nobody can answer a question
// mid-turn, and scheduled work would outlive the turn's process.
var harnessDisallowed = []string{"AskUserQuestion", "CronCreate", "CronDelete", "CronList", "ScheduleWakeup", "RemoteTrigger"}

// harnessTool returns the tool whose policy decides a harness's call to ext.
func (m *Manager) harnessTool(ext string) (t *tools.Tool, internal bool) {
	if harnessInternal[ext] {
		return &tools.Tool{Name: ext, ReadOnly: true}, true
	}
	name := ext
	if n, ok := harnessTools[ext]; ok {
		name = n
	}
	if t, ok := m.cfg.Tools.Get(name); ok {
		return t, false
	}
	return &tools.Tool{Name: name, ReadOnly: harnessReadOnly[name]}, false
}

// permits reports whether the session's specialist and delegation let it use a tool.
func (s *session) permits(rt *turnSetup, name string) bool {
	if spec := rt.spec; spec != nil && len(spec.Tools) > 0 && !slices.ContainsFunc(spec.Tools, func(p string) bool { return tools.Match(p, name) }) {
		return false
	}
	if d := s.info.Delegation; d != nil && len(d.Tools) > 0 && !slices.Contains(d.Tools, name) {
		return false
	}
	return true
}

// harnessCall is a harness's tool call that went through the policy.
type harnessCall struct{ ext, tool string }

// runHarness runs a turn on an external harness. model is the harness's model ("" for
// its default).
func (s *session) runHarness(ctx context.Context, name, model string) {
	m := s.m
	fail := func(err error) { s.emit(Event{Kind: EventError, Text: err.Error()}) }
	if !m.cfg.Harness.Has(name) {
		fail(fmt.Errorf("%w: %s", ErrNoHarness, name))
		return
	}
	rt, err := s.prepare(ctx)
	if err != nil {
		fail(err)
		return
	}
	resume, err := m.cfg.Store.harnessSession(ctx, s.info.ID)
	if err != nil {
		fail(err)
		return
	}
	start := harness.Start{
		Harness:    name,
		Model:      model,
		Prompt:     s.lastUserText(),
		WorkDir:    s.info.WorkDir,
		Resume:     resume,
		Disallowed: harnessDisallowed,
	}
	if m.cfg.BridgeURL != "" {
		token := m.newBridgeToken(s.info.ID)
		defer m.dropBridgeToken(token)
		start.MCP = &harness.MCPServer{Name: BridgeServer, URL: m.cfg.BridgeURL, Token: token}
	}
	start.System = s.harnessPrompt(rt, start.MCP != nil)

	answeredBy := ""
	var mu sync.Mutex
	calls := map[string]harnessCall{}
	res, err := m.cfg.Harness.Run(ctx, start, harness.Handler{
		OnMessage: func(msg harness.Message) {
			switch msg.Type {
			case "ready":
				if msg.Session != "" && msg.Session != resume {
					if err := m.cfg.Store.setHarnessSession(context.Background(), s.info.ID, msg.Session); err != nil {
						m.log.Error("storing the harness's session", "session", s.info.ID, "err", err)
					}
				}
				answeredBy = msg.Model
				m.log.Debug("harness turn", "session", s.info.ID, "harness", name, "version", msg.Version, "model", msg.Model, "auth", msg.Auth)
			case "text_delta":
				s.emit(Event{Kind: EventTextDelta, Text: msg.Text})
			case "thinking_delta":
				s.emit(Event{Kind: EventThinkingDelta, Text: msg.Text})
			case "assistant":
				if strings.TrimSpace(msg.Text) != "" {
					s.emit(Event{Kind: EventAssistant, Text: msg.Text})
				}
			case "thinking":
				if strings.TrimSpace(msg.Text) != "" {
					s.emit(Event{Kind: EventThinking, Text: msg.Text})
				}
			case "tool_use":
				s.harnessRan(msg, func(c harnessCall) {
					mu.Lock()
					calls[msg.ID] = c
					mu.Unlock()
				})
			case "tool_result":
				mu.Lock()
				c, ok := calls[msg.ID]
				delete(calls, msg.ID)
				mu.Unlock()
				if !ok {
					return // an internal tool, or TELETYPE's own (the bridge shows those)
				}
				s.emit(Event{Kind: EventToolResult, CallID: msg.ID, Tool: c.ext, Text: truncateOutput(msg.Text), IsError: msg.IsError})
				if !msg.IsError && m.changes(c.tool) {
					s.mu.Lock()
					s.changed = true
					s.mu.Unlock()
				}
			}
		},
		Permission: func(ctx context.Context, msg harness.Message) (bool, string) {
			if strings.HasPrefix(msg.Tool, "mcp__"+BridgeServer+"__") {
				return true, "" // the bridge decides its own calls
			}
			t, internal := m.harnessTool(msg.Tool)
			if internal {
				return true, ""
			}
			input := msg.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			tu := llm.Block{Type: llm.BlockToolUse, ID: msg.ID, Name: msg.Tool, Input: validJSON(input)}
			if !s.permits(rt, t.Name) {
				s.emit(Event{Kind: EventToolCall, CallID: tu.ID, Tool: tu.Name, Input: tu.Input, Decision: policy.Deny, Text: "not one of this session's tools"})
				m.audit(s.info, tu, t.Name, policy.Deny)
				return false, msg.Tool + " isn't available in this session (TELETYPE allows it only some tools)"
			}
			mu.Lock()
			calls[msg.ID] = harnessCall{ext: msg.Tool, tool: t.Name}
			mu.Unlock()
			d, _, ok := s.authorize(ctx, rt, tu, t)
			switch {
			case !ok:
				return false, "cancelled"
			case d == policy.Deny:
				return false, "The user denied this call in TELETYPE. Ask them how to proceed or try something else; don't retry it unchanged."
			}
			return true, ""
		},
	})

	switch {
	case ctx.Err() != nil:
		s.emit(Event{Kind: EventDone, Text: "cancelled", Model: answeredBy})
		return
	case err != nil:
		fail(fmt.Errorf("%s: %w", name, err))
		return
	case res.IsError:
		text := res.Text
		if text == "" {
			text = "the harness reported an error"
		}
		fail(fmt.Errorf("%s: %s", name, text))
		return
	}
	if res.Model != "" {
		answeredBy = res.Model
	}
	if strings.TrimSpace(res.Text) != "" {
		if err := s.addMessage(llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: res.Text}}}); err != nil {
			fail(fmt.Errorf("storing message: %w", err))
			return
		}
	}
	usage := &llm.Usage{}
	if u := res.Usage; u != nil {
		*usage = llm.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens}
	}
	stop := res.Stop
	if stop == "" {
		stop = string(llm.StopEndTurn)
	}
	s.emit(Event{Kind: EventDone, Text: stop, Usage: usage, Model: answeredBy})
}

// harnessRan shows and audits a tool call the harness made without asking, and passes
// it to record so its result is shown too.
func (s *session) harnessRan(msg harness.Message, record func(harnessCall)) {
	m := s.m
	if strings.HasPrefix(msg.Tool, "mcp__"+BridgeServer+"__") {
		return
	}
	t, internal := m.harnessTool(msg.Tool)
	if internal {
		return
	}
	input := msg.Input
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	tu := llm.Block{Type: llm.BlockToolUse, ID: msg.ID, Name: msg.Tool, Input: validJSON(input)}
	reason := msg.Text
	if reason == "" {
		reason = "the harness ran this without asking"
	}
	record(harnessCall{ext: msg.Tool, tool: t.Name})
	s.emit(Event{Kind: EventToolCall, CallID: tu.ID, Tool: tu.Name, Input: tu.Input, Decision: policy.Allow, Text: reason})
	m.audit(s.info, tu, t.Name, policy.Allow)
}

// lastUserText is the text of the latest user message: the harness's prompt.
func (s *session) lastUserText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.messages) - 1; i >= 0; i-- {
		msg := s.messages[i]
		if msg.Role != llm.RoleUser {
			continue
		}
		var parts []string
		for _, b := range msg.Blocks {
			if b.Type == llm.BlockText {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

// harnessPrompt is appended to the harness's own system prompt.
func (s *session) harnessPrompt(rt *turnSetup, bridged bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are running inside TELETYPE, on the node %q, which connects you to the user's other machines.", s.m.cfg.NodeName)
	if bridged {
		fmt.Fprintf(&b, " TELETYPE's tools are on its MCP server, %q.", BridgeServer)
	}
	b.WriteString(" Your tool calls go through TELETYPE's permissions: some wait for the user's approval in TELETYPE, and a denied call means the user said no, so don't retry it unchanged. Nobody can answer AskUserQuestion here; ask in your reply instead.")
	if d := s.info.Delegation; d != nil {
		from := "the general agent"
		if d.ParentSpecialist != "" {
			from = "@" + d.ParentSpecialist
		}
		fmt.Fprintf(&b, "\n\nThis session was delegated to you by %s. Its request is the user's message; your final answer goes back to it. You run with its permissions, so some tools may be unavailable or need approval.", from)
	}
	if s.info.Thread != "" {
		b.WriteString("\n\n" + thread.SummaryInstruction)
	}
	if bridged {
		s.mu.Lock()
		mem, books := s.memory, s.runbooks
		s.mu.Unlock()
		b.WriteString("\n\n")
		b.WriteString(bridgeInstructions(s.info, rt.spec, mem, rt.team, books))
	}
	return b.String()
}

// truncateOutput keeps tool output in events to a reasonable size.
func truncateOutput(s string) string {
	const max = 32 << 10
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n… [truncated %d bytes]", len(s)-max)
}

func (m *Manager) newBridgeToken(id string) string {
	b := make([]byte, 32)
	rand.Read(b)
	t := hex.EncodeToString(b)
	m.mu.Lock()
	m.bridgeTokens[t] = id
	m.mu.Unlock()
	return t
}

func (m *Manager) dropBridgeToken(t string) {
	m.mu.Lock()
	delete(m.bridgeTokens, t)
	m.mu.Unlock()
}

// BridgeSession resolves a bridge token: the harness session it was issued to, and
// that session's bridge. Tokens last for one turn.
func (m *Manager) BridgeSession(ctx context.Context, token string) (string, Bridge, error) {
	m.mu.Lock()
	id, ok := m.bridgeTokens[token]
	m.mu.Unlock()
	if !ok || token == "" {
		return "", Bridge{}, ErrBridgeToken
	}
	s, err := m.load(id)
	if err != nil {
		return "", Bridge{}, err
	}
	b, _, err := s.bridge(ctx)
	// The harness has the instructions in its system prompt already.
	b.Instructions = ""
	return id, b, err
}
