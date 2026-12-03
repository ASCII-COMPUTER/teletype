package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// The bridge offers TELETYPE's own tools to other agents (Claude Code, Codex, any MCP
// client): the shared knowledge base, memory and delegation. They bring their own
// files and shell. Bridged calls run in a TELETYPE session, so they go through the
// same policy, approvals, audit and event log as the native harness's calls.

// BridgeTools are the tools the bridge offers.
var BridgeTools = []string{"kb_search", "kb_record", "memory_save", tools.DelegateName}

// ClientModel is the model of sessions that an MCP client drives ("mcp:<client>").
const ClientModel = "mcp"

// Errors.
var (
	ErrClientSession = errors.New("this session is driven by an MCP client; it doesn't take messages")
	ErrUnknownTool   = errors.New("unknown tool")
)

// IsClientModel reports whether a session model means an MCP client drives it.
func IsClientModel(model string) bool {
	return model == ClientModel || strings.HasPrefix(model, ClientModel+":")
}

// Bridge is what an MCP client gets: instructions for its model, and tools.
type Bridge struct {
	Instructions string
	Tools        []*tools.Tool
}

// BridgeFor describes the bridge for a client working as a specialist ("" for the
// general agent). The specialist must be able to run on this node.
func (m *Manager) BridgeFor(ctx context.Context, specialistID string) (Bridge, error) {
	s := &session{m: m, info: Info{Specialist: specialistID, WorkDir: m.cfg.WorkDir}}
	b, _, err := s.bridge(ctx)
	return b, err
}

// bridge resolves a session's bridged tools, like prepare does for a turn.
func (s *session) bridge(ctx context.Context) (Bridge, *turnSetup, error) {
	rt, err := s.prepare(ctx)
	if err != nil {
		return Bridge{}, nil, err
	}
	rt.tools = rt.tools.Filter(BridgeTools)
	s.mu.Lock()
	mem, books := s.memory, s.runbooks
	s.mu.Unlock()
	b := Bridge{Instructions: bridgeInstructions(s.info, rt.spec, mem, rt.team, books)}
	for _, name := range rt.tools.Names() {
		t, _ := rt.tools.Get(name)
		b.Tools = append(b.Tools, t)
	}
	return b, rt, nil
}

// OpenClient creates the session an MCP client's calls run in. client is the name it
// gave (e.g. "claude-code").
func (m *Manager) OpenClient(ctx context.Context, client, specialistID string) (Info, error) {
	name := clientName(client)
	model, title := ClientModel, "MCP client"
	if name != "" {
		model += ":" + name
		title += ": " + name
	}
	if specialistID != "" {
		title += " as @" + specialistID
	}
	return m.Create(ctx, CreateOptions{Model: model, Title: title, Specialist: specialistID, client: true})
}

// clientName makes a client's self-reported name safe to show and store.
func clientName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteRune('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	return b.String()
}

// CallBridged runs one bridged tool call in a session. It returns the tool's output
// and whether it failed (including being denied); err means the call couldn't be
// made at all.
func (m *Manager) CallBridged(ctx context.Context, id, name string, input json.RawMessage) (string, bool, error) {
	s, err := m.load(id)
	if err != nil {
		return "", false, err
	}
	_, rt, err := s.bridge(ctx)
	if err != nil {
		return "", false, err
	}
	if _, ok := rt.tools.Get(name); !ok {
		return "", false, fmt.Errorf("%w %q", ErrUnknownTool, name)
	}
	callID := "mcp_" + newID()
	ctx, done := s.beginExternal(ctx, callID)
	defer done()
	res := s.callTool(ctx, s.env(), rt, llm.Block{Type: llm.BlockToolUse, ID: callID, Name: name, Input: input})
	return res.Text, res.IsError, nil
}

// beginExternal tracks a call made from outside a turn: Cancel stops it, and the
// session shows as running while any are.
func (s *session) beginExternal(ctx context.Context, callID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	first := len(s.external) == 0 && s.cancel == nil
	s.external[callID] = cancel
	s.mu.Unlock()
	if first {
		s.setStatus(StatusRunning)
	}
	return ctx, func() {
		cancel()
		s.mu.Lock()
		delete(s.external, callID)
		last := len(s.external) == 0 && s.cancel == nil
		s.mu.Unlock()
		if last {
			s.setStatus(StatusIdle)
		}
	}
}
