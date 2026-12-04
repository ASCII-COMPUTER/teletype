package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// Delegation: a session hands work to a specialist with the delegate tool. The work
// runs as a child session, here or on a node that can run the specialist, in one of two
// forms: a task (the specialist runs its own model loop) or a direct tool call (no
// model). Either way the child runs with the requester's permissions, its events are
// mirrored into the parent session, and its approvals are answered through the parent.

// MaxDelegationDepth caps chains of delegation (A delegates to B, which delegates to C).
const MaxDelegationDepth = 3

var (
	// ErrTooDeep is returned for delegations past MaxDelegationDepth.
	ErrTooDeep = fmt.Errorf("delegation is limited to %d levels", MaxDelegationDepth)
	// ErrUnreachable is what Remote returns when a node can't be reached.
	ErrUnreachable = errors.New("node unreachable")
)

// Delegation describes who delegated a session and with what permissions. Its rules
// and tool list only narrow what the running node's own policy allows.
type Delegation struct {
	ParentSession string `json:"parent_session"`
	// ParentNode is the ID of the node running the parent session.
	ParentNode string `json:"parent_node,omitempty"`
	// ParentSpecialist is the parent's specialist ("" for the general agent).
	ParentSpecialist string `json:"parent_specialist,omitempty"`
	// Depth is 1 for a session delegated by a top-level session.
	Depth int `json:"depth"`
	// Rules are the requester's ask and deny rules.
	Rules policy.Rules `json:"rules,omitzero"`
	// Tools are the tool names the requester may use (empty: all).
	Tools []string `json:"tools,omitempty"`
}

// Remote starts and follows sessions on other nodes.
type Remote interface {
	// Online reports whether a node is currently reachable, to try it first.
	Online(node identity.NodeID) bool
	// Start starts a session; an unreachable node gives an error wrapping ErrUnreachable.
	Start(ctx context.Context, node identity.NodeID, o StartOptions) (Info, error)
	// Watch streams a session's events after afterSeq until ctx ends or the connection
	// drops (the channel is closed).
	Watch(ctx context.Context, node identity.NodeID, id string, afterSeq int64) (<-chan Update, error)
	Respond(ctx context.Context, node identity.NodeID, id, callID string, approve, always bool) error
	Cancel(ctx context.Context, node identity.NodeID, id string) error
}

// relay forwards an approval to a delegated session.
type relay struct {
	callID  string // the call's ID in the delegated session
	respond func(callID string, approve, always bool) error
}

// child is a delegated session, local or remote.
type child struct {
	id   string
	node string // name of the node running it
	// watch streams its events after a sequence number.
	watch   func(ctx context.Context, after int64) (<-chan Update, error)
	respond func(callID string, approve, always bool) error
	cancel  func()
}

func (m *Manager) localChild(id string) *child {
	return &child{
		id:   id,
		node: nodeLabel(m.cfg.Self),
		watch: func(ctx context.Context, after int64) (<-chan Update, error) {
			_, ch, err := m.Watch(ctx, id, after)
			return ch, err
		},
		respond: func(callID string, approve, always bool) error { return m.Respond(id, callID, approve, always) },
		cancel:  func() { _ = m.Cancel(id) },
	}
}

func (m *Manager) remoteChild(n specialist.Node, id string) *child {
	r := m.cfg.Remote
	return &child{
		id:   id,
		node: nodeLabel(n),
		watch: func(ctx context.Context, after int64) (<-chan Update, error) {
			return r.Watch(ctx, n.ID, id, after)
		},
		respond: func(callID string, approve, always bool) error {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			return r.Respond(ctx, n.ID, id, callID, approve, always)
		},
		cancel: func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = r.Cancel(ctx, n.ID, id)
		},
	}
}

