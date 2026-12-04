package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// PlacementError means a specialist can't run on this node.
type PlacementError struct {
	Specialist string
	Reason     string
	// RunsOn names the nodes that could run it.
	RunsOn []string
	// Candidates are the other nodes that could run it, for forwarding the session.
	Candidates []specialist.Node
}

func (e *PlacementError) Error() string {
	msg := fmt.Sprintf("@%s can't run on this node (%s)", e.Specialist, e.Reason)
	if len(e.RunsOn) > 0 {
		msg += "; it can run on " + strings.Join(e.RunsOn, ", ")
	}
	return msg
}

// ErrUnknownSpecialist is returned when a session names a specialist that doesn't exist.
var ErrUnknownSpecialist = specialist.ErrNotFound

// SpecialistView is a specialist with where it can run.
type SpecialistView struct {
	specialist.Def
	// RunsHere is whether this node can run it; Reason says why not.
	RunsHere bool
	Reason   string
	// RunsOn names the network's nodes that can run it.
	RunsOn []string
}

func (m *Manager) members(ctx context.Context) []specialist.Node {
	if m.cfg.Members != nil {
		if nodes, err := m.cfg.Members(ctx); err == nil && len(nodes) > 0 {
			return nodes
		}
	}
	return []specialist.Node{m.cfg.Self}
}

func nodeLabel(n specialist.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID.Short()
}

func (m *Manager) view(d specialist.Def, nodes []specialist.Node) SpecialistView {
	v := SpecialistView{Def: d}
	v.RunsHere, v.Reason = d.RunsOn(m.cfg.Self)
	for _, n := range nodes {
		if ok, _ := d.RunsOn(n); ok {
			v.RunsOn = append(v.RunsOn, nodeLabel(n))
		}
	}
	return v
}

// Specialists lists the network's specialists and where each can run.
func (m *Manager) Specialists(ctx context.Context) ([]SpecialistView, error) {
	if m.cfg.KB == nil {
		return nil, nil
	}
	defs, err := specialist.List(ctx, m.cfg.KB)
	if err != nil {
		return nil, err
	}
	nodes := m.members(ctx)
	out := make([]SpecialistView, len(defs))
	for i, d := range defs {
		out[i] = m.view(d, nodes)
	}
	return out, nil
}

// PutSpecialist creates or replaces a specialist definition.
func (m *Manager) PutSpecialist(ctx context.Context, s specialist.Spec) (SpecialistView, error) {
	if m.cfg.KB == nil {
		return SpecialistView{}, errors.New("no knowledge base")
	}
	if s.Model != "" && !isHarnessModel(s.Model) {
		// Other nodes may have providers this one doesn't, so only the format is checked.
		if _, _, err := m.cfg.Providers.Resolve(s.Model); err != nil && !errors.Is(err, llm.ErrUnknownProvider) {
			return SpecialistView{}, err
		}
	}
	d, err := specialist.Put(ctx, m.cfg.KB, s)
	if err != nil {
		return SpecialistView{}, err
	}
	m.notify()
	return m.view(*d, m.members(ctx)), nil
}

// DeleteSpecialist removes a specialist. Its sessions stay readable but can't run.
func (m *Manager) DeleteSpecialist(ctx context.Context, id string) error {
	if m.cfg.KB == nil {
		return ErrUnknownSpecialist
	}
	if err := specialist.Delete(ctx, m.cfg.KB, id); err != nil {
		return err
	}
	m.notify()
	return nil
}

// Memories returns a specialist's memory notes ("" for the general agent).
func (m *Manager) Memories(ctx context.Context, id string, limit int) ([]specialist.Memory, error) {
	if m.cfg.KB == nil {
		return nil, nil
	}
	return specialist.Memories(ctx, m.cfg.KB, id, limit)
}

func (m *Manager) notify() {
	if m.cfg.OnAppend != nil {
		m.cfg.OnAppend()
	}
}

// placeHere returns the specialist if this node can run it.
func (m *Manager) placeHere(ctx context.Context, id string) (specialist.Def, error) {
	if m.cfg.KB == nil {
		return specialist.Def{}, fmt.Errorf("%w: @%s", ErrUnknownSpecialist, id)
	}
	d, ok, err := specialist.Get(ctx, m.cfg.KB, id)
	if err != nil {
		return d, err
	}
	if !ok {
		return d, fmt.Errorf("%w: @%s", ErrUnknownSpecialist, id)
	}
	if ok, reason := d.RunsOn(m.cfg.Self); !ok {
		nodes := m.members(ctx)
		pe := &PlacementError{Specialist: id, Reason: reason, RunsOn: m.view(d, nodes).RunsOn}
		for _, n := range nodes {
			if ok, _ := d.RunsOn(n); ok && n.ID != m.cfg.Self.ID {
				pe.Candidates = append(pe.Candidates, n)
			}
		}
		return d, pe
	}
	return d, nil
}

