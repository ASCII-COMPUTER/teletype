package api

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/board"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
)

// The board: threads posted with no addressee. The node a post was made on dispatches
// it, so two nodes never race to claim it: it ranks every agent that could take the
// post (and asks the router model, if one is configured), then starts the work on the
// best one with room. A node with max_running_sessions turns in progress refuses board
// work, so a post nobody has room for waits and is tried again. If the posting node is
// offline, the online node with the lowest ID takes its posts over after a minute.

const (
	dispatchEvery = 10 * time.Second
	takeoverAfter = time.Minute
	// rerankAfter is how long a waiting post keeps its ranking (and router answer).
	rerankAfter = 5 * time.Minute
	// maxTries caps the candidates tried per post per pass.
	maxTries = 8
)

type boardState struct {
	once sync.Once
	kick chan struct{}
	// run serializes passes.
	run sync.Mutex

	mu sync.Mutex
	// waiting says why a post this node dispatches is still on the board.
	waiting map[string]string
	// orders caches each waiting post's ranking.
	orders map[string]rankedAt
}

type rankedAt struct {
	picks []board.Pick
	at    time.Time
}

func (s *ThreadService) bs() *boardState {
	s.board.once.Do(func() {
		s.board.kick = make(chan struct{}, 1)
		s.board.waiting = map[string]string{}
		s.board.orders = map[string]rankedAt{}
	})
	return &s.board
}

func (s *ThreadService) log() *slog.Logger { return cmp.Or(s.Log, slog.Default()) }

// Kick asks the dispatcher to look at the board now.
func (s *ThreadService) Kick() {
	select {
	case s.bs().kick <- struct{}{}:
	default:
	}
}

// RunBoard dispatches board posts until ctx ends: on a kick, and every few seconds
// (so posts waiting for room are picked up as sessions finish).
func (s *ThreadService) RunBoard(ctx context.Context) {
	tick := time.NewTicker(dispatchEvery)
	defer tick.Stop()
	for {
		s.DispatchBoard(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.bs().kick:
		}
	}
}

// DispatchBoard makes one pass over the board: every post this node dispatches gets
// an agent, if one has room.
func (s *ThreadService) DispatchBoard(ctx context.Context) {
	b := s.bs()
	b.run.Lock()
	defer b.run.Unlock()
	all, err := thread.Load(ctx, s.KB)
	if err != nil {
		s.log().Warn("loading the board", "err", err)
		return
	}
	var posts []*thread.Thread
	for _, t := range all {
		if t.OnBoard() && !t.Done() && s.dispatches(ctx, t) {
			posts = append(posts, t)
		}
	}
	b.mu.Lock()
	for id := range b.waiting {
		if !slices.ContainsFunc(posts, func(t *thread.Thread) bool { return t.ID == id }) {
			delete(b.waiting, id)
			delete(b.orders, id)
		}
	}
	b.mu.Unlock()
	if len(posts) == 0 {
		return
	}
	cands, err := s.candidates(ctx)
	if err != nil {
		s.log().Warn("listing board candidates", "err", err)
		return
	}
	books, _ := runbook.List(ctx, s.KB, "")
	// Oldest first: they've waited longest.
	slices.SortFunc(posts, func(a, b *thread.Thread) int { return cmp.Compare(a.HLC, b.HLC) })
	for _, t := range posts {
		if ctx.Err() != nil {
			return
		}
		s.dispatch(ctx, t, cands, board.Signals{Past: all, Runbooks: books})
	}
}

// dispatches reports whether this node dispatches a post: its own, or, when the node
// that posted it has been offline past takeoverAfter, if this is the lowest-ID online
// node.
func (s *ThreadService) dispatches(ctx context.Context, t *thread.Thread) bool {
	self := s.Agents.Self
	if t.Author == self {
		return true
	}
	peers := s.Agents.Peers
	if peers == nil || peers.PeerStatus(t.Author).Online || time.Since(t.Created()) < takeoverAfter {
		return false
	}
	mem, err := peers.Membership(ctx)
	if err != nil {
		return false
	}
	for _, p := range mem.Sorted() {
		if p.ID != self && p.ID != t.Author && p.ID.String() < self.String() && peers.PeerStatus(p.ID).Online {
			return false
		}
	}
	return true
}

// candidates lists who could take a post now: agents on this node and online peers.
func (s *ThreadService) candidates(ctx context.Context) ([]board.Candidate, error) {
	all, err := s.Agents.Agents.BoardCandidates(ctx)
	if err != nil {
		return nil, err
	}
	self := s.Agents.Self.String()
	return slices.DeleteFunc(all, func(c board.Candidate) bool {
		if c.Node == self {
			return false
		}
		id, err := identity.ParseNodeID(c.Node)
		return err != nil || s.Agents.Peers == nil || !s.Agents.Peers.PeerStatus(id).Online
	}), nil
}