// startChild starts a delegated session here if the specialist runs here, otherwise on
// a node that can run it (reachable nodes first).
func (m *Manager) startChild(ctx context.Context, o StartOptions) (*child, error) {
	in, err := m.Start(ctx, o)
	if err == nil {
		return m.localChild(in.ID), nil
	}
	var pe *PlacementError
	if in.ID != "" || !errors.As(err, &pe) || m.cfg.Remote == nil || len(pe.Candidates) == 0 {
		return nil, err
	}
	cands := slices.Clone(pe.Candidates)
	sort.SliceStable(cands, func(i, j int) bool {
		return m.cfg.Remote.Online(cands[i].ID) && !m.cfg.Remote.Online(cands[j].ID)
	})
	o.Origin = "" // the other node takes it from the peer link
	var tried []string
	for _, n := range cands {
		rin, err := m.cfg.Remote.Start(ctx, n.ID, o)
		if err == nil {
			return m.remoteChild(n, rin.ID), nil
		}
		if !errors.Is(err, ErrUnreachable) {
			return nil, fmt.Errorf("%s: %w", nodeLabel(n), err) // the node answered: report its error
		}
		tried = append(tried, nodeLabel(n))
	}
	return nil, fmt.Errorf("@%s can't run on this node (%s), and no node that can is reachable: %s", pe.Specialist, pe.Reason, strings.Join(tried, ", "))
}

// delegate runs the delegate tool for a call. approved means the user approved this
// exact call, which then counts as approval of a direct tool call it makes.
func (s *session) delegate(ctx context.Context, rt *turnSetup, tu llm.Block, approved bool) (string, bool) {
	m := s.m
	in, err := tools.ParseDelegate(tu.Input)
	if err != nil {
		return err.Error(), true
	}
	to := strings.TrimPrefix(strings.TrimSpace(in.To), "@")
	if strings.EqualFold(to, tools.BoardTarget) {
		return s.postBoard(ctx, in.Task)
	}
	if to == s.info.Specialist {
		return fmt.Sprintf("you are @%s; do this yourself", to), true
	}
	depth := 1
	if d := s.info.Delegation; d != nil {
		depth = d.Depth + 1
	}
	if depth > MaxDelegationDepth {
		return ErrTooDeep.Error() + "; do this yourself or ask the user", true
	}
	o := StartOptions{
		Specialist: to,
		Text:       in.Task,
		Tool:       in.Tool,
		Input:      in.Input,
		// A local child is on behalf of whoever started this session.
		Origin:   s.info.Origin,
		Approved: approved && in.Tool != "",
		Delegation: &Delegation{
			ParentSession:    s.info.ID,
			ParentNode:       m.cfg.Self.ID.String(),
			ParentSpecialist: s.info.Specialist,
			Depth:            depth,
			Rules: policy.Rules{
				Ask:  append(slices.Clone(m.cfg.Policy.Ask), rt.policy.Ask...),
				Deny: append(slices.Clone(m.cfg.Policy.Deny), rt.policy.Deny...),
			},
			Tools: rt.permitted.Names(),
		},
	}
	c, err := m.startChild(ctx, o)
	if err != nil {
		return fmt.Sprintf("couldn't delegate to @%s: %v", to, err), true
	}
	via := &Via{Session: c.id, Specialist: to, Node: c.node}
	kind := "task"
	if in.Tool != "" {
		kind = "tool"
	}
	s.emit(Event{Kind: EventDelegation, CallID: tu.ID, Tool: to, Text: kind, Via: via})
	return s.follow(ctx, c, via, in.Tool != "")
}