// StartOptions start a session from its first message.
type StartOptions struct {
	Text    string
	Model   string
	WorkDir string
	// Origin is the node starting the session, if it isn't this one. Such sessions are
	// only routed to specialists that run here.
	Origin string
	// Specialist runs the session as that specialist, sending Text as is (no
	// @mention or routing).
	Specialist string
	// Tool makes the session one direct tool call (with Input) instead of a message.
	Tool  string
	Input json.RawMessage
	// Delegation is set when another session delegates this one.
	Delegation *Delegation
	// Approved means the requesting user already approved this exact tool call.
	Approved bool
	// Thread is the inbox thread the session works on.
	Thread string
}

// Start creates a session for a first message and sends it. "@id ..." runs it as that
// specialist; otherwise the router model (if configured) may pick one. A bare "@id"
// creates the session without sending anything.
func (m *Manager) Start(ctx context.Context, o StartOptions) (Info, error) {
	id, rest := o.Specialist, strings.TrimSpace(o.Text)
	if id == "" {
		var mentioned bool
		id, rest, mentioned = specialist.ParseMention(o.Text)
		if !mentioned && o.Tool == "" {
			if rest == "" {
				return Info{}, ErrEmpty
			}
			id = m.route(ctx, rest, o.Origin != "")
		}
	}
	in, err := m.Create(ctx, CreateOptions{Model: o.Model, WorkDir: o.WorkDir, Specialist: id, Origin: o.Origin, Delegation: o.Delegation, Thread: o.Thread})
	if err != nil {
		return Info{}, err
	}
	switch {
	case o.Tool != "":
		err = m.call(ctx, in.ID, o.Tool, o.Input, o.Approved)
	case rest != "":
		err = m.Send(ctx, in.ID, rest)
	default:
		return in, nil
	}
	if err != nil {
		return in, err
	}
	s, err := m.load(in.ID)
	if err != nil {
		return in, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info, nil
}

const routerPrompt = `You route a person's request to one of their specialists (AI agents with different jobs). Reply with only the id of the specialist that clearly fits the request best, or "none" if none clearly fits. No other words.`

// route asks the router model which specialist should handle text. It returns "" for
// the general agent, including when routing isn't configured or fails.
func (m *Manager) route(ctx context.Context, text string, hereOnly bool) string {
	if m.cfg.RouterModel == "" || m.cfg.KB == nil {
		return ""
	}
	defs, err := specialist.List(ctx, m.cfg.KB)
	if err != nil {
		return ""
	}
	var b strings.Builder
	var ids []string
	nodes := m.members(ctx)
	for _, d := range defs {
		if v := m.view(d, nodes); !v.RunsHere && (hereOnly || len(v.RunsOn) == 0) {
			continue
		}
		ids = append(ids, d.ID)
		desc := d.Description
		if desc == "" {
			desc = d.DisplayName()
		}
		fmt.Fprintf(&b, "- %s: %s\n", d.ID, strings.ReplaceAll(desc, "\n", " "))
	}
	if len(ids) == 0 {
		return ""
	}
	provider, model, err := m.cfg.Providers.Resolve(m.cfg.RouterModel)
	if err != nil {
		m.log.Warn("router model", "err", err)
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := provider.Stream(ctx, llm.Request{
		Model:  model,
		System: routerPrompt,
		Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText,
			Text: "Specialists:\n" + b.String() + "\nRequest:\n" + text}}}},
		MaxTokens: 1024,
		Effort:    "low",
	}, nil)
	if err != nil {
		m.log.Warn("routing a new session", "err", err)
		return ""
	}
	answer := strings.ToLower(strings.Trim(strings.TrimSpace(res.Message.Text()), "@`'\".,:; \n"))
	if f := strings.Fields(answer); len(f) > 0 {
		answer = strings.Trim(f[0], "@`'\".,:;")
	}
	if slices.Contains(ids, answer) {
		return answer
	}
	return ""
}

