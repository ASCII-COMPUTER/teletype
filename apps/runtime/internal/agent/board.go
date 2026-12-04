package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/board"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// ErrNoRouter means no router model is configured.
var ErrNoRouter = errors.New("no router model is configured")

// AskRouter asks the router model once, with a short answer expected.
func (m *Manager) AskRouter(ctx context.Context, system, prompt string) (string, error) {
	if m.cfg.RouterModel == "" {
		return "", ErrNoRouter
	}
	provider, model, err := m.cfg.Providers.Resolve(m.cfg.RouterModel)
	if err != nil {
		return "", fmt.Errorf("router model: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := provider.Stream(ctx, llm.Request{
		Model:     model,
		System:    system,
		Messages:  []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: prompt}}}},
		MaxTokens: 1024,
		Effort:    "low",
	}, nil)
	if err != nil {
		return "", err
	}
	return res.Message.Text(), nil
}

// BoardCandidates lists who could take a board post: the general agent on each of the
// network's nodes, and each specialist on every node that can run it.
func (m *Manager) BoardCandidates(ctx context.Context) ([]board.Candidate, error) {
	var defs []specialist.Def
	if m.cfg.KB != nil {
		var err error
		if defs, err = specialist.List(ctx, m.cfg.KB); err != nil {
			return nil, err
		}
	}
	var out []board.Candidate
	for _, n := range m.members(ctx) {
		here := n.ID == m.cfg.Self.ID
		out = append(out, board.Candidate{Node: n.ID.String(), NodeName: nodeLabel(n), Here: here})
		for _, d := range defs {
			if ok, _ := d.RunsOn(n); ok {
				out = append(out, board.Candidate{
					Specialist:  d.ID,
					Description: cmp.Or(d.Description, d.DisplayName()),
					Node:        n.ID.String(),
					NodeName:    nodeLabel(n),
					Here:        here,
				})
			}
		}
	}
	return out, nil
}

// Active counts this node's sessions with a turn in progress (working, or waiting on
// an approval).
func (m *Manager) Active() int {
	m.mu.Lock()
	list := make([]*session, 0, len(m.live))
	for _, s := range m.live {
		list = append(list, s)
	}
	m.mu.Unlock()
	n := 0
	for _, s := range list {
		s.mu.Lock()
		if s.info.Status == StatusRunning || s.info.Status == StatusWaiting {
			n++
		}
		s.mu.Unlock()
	}
	return n
}

// BoardPost is work an agent posts to the board.
type BoardPost struct {
	Text string
	// From says who posted it: "@ops on server", "agent on laptop".
	From string
	// Session is the posting session.
	Session string
}

// postBoard runs the delegate tool's board form: the task becomes a new thread on the
// board, which the best free agent picks up. The result goes to the user's inbox, not
// back to this session.
func (s *session) postBoard(ctx context.Context, task string) (string, bool) {
	m := s.m
	if m.cfg.PostBoard == nil {
		return "this node has no board to post to", true
	}
	from := "agent"
	if s.info.Specialist != "" {
		from = "@" + s.info.Specialist
	}
	from += " on " + nodeLabel(m.cfg.Self)
	id, err := m.cfg.PostBoard(ctx, BoardPost{Text: task, From: from, Session: s.info.ID})
	if err != nil {
		return "couldn't post to the board: " + err.Error(), true
	}
	return fmt.Sprintf("Posted to the board as thread %s. The best free agent will pick it up; its reply goes to the user's inbox, not back to you.", id[:min(8, len(id))]), false
}
