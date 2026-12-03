// Package agent runs agent sessions with TELETYPE's native harness: a model (any
// provider in llm), the node's tools, and the policy engine deciding every call.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// EventKind is the kind of a session event.
type EventKind string

const (
	EventUser          EventKind = "user"
	EventAssistant     EventKind = "assistant"
	EventThinking      EventKind = "thinking"
	EventToolCall      EventKind = "tool_call"
	EventToolResult    EventKind = "tool_result"
	EventApproval      EventKind = "approval"
	EventDone          EventKind = "done"
	EventError         EventKind = "error"
	EventTextDelta     EventKind = "text_delta"
	EventThinkingDelta EventKind = "thinking_delta"
)

// Event is one entry in a session's history. Delta events are live-only (Seq 0).
type Event struct {
	Seq      int64           `json:"seq"`
	Time     time.Time       `json:"time"`
	Kind     EventKind       `json:"kind"`
	Text     string          `json:"text,omitempty"`
	CallID   string          `json:"call_id,omitempty"`
	Tool     string          `json:"tool,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Decision policy.Decision `json:"decision,omitempty"`
	IsError  bool            `json:"is_error,omitempty"`
	Usage    *llm.Usage      `json:"usage,omitempty"`
	Model    string          `json:"model,omitempty"`
}

// Update is what watchers receive: an event, or a session status change.
type Update struct {
	Event *Event
	Info  *Info
}

// Errors.
var (
	ErrBusy       = errors.New("session is already running a turn")
	ErrNoApproval = errors.New("no tool call is waiting for approval with that id")
	ErrEmpty      = errors.New("message is empty")
)

// AuditKind is the knowledge-base entry kind recording each tool call.
const AuditKind = "agent.tool_call"

// Config configures a Manager.
type Config struct {
	Store        *Store
	KB           *kb.Store
	Providers    *llm.Registry
	DefaultModel string
	// Effort is the reasoning effort hint passed to models (default "high").
	Effort   string
	WorkDir  string
	Tools    *tools.Set
	Policy   policy.Rules
	NodeName string
	// OnAppend is called after the agent writes to the knowledge base.
	OnAppend func()
	// MaxSteps caps model calls per turn (default 200).
	MaxSteps int
	// Self is this node, for specialist placement.
	Self specialist.Node
	// Members lists the network's nodes (with capabilities) to show where specialists
	// can run. Optional.
	Members func(ctx context.Context) ([]specialist.Node, error)
	// RouterModel, if set, picks a specialist for new sessions that don't @mention one.
	RouterModel string
	// RemotePolicy tightens the policy for sessions other nodes start here. Like a
	// specialist's policy, it can't loosen the node's own.
	RemotePolicy policy.Rules
	Log          *slog.Logger
}

// Manager owns this node's sessions.
type Manager struct {
	cfg Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	live map[string]*session
	wg   sync.WaitGroup
}

type approval struct{ approve, always bool }

type session struct {
	m *Manager

	mu       sync.Mutex
	info     Info
	seq      int64
	messages []llm.Message
	cancel   context.CancelFunc // set while a turn runs
	pending  map[string]chan approval
	grants   map[string]bool // tools approved for the rest of the session
	subs     map[chan Update]struct{}
	// memory is the memory block of the system prompt, read once per loaded session
	// so the prompt stays byte-stable (and cached) while new notes are saved.
	memory       string
	memoryLoaded bool
}

// NewManager creates a Manager. Sessions a previous run left mid-turn are marked
// idle: their turn can't resume, but the user can continue the conversation.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 200
	}
	if cfg.Effort == "" {
		cfg.Effort = "high"
	}
	if cfg.Tools == nil {
		cfg.Tools = tools.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{cfg: cfg, log: cfg.Log, ctx: ctx, cancel: cancel, live: map[string]*session{}}
	ids, err := cfg.Store.unfinished(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	for _, id := range ids {
		s, err := m.load(id)
		if err != nil {
			cancel()
			return nil, err
		}
		s.emit(Event{Kind: EventError, Text: "interrupted: the node restarted during this turn"})
		s.setStatus(StatusIdle)
	}
	return m, nil
}

// Close stops running turns and waits for them to finish.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

// DefaultModel is the model new sessions use unless they pick one.
func (m *Manager) DefaultModel() string { return m.cfg.DefaultModel }

// Providers lists configured model providers.
func (m *Manager) Providers() []string { return m.cfg.Providers.Names() }

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// CreateOptions configure a new session. Zero values use the defaults.
type CreateOptions struct {
	Model   string
	Title   string
	WorkDir string
	// Specialist runs the session as that specialist.
	Specialist string
	// Origin is the node starting the session, if it isn't this one.
	Origin string
}

// Create starts a new, empty session.
func (m *Manager) Create(ctx context.Context, o CreateOptions) (Info, error) {
	model := o.Model
	if o.Specialist != "" {
		d, err := m.placeHere(ctx, o.Specialist)
		if err != nil {
			return Info{}, err
		}
		if model == "" {
			model = d.Model
		}
	}
	if model == "" {
		model = m.cfg.DefaultModel
	}
	if _, _, err := m.cfg.Providers.Resolve(model); err != nil {
		return Info{}, err
	}
	workdir := o.WorkDir
	if workdir == "" {
		workdir = m.cfg.WorkDir
	}
	now := time.Now()
	in := Info{ID: newID(), Title: o.Title, Model: model, WorkDir: workdir, Specialist: o.Specialist, Origin: o.Origin, Status: StatusIdle, CreatedAt: now, UpdatedAt: now}
	if err := m.cfg.Store.create(ctx, in); err != nil {
		return Info{}, err
	}
	return in, nil
}

// List returns recent sessions, most recently active first.
func (m *Manager) List(ctx context.Context, limit int) ([]Info, error) {
	return m.ListFrom(ctx, "", limit)
}

// ListFrom is List limited to sessions the origin node started ("" for all).
func (m *Manager) ListFrom(ctx context.Context, origin string, limit int) ([]Info, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	return m.cfg.Store.list(ctx, origin, limit)
}

// Info returns a session's current description.
func (m *Manager) Info(id string) (Info, error) {
	s, err := m.load(id)
	if err != nil {
		return Info{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info, nil
}

// Sessions is the session store, which also keeps references to remote sessions.
func (m *Manager) Sessions() *Store { return m.cfg.Store }

// Get returns a session and its stored events.
func (m *Manager) Get(ctx context.Context, id string) (Info, []Event, error) {
	s, err := m.load(id)
	if err != nil {
		return Info{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	evs, err := m.cfg.Store.events(ctx, id, 0)
	return s.info, evs, err
}

func (m *Manager) load(id string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.live[id]; ok {
		return s, nil
	}
	info, err := m.cfg.Store.get(m.ctx, id)
	if err != nil {
		return nil, err
	}
	msgs, err := m.cfg.Store.messages(m.ctx, id)
	if err != nil {
		return nil, err
	}
	seq, err := m.cfg.Store.lastSeq(m.ctx, id)
	if err != nil {
		return nil, err
	}
	s := &session{
		m: m, info: info, seq: seq, messages: msgs,
		pending: map[string]chan approval{}, grants: map[string]bool{}, subs: map[chan Update]struct{}{},
	}
	m.live[id] = s
	return s, nil
}

// Send adds a user message and starts a turn in the background.
func (m *Manager) Send(ctx context.Context, id, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return ErrEmpty
	}
	s, err := m.load(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return ErrBusy
	}
	turnCtx, cancel := context.WithCancel(m.ctx)
	s.cancel = cancel
	untitled := s.info.Title == ""
	s.mu.Unlock()

	if untitled {
		title := text
		if i := strings.IndexByte(title, '\n'); i >= 0 {
			title = title[:i]
		}
		if len(title) > 60 {
			title = strings.TrimSpace(title[:57]) + "…"
		}
		if err := m.cfg.Store.setTitle(ctx, id, title); err == nil {
			s.mu.Lock()
			s.info.Title = title
			s.mu.Unlock()
		}
	}

	// A turn that was interrupted mid-tool-call leaves tool_use blocks without
	// results; answer them so the conversation stays valid.
	msg := llm.Message{Role: llm.RoleUser}
	if n := len(s.messages); n > 0 && s.messages[n-1].Role == llm.RoleAssistant {
		for _, tu := range s.messages[n-1].ToolUses() {
			msg.Blocks = append(msg.Blocks, llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: "not run: the turn was interrupted", IsError: true})
		}
	}
	msg.Blocks = append(msg.Blocks, llm.Block{Type: llm.BlockText, Text: text})
	if err := s.addMessage(msg); err != nil {
		cancel()
		s.mu.Lock()
		s.cancel = nil
		s.mu.Unlock()
		return err
	}
	s.emit(Event{Kind: EventUser, Text: text})
	s.setStatus(StatusRunning)

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		s.runTurn(turnCtx)
		s.mu.Lock()
		s.cancel = nil
		s.mu.Unlock()
		s.setStatus(StatusIdle)
	}()
	return nil
}

// Respond resolves a tool call waiting for approval.
func (m *Manager) Respond(id, callID string, approve, always bool) error {
	s, err := m.load(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ch, ok := s.pending[callID]
	if ok {
		delete(s.pending, callID)
	}
	s.mu.Unlock()
	if !ok {
		return ErrNoApproval
	}
	ch <- approval{approve: approve, always: always}
	return nil
}

// Cancel stops a session's running turn, if any.
func (m *Manager) Cancel(id string) error {
	s, err := m.load(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Watch streams a session's stored events after afterSeq, then live updates. The
// channel is closed when ctx ends or the watcher falls too far behind (reconnect
// with the last seq seen).
func (m *Manager) Watch(ctx context.Context, id string, afterSeq int64) (Info, <-chan Update, error) {
	s, err := m.load(id)
	if err != nil {
		return Info{}, nil, err
	}
	s.mu.Lock()
	backlog, err := m.cfg.Store.events(ctx, id, afterSeq)
	if err != nil {
		s.mu.Unlock()
		return Info{}, nil, err
	}
	// Room for the whole backlog plus live updates.
	ch := make(chan Update, len(backlog)+1024)
	for i := range backlog {
		ch <- Update{Event: &backlog[i]}
	}
	s.subs[ch] = struct{}{}
	info := s.info
	s.mu.Unlock()

	go func() {
		<-ctx.Done()
		s.mu.Lock()
		if _, ok := s.subs[ch]; ok {
			delete(s.subs, ch)
			close(ch)
		}
		s.mu.Unlock()
	}()
	return info, ch, nil
}

// broadcast sends u to every watcher. Callers hold s.mu.
func (s *session) broadcast(u Update) {
	for ch := range s.subs {
		select {
		case ch <- u:
		default:
			// Too far behind: drop the watcher rather than block the session.
			delete(s.subs, ch)
			close(ch)
		}
	}
}

// emit records and broadcasts an event. Delta events aren't stored.
func (s *session) emit(ev Event) {
	ev.Time = time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.Kind != EventTextDelta && ev.Kind != EventThinkingDelta {
		s.seq++
		ev.Seq = s.seq
		if err := s.m.cfg.Store.appendEvent(context.Background(), s.info.ID, ev); err != nil {
			s.m.log.Error("storing session event", "session", s.info.ID, "err", err)
		}
	}
	s.broadcast(Update{Event: &ev})
}

func (s *session) setStatus(st Status) {
	if err := s.m.cfg.Store.setStatus(context.Background(), s.info.ID, st); err != nil {
		s.m.log.Error("storing session status", "session", s.info.ID, "err", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.Status = st
	s.info.UpdatedAt = time.Now()
	info := s.info
	s.broadcast(Update{Info: &info})
}

func (s *session) addMessage(msg llm.Message) error {
	s.mu.Lock()
	idx := len(s.messages)
	s.mu.Unlock()
	if err := s.m.cfg.Store.appendMessage(context.Background(), s.info.ID, idx, msg); err != nil {
		return err
	}
	s.mu.Lock()
	s.messages = append(s.messages, msg)
	s.mu.Unlock()
	return nil
}

// runTurn calls the model until it stops asking for tools.
func (s *session) runTurn(ctx context.Context) {
	m := s.m
	provider, model, err := m.cfg.Providers.Resolve(s.info.Model)
	if err != nil {
		s.emit(Event{Kind: EventError, Text: err.Error()})
		return
	}
	rt, err := s.prepare(ctx)
	if err != nil {
		s.emit(Event{Kind: EventError, Text: err.Error()})
		return
	}
	env := &tools.Env{WorkDir: s.info.WorkDir, Store: m.cfg.KB, OnAppend: m.cfg.OnAppend, Specialist: s.info.Specialist}
	var usage llm.Usage
	// answeredBy is the model that actually answered (it can differ after a server-side fallback).
	answeredBy := model
	for step := 0; ; step++ {
		if step == m.cfg.MaxSteps {
			s.emit(Event{Kind: EventError, Text: fmt.Sprintf("stopped after %d model calls in one turn", step)})
			return
		}
		s.mu.Lock()
		msgs := append([]llm.Message(nil), s.messages...)
		s.mu.Unlock()
		res, err := provider.Stream(ctx, llm.Request{
			Model:    model,
			System:   rt.system,
			Messages: msgs,
			Tools:    rt.tools.Defs(),
			Effort:   m.cfg.Effort,
		}, func(ev llm.Event) {
			kind := EventTextDelta
			if ev.Kind == llm.EventThinking {
				kind = EventThinkingDelta
			}
			s.emit(Event{Kind: kind, Text: ev.Text})
		})
		if err != nil {
			if ctx.Err() != nil {
				s.emit(Event{Kind: EventDone, Text: "cancelled", Usage: &usage, Model: answeredBy})
				return
			}
			s.emit(Event{Kind: EventError, Text: err.Error()})
			return
		}
		usage.InputTokens += res.Usage.InputTokens
		usage.OutputTokens += res.Usage.OutputTokens
		usage.CacheReadTokens += res.Usage.CacheReadTokens
		usage.CacheWriteTokens += res.Usage.CacheWriteTokens
		if res.Model != "" {
			answeredBy = res.Model
		}
		// Tool input can be malformed (e.g. cut off by the output limit). Keep it as a
		// JSON string so the message can be stored and replayed; validation rejects it.
		for i, b := range res.Message.Blocks {
			if b.Type == llm.BlockToolUse && !json.Valid(b.Input) {
				res.Message.Blocks[i].Input = validJSON(b.Input)
			}
		}
		if len(res.Message.Blocks) > 0 || res.Message.Native != nil {
			if err := s.addMessage(res.Message); err != nil {
				s.emit(Event{Kind: EventError, Text: "storing message: " + err.Error()})
				return
			}
		}
		for _, b := range res.Message.Blocks {
			if b.Type == llm.BlockThinking && strings.TrimSpace(b.Text) != "" {
				s.emit(Event{Kind: EventThinking, Text: b.Text})
			}
		}
		if text := res.Message.Text(); strings.TrimSpace(text) != "" {
			s.emit(Event{Kind: EventAssistant, Text: text})
		}

		uses := res.Message.ToolUses()
		switch res.Stop {
		case llm.StopRefusal:
			msg := "the model declined this request"
			if res.StopDetail != "" {
				msg += " (" + res.StopDetail + ")"
			}
			s.emit(Event{Kind: EventError, Text: msg})
			if len(uses) > 0 {
				s.answerAll(uses, "not run: the response was declined")
			}
			return
		case llm.StopPause:
			continue
		case llm.StopMaxTokens:
			if len(uses) == 0 {
				s.emit(Event{Kind: EventDone, Text: string(res.Stop), Usage: &usage, Model: answeredBy})
				return
			}
			// The tool calls may be cut off; don't run them, let the model retry.
			if err := s.answerAll(uses, "not run: the response hit the output limit before this call was complete; try again with less input"); err != nil {
				return
			}
			continue
		}
		if len(uses) == 0 {
			s.emit(Event{Kind: EventDone, Text: string(res.Stop), Usage: &usage, Model: answeredBy})
			return
		}
		results := make([]llm.Block, 0, len(uses))
		for _, tu := range uses {
			results = append(results, s.callTool(ctx, env, rt, tu))
		}
		if err := s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: results}); err != nil {
			s.emit(Event{Kind: EventError, Text: "storing message: " + err.Error()})
			return
		}
		if ctx.Err() != nil {
			s.emit(Event{Kind: EventDone, Text: "cancelled", Usage: &usage, Model: answeredBy})
			return
		}
	}
}

// answerAll answers tool calls without running them.
func (s *session) answerAll(uses []llm.Block, reason string) error {
	results := make([]llm.Block, len(uses))
	for i, tu := range uses {
		results[i] = llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: reason, IsError: true}
	}
	if err := s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: results}); err != nil {
		s.emit(Event{Kind: EventError, Text: "storing message: " + err.Error()})
		return err
	}
	return nil
}

// callTool runs one tool call through validation and policy, and returns its result.
func (s *session) callTool(ctx context.Context, env *tools.Env, rt *turnSetup, tu llm.Block) llm.Block {
	m := s.m
	fail := func(msg string) llm.Block {
		s.emit(Event{Kind: EventToolResult, CallID: tu.ID, Tool: tu.Name, Text: msg, IsError: true})
		return llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: msg, IsError: true}
	}
	if ctx.Err() != nil {
		return llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: "not run: cancelled", IsError: true}
	}
	tool, ok := rt.tools.Get(tu.Name)
	if !ok {
		s.emit(Event{Kind: EventToolCall, CallID: tu.ID, Tool: tu.Name, Input: tu.Input, Decision: policy.Deny})
		return fail(fmt.Sprintf("unknown tool %q", tu.Name))
	}
	if err := tool.Validate(tu.Input); err != nil {
		s.emit(Event{Kind: EventToolCall, CallID: tu.ID, Tool: tu.Name, Input: validJSON(tu.Input), Decision: policy.Deny})
		return fail(err.Error() + "; call the tool again with valid arguments")
	}

	decision, reason := policy.Narrowed(m.cfg.Policy, rt.policy, tool)
	s.mu.Lock()
	if decision == policy.Ask && s.grants[tool.Name] {
		decision, reason = policy.Allow, "approved for this session"
	}
	s.mu.Unlock()
	s.emit(Event{Kind: EventToolCall, CallID: tu.ID, Tool: tu.Name, Input: tu.Input, Decision: decision, Text: reason})

	if decision == policy.Ask {
		ch := make(chan approval, 1)
		s.mu.Lock()
		s.pending[tu.ID] = ch
		s.mu.Unlock()
		s.setStatus(StatusWaiting)
		var a approval
		select {
		case a = <-ch:
		case <-ctx.Done():
			s.mu.Lock()
			delete(s.pending, tu.ID)
			s.mu.Unlock()
			return llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: "not run: cancelled", IsError: true}
		}
		s.setStatus(StatusRunning)
		if a.approve {
			decision = policy.Allow
			if a.always {
				s.mu.Lock()
				s.grants[tool.Name] = true
				s.mu.Unlock()
			}
		} else {
			decision = policy.Deny
		}
		s.emit(Event{Kind: EventApproval, CallID: tu.ID, Tool: tu.Name, Decision: decision})
	}

	m.audit(s.info, tu, decision)
	if decision == policy.Deny {
		return fail("the user denied this call; ask them how to proceed or try something else")
	}
	out, err := tool.Run(ctx, env, tu.Input)
	if err != nil {
		if out != "" {
			return fail(out + "\n" + err.Error())
		}
		return fail(err.Error())
	}
	s.emit(Event{Kind: EventToolResult, CallID: tu.ID, Tool: tu.Name, Text: out})
	return llm.Block{Type: llm.BlockToolResult, ToolUseID: tu.ID, Text: out}
}

func validJSON(b json.RawMessage) json.RawMessage {
	if json.Valid(b) {
		return b
	}
	s, _ := json.Marshal(string(b))
	return s
}

// audit records a tool call in the knowledge base, where every node can see it.
func (m *Manager) audit(in Info, tu llm.Block, d policy.Decision) {
	if m.cfg.KB == nil {
		return
	}
	input := string(tu.Input)
	if len(input) > 512 {
		input = input[:512] + "…"
	}
	rec := map[string]any{
		"session":  in.ID,
		"tool":     tu.Name,
		"input":    input,
		"decision": d,
	}
	if in.Specialist != "" {
		rec["specialist"] = in.Specialist
	}
	if in.Origin != "" {
		rec["requested_by"] = in.Origin
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if _, err := m.cfg.KB.Append(context.Background(), AuditKind, payload); err != nil {
		m.log.Warn("recording tool call", "err", err)
		return
	}
	if m.cfg.OnAppend != nil {
		m.cfg.OnAppend()
	}
}