// turnSetup is what a turn runs with: the prompt, tools and extra policy, resolved
// from the session's specialist at the start of each turn.
type turnSetup struct {
	system string
	tools  *tools.Set
	policy policy.Rules
	// preapproved: the user approved this turn's direct tool call before it started.
	preapproved bool
	// spec is the session's specialist (nil for the general agent); team lists the
	// specialists it can delegate to.
	spec *specialist.Spec
	team string
	// permitted is every tool the session may use. It's tools, unless a caller narrows
	// what it offers (the bridge offers some); delegation passes it on.
	permitted *tools.Set
}

func (s *session) prepare(ctx context.Context) (*turnSetup, error) {
	m := s.m
	rt := &turnSetup{tools: m.cfg.Tools}
	var spec *specialist.Spec
	if id := s.info.Specialist; id != "" {
		d, err := m.placeHere(ctx, id)
		if err != nil {
			return nil, err
		}
		spec = &d.Spec
		if len(spec.Tools) > 0 {
			// Memory is part of being a specialist, so it's always available.
			rt.tools = m.cfg.Tools.Filter(append(slices.Clone(spec.Tools), "memory_save"))
		}
		rt.policy = spec.Policy
	}
	// These rules all only narrow the node's policy, so they combine by concatenation.
	if s.info.Origin != "" {
		rt.policy = concatRules(rt.policy, m.cfg.RemotePolicy)
	}
	if d := s.info.Delegation; d != nil {
		// A delegated session runs with the requester's permissions.
		rt.policy = concatRules(rt.policy, d.Rules)
		if len(d.Tools) > 0 {
			rt.tools = rt.tools.Filter(d.Tools)
		}
		if d.Depth >= MaxDelegationDepth {
			rt.tools = rt.tools.Without(tools.DelegateName)
		}
	}
	var team string
	if _, ok := rt.tools.Get(tools.DelegateName); ok {
		var err error
		if team, err = m.team(ctx, s.info.Specialist); err != nil {
			return nil, err
		}
		if team == "" {
			rt.tools = rt.tools.Without(tools.DelegateName) // nobody to delegate to
		}
	}
	s.mu.Lock()
	loaded, mem, books := s.memoryLoaded, s.memory, s.runbooks
	s.mu.Unlock()
	if !loaded {
		var err error
		if mem, err = m.memoryBlock(ctx, s.info.Specialist); err != nil {
			return nil, err
		}
		if books, err = m.runbookIndex(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.memory, s.runbooks, s.memoryLoaded = mem, books, true
		s.mu.Unlock()
	}
	rt.spec, rt.team, rt.permitted = spec, team, rt.tools
	rt.system = m.systemPrompt(s.info, spec, mem, team, books)
	return rt, nil
}

func concatRules(a, b policy.Rules) policy.Rules {
	return policy.Rules{
		Allow: append(slices.Clone(a.Allow), b.Allow...),
		Ask:   append(slices.Clone(a.Ask), b.Ask...),
		Deny:  append(slices.Clone(a.Deny), b.Deny...),
	}
}

// team lists the specialists a session can delegate to (all but its own), for the
// system prompt.
func (m *Manager) team(ctx context.Context, self string) (string, error) {
	list, err := m.Specialists(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, v := range list {
		if v.ID == self || len(v.RunsOn) == 0 {
			continue
		}
		desc := strings.ReplaceAll(strings.TrimSpace(v.Description), "\n", " ")
		if desc == "" {
			desc = v.DisplayName()
		}
		fmt.Fprintf(&b, "- @%s: %s (runs on %s)\n", v.ID, desc, strings.Join(v.RunsOn, ", "))
	}
	return b.String(), nil
}

const (
	memoryNotes = 30
	memoryChars = 8000
)

// memoryBlock renders a specialist's recent memory for the system prompt.
func (m *Manager) memoryBlock(ctx context.Context, id string) (string, error) {
	mems, err := m.Memories(ctx, id, memoryNotes)
	if err != nil || len(mems) == 0 {
		return "", err
	}
	var b strings.Builder
	for _, mem := range mems {
		text := strings.ReplaceAll(strings.TrimSpace(mem.Text), "</memory>", "</ memory>")
		line := fmt.Sprintf("- (%s) %s\n", mem.Time.UTC().Format("2006-01-02"), strings.ReplaceAll(text, "\n", "\n  "))
		if b.Len()+len(line) > memoryChars {
			break
		}
		b.WriteString(line)
	}
	return b.String(), nil
}