// order ranks the candidates for a post, best first, reusing a recent ranking.
func (s *ThreadService) order(ctx context.Context, t *thread.Thread, post string, cands []board.Candidate, sig board.Signals) []board.Pick {
	b := s.bs()
	b.mu.Lock()
	cached, ok := b.orders[t.ID]
	b.mu.Unlock()
	if ok && time.Since(cached.at) < rerankAfter {
		return cached.picks
	}
	sig.Past = slices.DeleteFunc(slices.Clone(sig.Past), func(p *thread.Thread) bool { return p.ID == t.ID })
	picks := board.Rank(post, cands, sig)
	if len(picks) > 1 {
		answer, err := s.Agents.Agents.AskRouter(ctx, board.RouterSystem, board.RouterPrompt(post, picks))
		switch {
		case err == nil:
			picks = board.Order(board.ParseRouter(answer, picks), picks)
		case !errors.Is(err, agent.ErrNoRouter):
			s.log().Warn("asking the router model about a board post", "thread", t.ID, "err", err)
		}
	}
	b.mu.Lock()
	b.orders[t.ID] = rankedAt{picks: picks, at: time.Now()}
	b.mu.Unlock()
	return picks
}

// boardPrompt is the first message of the session that picks a post up.
func boardPrompt(t *thread.Thread) string {
	text := t.Text()
	if t.Session != "" {
		return "Another of the user's agents (" + t.From + ") posted this work to the user's board, and you were picked to do it. Your reply goes to the user.\n\n" + text
	}
	return text
}

// dispatch tries a post's candidates, best first, until one has room.
func (s *ThreadService) dispatch(ctx context.Context, t *thread.Thread, cands []board.Candidate, sig board.Signals) {
	b := s.bs()
	wait := func(why string) {
		b.mu.Lock()
		b.waiting[t.ID] = why
		b.mu.Unlock()
	}
	if len(cands) == 0 {
		wait("No agent is online.")
		return
	}
	prompt := boardPrompt(t)
	picks := s.order(ctx, t, t.Subject+"\n"+t.Text(), cands, sig)
	self := s.Agents.Self.String()
	full := 0
	for _, p := range picks[:min(len(picks), maxTries)] {
		if ctx.Err() != nil {
			return
		}
		workdir := ""
		if p.Node == self && t.Author == s.Agents.Self {
			workdir = t.WorkDir // a path on the node it was posted on
		}
		to := thread.To{Specialist: p.Specialist, Node: p.Node, NodeName: p.NodeName}
		sess, err := s.start(ctx, t.ID, prompt, to, workdir, t.Model, true)
		if err != nil {
			if connect.CodeOf(err) == connect.CodeResourceExhausted {
				full++
			} else {
				s.log().Info("board pick didn't start", "thread", t.ID, "agent", p.Label(), "err", err)
			}
			continue
		}
		if err := s.assign(ctx, t.ID, thread.ByBoard, p.Reason, sess, nil); err != nil {
			s.log().Warn("recording a board pick", "thread", t.ID, "err", err)
		}
		b.mu.Lock()
		delete(b.waiting, t.ID)
		delete(b.orders, t.ID)
		b.mu.Unlock()
		return
	}
	if full > 0 {
		wait("Waiting for a free agent: the ones that fit are busy.")
	} else {
		wait("Waiting for an agent: none could start it yet.")
	}
}

// boardLine is the list line of a post nobody has picked up.
func (s *ThreadService) boardLine(t *thread.Thread) string {
	b := s.bs()
	b.mu.Lock()
	why := b.waiting[t.ID]
	b.mu.Unlock()
	if why != "" {
		return why
	}
	return "On the board: picking an agent."
}

// PostBoard posts an agent's work to the board (the delegate tool's board form) and
// returns the new thread's ID.
func (s *ThreadService) PostBoard(ctx context.Context, p agent.BoardPost) (string, error) {
	text := strings.TrimSpace(p.Text)
	if text == "" {
		return "", errors.New("the task is empty")
	}
	open := thread.Open{ID: thread.NewID(), Subject: thread.SubjectFrom(text), To: thread.To{Board: true}, From: p.From, Session: p.Session}
	if err := s.append(ctx, thread.KindOpen, open); err != nil {
		return "", err
	}
	if err := s.append(ctx, thread.KindMessage, thread.Message{Thread: open.ID, Role: thread.RoleUser, Body: text, From: p.From}); err != nil {
		return "", err
	}
	s.Kick()
	return open.ID, nil
}