// follow mirrors a delegated session's events until it finishes, and returns its
// answer (or, for a direct tool call, the tool's result).
func (s *session) follow(ctx context.Context, c *child, via *Via, direct bool) (string, bool) {
	defer s.dropRelays(c.id)
	var last int64
	var answer, result string
	resultErr := direct // a direct call that never produced a result failed
	failures := 0
	for {
		wctx, stop := context.WithCancel(ctx)
		ch, err := c.watch(wctx, last)
		if err == nil {
			for u := range ch {
				ev := u.Event
				if ev == nil || ev.Seq == 0 || ev.Seq <= last {
					continue
				}
				last, failures = ev.Seq, 0
				switch ev.Kind {
				case EventDone:
					stop()
					switch {
					case ev.Text == "cancelled":
						return fmt.Sprintf("@%s's session was cancelled", via.Specialist), true
					case direct:
						if result == "" {
							result = "(no output)"
						}
						return result, resultErr
					case strings.TrimSpace(answer) == "":
						return fmt.Sprintf("@%s finished without an answer", via.Specialist), false
					}
					return answer, false
				case EventError:
					stop()
					return fmt.Sprintf("@%s failed: %s", via.Specialist, ev.Text), true
				case EventAssistant:
					answer = ev.Text
				case EventToolResult:
					result, resultErr = ev.Text, ev.IsError
				}
				if ev.Kind != EventUser {
					s.mirror(c, via, *ev)
				}
			}
		}
		stop()
		if ctx.Err() != nil {
			c.cancel()
			return fmt.Sprintf("cancelled; @%s's session was stopped", via.Specialist), true
		}
		if failures++; failures > 60 {
			return fmt.Sprintf("lost contact with %s; @%s may still be working in session %s there", via.Node, via.Specialist, c.id), true
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// mirror records a delegated session's event in this one. Approvals it waits for are
// answered here, by the mirrored call ID.
func (s *session) mirror(c *child, via *Via, ev Event) {
	out := ev
	out.Seq = 0
	if out.CallID != "" {
		out.CallID = c.id + "/" + ev.CallID
	}
	if out.Via == nil {
		out.Via = via // events from further down the chain keep their own
	}
	switch {
	case ev.Kind == EventToolCall && ev.Decision == policy.Ask:
		s.mu.Lock()
		s.relays[out.CallID] = relay{callID: ev.CallID, respond: c.respond}
		s.mu.Unlock()
		s.emit(out)
		s.setStatus(StatusWaiting)
	case ev.Kind == EventApproval:
		s.mu.Lock()
		delete(s.relays, out.CallID)
		waiting := len(s.relays) > 0 || len(s.pending) > 0
		s.mu.Unlock()
		s.emit(out)
		if !waiting {
			s.setStatus(StatusRunning)
		}
	default:
		if ev.Kind == EventToolResult && !ev.IsError && s.m.changes(ev.Tool) {
			s.mu.Lock()
			s.changed = true // delegated work counts as this turn's
			s.mu.Unlock()
		}
		s.emit(out)
	}
}

// dropRelays forgets a finished delegated session's pending approvals.
func (s *session) dropRelays(childID string) {
	s.mu.Lock()
	dropped := false
	for id := range s.relays {
		if strings.HasPrefix(id, childID+"/") {
			delete(s.relays, id)
			dropped = true
		}
	}
	waiting := len(s.relays) > 0 || len(s.pending) > 0
	s.mu.Unlock()
	if dropped && !waiting {
		s.setStatus(StatusRunning)
	}
}

// call runs one tool call in a session without a model: a delegated direct call.
func (m *Manager) call(ctx context.Context, id, tool string, input json.RawMessage, approved bool) error {
	s, err := m.load(id)
	if err != nil {
		return err
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	turnCtx, cancel, err := s.claim()
	if err != nil {
		return err
	}
	s.titleFrom(ctx, "call "+tool)
	s.emit(Event{Kind: EventUser, Text: fmt.Sprintf("Direct call: %s %s", tool, input)})
	s.launch(turnCtx, cancel, func(ctx context.Context) {
		rt, err := s.prepare(ctx)
		if err != nil {
			s.emit(Event{Kind: EventError, Text: err.Error()})
			return
		}
		rt.preapproved = approved
		s.callTool(ctx, s.env(), rt, llm.Block{Type: llm.BlockToolUse, ID: "call", Name: tool, Input: input})
		stop := "tool_call"
		if ctx.Err() != nil {
			stop = "cancelled"
		}
		s.emit(Event{Kind: EventDone, Text: stop})
	})
	return nil
}
