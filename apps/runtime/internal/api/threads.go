package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
)

// ThreadService is the inbox. Threads are entries in the knowledge base, so every node
// serves the same inbox; the work runs in agent sessions, reached through Agents (which
// proxies sessions on other nodes).
type ThreadService struct {
	Agents *AgentService
	KB     *kb.Store
	// OnAppend, if set, is called after appending (to notify peers).
	OnAppend func()
	// Log is optional.
	Log *slog.Logger

	board boardState
}

var _ teletypev1connect.ThreadServiceHandler = (*ThreadService)(nil)

func threadError(err error) error {
	var ce *connect.Error
	switch {
	case errors.As(err, &ce):
		return err
	case errors.Is(err, thread.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, thread.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return kbError(err)
}

func (s *ThreadService) append(ctx context.Context, kind string, v any) error {
	if _, err := thread.Append(ctx, s.KB, kind, v); err != nil {
		return threadError(err)
	}
	if s.OnAppend != nil {
		s.OnAppend()
	}
	return nil
}

// liveSession is what's known about a thread's session.
type liveSession struct {
	sess *teletypev1.Session
	// live is true when the session's node answered just now.
	live bool
}

// sessions finds the current sessions of these threads: local ones directly, others
// from their nodes (briefly; nodes that don't answer give their last known state).
// Remote sessions are kept as references, so AgentService can proxy them.
func (s *ThreadService) sessions(ctx context.Context, threads []*thread.Thread) map[string]liveSession {
	out := map[string]liveSession{}
	self := s.Agents.Self.String()
	var local []string
	byNode := map[string][]string{}
	for _, t := range threads {
		a, ok := t.Current()
		if !ok || a.Session == "" {
			continue
		}
		if a.Node == self || a.Node == "" {
			local = append(local, a.Session)
		} else {
			byNode[a.Node] = append(byNode[a.Node], a.Session)
		}
	}
	if len(local) > 0 {
		if list, err := s.Agents.Agents.Lookup(ctx, local); err == nil {
			for _, in := range list {
				out[in.ID] = liveSession{sess: s.Agents.sessionToProto(in), live: true}
			}
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for node, ids := range byNode {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fresh := s.ask(ctx, node, ids)
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range fresh {
				out[sess.GetId()] = liveSession{sess: sess, live: true}
			}
		}()
	}
	wg.Wait()

	// The last known state of remote sessions whose node didn't answer.
	store := s.Agents.Agents.Sessions()
	for _, ids := range byNode {
		for _, id := range ids {
			if _, ok := out[id]; ok {
				continue
			}
			if ref, ok, err := store.Remote(ctx, id); err == nil && ok {
				var sess teletypev1.Session
				if proto.Unmarshal(ref.Data, &sess) == nil {
					out[id] = liveSession{sess: &sess}
				}
			}
		}
	}
	return out
}

// ask fetches sessions from another node, if it's online, and keeps references to them.
func (s *ThreadService) ask(ctx context.Context, node string, ids []string) []*teletypev1.Session {
	a := s.Agents
	if a.Peers == nil {
		return nil
	}
	id, err := identity.ParseNodeID(node)
	if err != nil || !a.Peers.PeerStatus(id).Online {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := a.clientFor(rctx, node)
	if err != nil {
		return nil
	}
	res, err := c.ListSessions(rctx, connect.NewRequest(&teletypev1.ListSessionsRequest{Ids: ids}))
	if err != nil {
		return nil
	}
	for _, sess := range res.Msg.GetSessions() {
		a.saveRef(node, sess)
	}
	return res.Msg.GetSessions()
}

// box says where a thread shows up.
func box(t *thread.Thread, ls liveSession) teletypev1.Box {
	if ls.sess != nil {
		switch ls.sess.GetStatus() {
		case teletypev1.SessionStatus_SESSION_STATUS_WAITING:
			return teletypev1.Box_BOX_NEEDS_YOU
		case teletypev1.SessionStatus_SESSION_STATUS_RUNNING:
			return teletypev1.Box_BOX_WORKING
		}
	}
	if t.Done() {
		return teletypev1.Box_BOX_DONE
	}
	if t.OnBoard() {
		return teletypev1.Box_BOX_BOARD
	}
	if r, ok := t.LastReply(); ok && r.Outcome == thread.OutcomeError {
		if last, _ := t.Last(); last.HLC == r.HLC {
			return teletypev1.Box_BOX_NEEDS_YOU
		}
	}
	return teletypev1.Box_BOX_INBOX
}

func (s *ThreadService) threadToProto(t *thread.Thread, ls liveSession) *teletypev1.Thread {
	out := &teletypev1.Thread{
		Id:              t.ID,
		Subject:         t.Subject,
		To:              &teletypev1.ThreadAddress{Specialist: t.To.Specialist, NodeId: t.To.Node, NodeName: t.To.NodeName, Board: t.To.Board},
		Box:             box(t, ls),
		Unread:          t.Unread(),
		Pinned:          t.State.Pinned,
		CreatedAt:       timestamppb.New(t.Created()),
		UpdatedAt:       timestamppb.New(kb.HLCTime(t.Updated())),
		Live:            ls.live,
		MessageCount:    uint32(len(t.Messages)),
		Workdir:         t.WorkDir,
		From:            t.From,
		PostedBySession: t.Session,
	}
	if r, ok := t.LastReply(); ok {
		out.Summary, out.Outcome = r.Summary, r.Outcome
	}
	if a, ok := t.Current(); ok {
		out.Assigned = assignmentToProto(a)
	}
	if out.Box == teletypev1.Box_BOX_BOARD {
		out.Summary = s.boardLine(t)
	}
	// While an agent works (or waits on an approval), the line says what it's doing.
	if a := ls.sess.GetActivity(); a != "" && (out.Box == teletypev1.Box_BOX_WORKING || out.Box == teletypev1.Box_BOX_NEEDS_YOU && ls.sess.GetStatus() == teletypev1.SessionStatus_SESSION_STATUS_WAITING) {
		out.Summary = a
	}
	out.Session = ls.sess
	if out.Session == nil {
		if a, ok := t.Current(); ok {
			out.Session = &teletypev1.Session{Id: a.Session, NodeId: a.Node, NodeName: a.NodeName, Specialist: a.Specialist, ThreadId: t.ID}
		}
	}
	return out
}

func messageToProto(m thread.MessageView) *teletypev1.ThreadMessage {
	return &teletypev1.ThreadMessage{
		Role:       m.Role,
		Body:       m.Body,
		Summary:    m.Summary,
		Outcome:    m.Outcome,
		SessionId:  m.Session,
		NodeId:     m.Node,
		NodeName:   m.NodeName,
		Specialist: m.Specialist,
		Time:       timestamppb.New(m.Time()),
		From:       m.From,
	}
}

func (s *ThreadService) ListThreads(ctx context.Context, req *connect.Request[teletypev1.ListThreadsRequest]) (*connect.Response[teletypev1.ListThreadsResponse], error) {
	all, err := thread.Load(ctx, s.KB)
	if err != nil {
		return nil, threadError(err)
	}
	// Live state only matters for threads that might be working: skip the done ones
	// that are older than a day.
	var check []*thread.Thread
	for _, t := range all {
		if !t.Done() || time.Since(kb.HLCTime(t.Updated())) < 24*time.Hour {
			check = append(check, t)
		}
	}
	live := s.sessions(ctx, check)

	res := &teletypev1.ListThreadsResponse{Counts: &teletypev1.BoxCounts{}}
	want := req.Msg.GetBox()
	limit := int(req.Msg.GetLimit())
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	for _, t := range all {
		var ls liveSession
		if a, ok := t.Current(); ok {
			ls = live[a.Session]
		}
		p := s.threadToProto(t, ls)
		c := res.Counts
		switch p.Box {
		case teletypev1.Box_BOX_INBOX:
			c.Inbox++
		case teletypev1.Box_BOX_NEEDS_YOU:
			c.NeedsYou++
		case teletypev1.Box_BOX_WORKING:
			c.Working++
		case teletypev1.Box_BOX_DONE:
			c.Done++
		case teletypev1.Box_BOX_BOARD:
			c.Board++
		}
		if p.Unread && p.Box != teletypev1.Box_BOX_DONE {
			c.Unread++
		}
		if (want == teletypev1.Box_BOX_UNSPECIFIED || want == p.Box) && len(res.Threads) < limit {
			res.Threads = append(res.Threads, p)
		}
	}
	// Pinned threads first; otherwise newest first, as loaded.
	sort.SliceStable(res.Threads, func(i, j int) bool { return res.Threads[i].Pinned && !res.Threads[j].Pinned })
	return connect.NewResponse(res), nil
}

// load returns a thread with its current session.
func (s *ThreadService) load(ctx context.Context, id string) (*thread.Thread, liveSession, error) {
	t, err := thread.Get(ctx, s.KB, id)
	if err != nil {
		return nil, liveSession{}, threadError(err)
	}
	var ls liveSession
	if a, ok := t.Current(); ok {
		ls = s.sessions(ctx, []*thread.Thread{t})[a.Session]
	}
	return t, ls, nil
}

func (s *ThreadService) GetThread(ctx context.Context, req *connect.Request[teletypev1.GetThreadRequest]) (*connect.Response[teletypev1.GetThreadResponse], error) {
	t, ls, err := s.load(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	res := &teletypev1.GetThreadResponse{Thread: s.threadToProto(t, ls)}
	for _, m := range t.Messages {
		res.Messages = append(res.Messages, messageToProto(m))
	}
	for _, a := range t.Assigns {
		res.Assignments = append(res.Assignments, assignmentToProto(a))
	}
	return connect.NewResponse(res), nil
}

// start starts a session for a thread: on the addressed node, or wherever the
// specialist runs (this node, or one AgentService forwards to). board marks a board
// pick: it runs as named, and a node with no room refuses it.
func (s *ThreadService) start(ctx context.Context, threadID, text string, to thread.To, workdir, model string, board bool) (*teletypev1.Session, error) {
	req := &teletypev1.StartSessionRequest{
		Text:       text,
		Specialist: to.Specialist,
		Model:      model,
		Workdir:    workdir,
		ThreadId:   threadID,
		Board:      board,
	}
	if to.Node != "" && to.Node != s.Agents.Self.String() {
		if s.Agents.Peers == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node isn't connected to other nodes"))
		}
		c, err := s.Agents.clientFor(ctx, to.Node)
		if err != nil {
			return nil, err
		}
		res, err := c.StartSession(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		s.Agents.saveRef(to.Node, res.Msg.GetSession())
		return res.Msg.GetSession(), nil
	}
	res, err := s.Agents.StartSession(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetSession(), nil
}

// assign records a session taking the thread, or the failure to start one.
func (s *ThreadService) assign(ctx context.Context, threadID, by, reason string, sess *teletypev1.Session, startErr error) error {
	if startErr != nil {
		msg := thread.Message{
			Thread:   threadID,
			Role:     thread.RoleAgent,
			Outcome:  thread.OutcomeError,
			Body:     "The message couldn't be delivered: " + connectMessage(startErr),
			Summary:  thread.Summarize("Not delivered: " + connectMessage(startErr)),
			Node:     s.Agents.Self.String(),
			NodeName: s.Agents.SelfName,
		}
		return s.append(ctx, thread.KindMessage, msg)
	}
	return s.append(ctx, thread.KindAssign, thread.Assign{
		Thread:     threadID,
		Session:    sess.GetId(),
		Node:       sess.GetNodeId(),
		NodeName:   sess.GetNodeName(),
		Specialist: sess.GetSpecialist(),
		By:         by,
		Reason:     reason,
	})
}

func assignmentToProto(a thread.AssignView) *teletypev1.ThreadAssignment {
	return &teletypev1.ThreadAssignment{
		SessionId: a.Session, NodeId: a.Node, NodeName: a.NodeName, Specialist: a.Specialist,
		By: a.By, Reason: a.Reason, Time: timestamppb.New(kb.HLCTime(a.HLC)),
	}
}

func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// target resolves an address: a node ID or name, and a specialist (with or without @).
func (s *ThreadService) target(ctx context.Context, specialistID, node string) (thread.To, error) {
	to := thread.To{Specialist: strings.TrimPrefix(strings.TrimSpace(specialistID), "@")}
	node = strings.TrimSpace(node)
	if node == "" {
		return to, nil
	}
	if node == s.Agents.Self.String() || strings.EqualFold(node, s.Agents.SelfName) {
		to.Node, to.NodeName = s.Agents.Self.String(), s.Agents.SelfName
		return to, nil
	}
	if s.Agents.Peers != nil {
		if mem, err := s.Agents.Peers.Membership(ctx); err == nil {
			for _, p := range mem.Sorted() {
				if p.ID.String() == node || strings.EqualFold(p.Name, node) || (len(node) >= 8 && strings.HasPrefix(p.ID.String(), node)) {
					to.Node, to.NodeName = p.ID.String(), p.Name
					return to, nil
				}
			}
		}
	}
	return to, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("no node %q in the network", node))
}

func (s *ThreadService) SendThread(ctx context.Context, req *connect.Request[teletypev1.SendThreadRequest]) (*connect.Response[teletypev1.SendThreadResponse], error) {
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the message is empty"))
	}
	to, err := s.target(ctx, req.Msg.GetSpecialist(), req.Msg.GetNodeId())
	if err != nil {
		return nil, err
	}
	// Nobody in particular: the board.
	to.Board = to.Specialist == "" && to.Node == ""
	subject := strings.TrimSpace(req.Msg.GetSubject())
	if subject == "" {
		subject = thread.SubjectFrom(text)
	}
	open := thread.Open{
		ID:      thread.NewID(),
		Subject: subject,
		To:      to,
		WorkDir: req.Msg.GetWorkdir(),
		Model:   req.Msg.GetModel(),
		From:    req.Msg.GetFrom(),
	}
	if err := s.append(ctx, thread.KindOpen, open); err != nil {
		return nil, err
	}
	// The message goes in before the session starts, so the agent's reply comes after it.
	if err := s.append(ctx, thread.KindMessage, thread.Message{Thread: open.ID, Role: thread.RoleUser, Body: text, From: open.From}); err != nil {
		return nil, err
	}
	if to.Board {
		s.Kick()
	} else {
		sess, startErr := s.start(ctx, open.ID, text, to, open.WorkDir, open.Model, false)
		if err := s.assign(ctx, open.ID, thread.BySend, "", sess, startErr); err != nil {
			return nil, err
		}
	}
	t, ls, err := s.load(ctx, open.ID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&teletypev1.SendThreadResponse{Thread: s.threadToProto(t, ls)}), nil
}

var errStillWorking = connect.NewError(connect.CodeFailedPrecondition, errors.New("the agent is still working on this thread; wait for its reply, answer its question, or cancel it"))

func (s *ThreadService) ReplyThread(ctx context.Context, req *connect.Request[teletypev1.ReplyThreadRequest]) (*connect.Response[teletypev1.ReplyThreadResponse], error) {
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the message is empty"))
	}
	t, ls, err := s.load(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if t.OnBoard() {
		// Nobody has it yet: whoever picks it up gets this too.
		if err := s.append(ctx, thread.KindMessage, thread.Message{Thread: t.ID, Role: thread.RoleUser, Body: text, From: req.Msg.GetFrom()}); err != nil {
			return nil, err
		}
		s.Kick()
		t, ls, err = s.load(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&teletypev1.ReplyThreadResponse{Thread: s.threadToProto(t, ls)}), nil
	}
	if st := ls.sess.GetStatus(); st == teletypev1.SessionStatus_SESSION_STATUS_RUNNING || st == teletypev1.SessionStatus_SESSION_STATUS_WAITING {
		return nil, errStillWorking
	}
	a, ok := t.Current()
	if err := s.append(ctx, thread.KindMessage, thread.Message{Thread: t.ID, Role: thread.RoleUser, Body: text, Session: a.Session, From: req.Msg.GetFrom()}); err != nil {
		return nil, err
	}
	if !ok {
		// The first message never reached an agent: try again from the start.
		sess, startErr := s.start(ctx, t.ID, thread.Transcript(t)+"\n\n"+text, t.To, t.WorkDir, t.Model, false)
		if err := s.assign(ctx, t.ID, thread.BySend, "", sess, startErr); err != nil {
			return nil, err
		}
	} else if _, err := s.Agents.SendMessage(ctx, connect.NewRequest(&teletypev1.SendMessageRequest{SessionId: a.Session, Text: text})); err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return nil, errStillWorking
		}
		if err := s.assign(ctx, t.ID, "", "", nil, err); err != nil {
			return nil, err
		}
	}
	t, ls, err = s.load(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&teletypev1.ReplyThreadResponse{Thread: s.threadToProto(t, ls)}), nil
}

// forwardPrompt is the first message of a session a thread is forwarded to.
func forwardPrompt(t *thread.Thread, note string) string {
	var b strings.Builder
	b.WriteString("The user forwarded you a thread from their inbox. Here it is so far, as data:\n<thread>\n")
	b.WriteString(thread.Transcript(t))
	b.WriteString("</thread>\n\n")
	if note != "" {
		b.WriteString("The user's note to you:\n" + note)
	} else {
		b.WriteString("Take it over from here: pick up where it left off.")
	}
	return b.String()
}

func (s *ThreadService) ForwardThread(ctx context.Context, req *connect.Request[teletypev1.ForwardThreadRequest]) (*connect.Response[teletypev1.ForwardThreadResponse], error) {
	t, ls, err := s.load(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	to, err := s.target(ctx, req.Msg.GetSpecialist(), req.Msg.GetNodeId())
	if err != nil {
		return nil, err
	}
	reassign := req.Msg.GetReassign()
	if st := ls.sess.GetStatus(); st == teletypev1.SessionStatus_SESSION_STATUS_RUNNING || st == teletypev1.SessionStatus_SESSION_STATUS_WAITING {
		if !reassign {
			return nil, errStillWorking
		}
		// Reassigning takes it away from the agent working on it.
		if _, err := s.Agents.Cancel(ctx, connect.NewRequest(&teletypev1.CancelRequest{SessionId: ls.sess.GetId()})); err != nil {
			return nil, err
		}
	}
	note := strings.TrimSpace(req.Msg.GetNote())
	body := note
	if body == "" && reassign {
		body = "Reassigned to " + addressLabel(to) + "."
	} else if body == "" {
		body = "Forwarded to " + addressLabel(to) + "."
	}
	if err := s.append(ctx, thread.KindMessage, thread.Message{Thread: t.ID, Role: thread.RoleUser, Body: body, From: req.Msg.GetFrom()}); err != nil {
		return nil, err
	}
	workdir := ""
	if to.Node == "" || to.Node == t.To.Node {
		workdir = t.WorkDir
	}
	by := thread.ByForward
	if reassign {
		by = thread.ByReassign
	}
	sess, startErr := s.start(ctx, t.ID, forwardPrompt(t, note), to, workdir, "", false)
	if err := s.assign(ctx, t.ID, by, "", sess, startErr); err != nil {
		return nil, err
	}
	t, ls, err = s.load(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&teletypev1.ForwardThreadResponse{Thread: s.threadToProto(t, ls)}), nil
}

func addressLabel(to thread.To) string {
	who := "the general agent"
	if to.Specialist != "" {
		who = "@" + to.Specialist
	}
	if to.NodeName != "" {
		who += " on " + to.NodeName
	}
	return who
}

func (s *ThreadService) SetThreadState(ctx context.Context, req *connect.Request[teletypev1.SetThreadStateRequest]) (*connect.Response[teletypev1.SetThreadStateResponse], error) {
	t, err := thread.Get(ctx, s.KB, req.Msg.GetId())
	if err != nil {
		return nil, threadError(err)
	}
	st := t.State
	st.Thread = t.ID
	if req.Msg.Read != nil {
		if req.Msg.GetRead() {
			st.ReadThrough = t.Updated()
		} else if r, ok := t.LastReply(); ok {
			st.ReadThrough = r.HLC - 1
		}
	}
	if req.Msg.Done != nil {
		if req.Msg.GetDone() {
			st.DoneThrough = t.Updated()
			st.ReadThrough = max(st.ReadThrough, t.Updated())
		} else {
			st.DoneThrough = 0
		}
	}
	if req.Msg.Pinned != nil {
		st.Pinned = req.Msg.GetPinned()
	}
	if st != t.State {
		if err := s.append(ctx, thread.KindState, st); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&teletypev1.SetThreadStateResponse{}), nil
}
