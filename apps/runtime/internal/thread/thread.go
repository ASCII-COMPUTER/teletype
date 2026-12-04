// Package thread is the inbox: work the user addresses to an agent, and the agents'
// replies. Threads live in the knowledge base, so every node and surface sees the same
// inbox, offline too. The work itself (tool calls, output) stays in the agent session on
// the node that ran it.
//
// Entries:
//   - thread.open: a new thread (subject, addressee, first message), by the node the
//     user's device is connected to.
//   - thread.assign: a session on a node now works on the thread (at send, a board
//     pick, a forward or a reassign).
//   - thread.message: a message in the thread. The user's, by their node; an agent's
//     reply, by the node that ran the turn, when the turn ends.
//   - thread.state: the user's read/done/pinned state. The latest entry wins (HLC).
package thread

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Entry kinds.
const (
	KindOpen    = "thread.open"
	KindAssign  = "thread.assign"
	KindMessage = "thread.message"
	KindState   = "thread.state"
)

// Kinds are every thread entry kind.
var Kinds = []string{KindOpen, KindAssign, KindMessage, KindState}

// Errors.
var (
	ErrNotFound = errors.New("thread not found")
	ErrInvalid  = errors.New("invalid thread")
)

// To is who a thread is addressed to: a specialist, a node (its general agent, or the
// specialist there), or the board.
type To struct {
	Specialist string `json:"specialist,omitempty"`
	// Node is a node ID: run there.
	Node     string `json:"node,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	// Board: nobody in particular; the dispatcher picks the best free agent.
	Board bool `json:"board,omitempty"`
}

// Open starts a thread.
type Open struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	To      To     `json:"to"`
	WorkDir string `json:"workdir,omitempty"`
	Model   string `json:"model,omitempty"`
	// From says where the user sent it from (a device name, "cli", "web"), or, for
	// work an agent posted to the board, which agent ("@ops on server").
	From string `json:"from,omitempty"`
	// Session is the agent session that posted it, if an agent did.
	Session string `json:"session,omitempty"`
}

// Assign records that a session works on the thread.
type Assign struct {
	Thread     string `json:"thread"`
	Session    string `json:"session"`
	Node       string `json:"node"`
	NodeName   string `json:"node_name,omitempty"`
	Specialist string `json:"specialist,omitempty"`
	// By is "send" (the first message), "board" (the dispatcher's pick), "forward" or
	// "reassign" (a forward that replaced a board pick or stopped the agent working).
	By     string `json:"by"`
	Reason string `json:"reason,omitempty"`
}

// Assignment kinds (Assign.By).
const (
	BySend     = "send"
	ByBoard    = "board"
	ByForward  = "forward"
	ByReassign = "reassign"
)

// Roles of messages.
const (
	RoleUser  = "user"
	RoleAgent = "agent"
)

// Outcomes of an agent's turn.
const (
	OutcomeDone      = "done"
	OutcomeError     = "error"
	OutcomeCancelled = "cancelled"
)

// Message is one message in a thread.
type Message struct {
	Thread string `json:"thread"`
	Role   string `json:"role"`
	Body   string `json:"body"`
	// Summary is one line saying what happened (agent replies).
	Summary    string `json:"summary,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Session    string `json:"session,omitempty"`
	Node       string `json:"node,omitempty"`
	NodeName   string `json:"node_name,omitempty"`
	Specialist string `json:"specialist,omitempty"`
	From       string `json:"from,omitempty"`
}

// State is the user's state for a thread. ReadThrough and DoneThrough are HLCs: messages
// after them are unread, and reopen a done thread.
type State struct {
	Thread      string `json:"thread"`
	ReadThrough uint64 `json:"read_through,omitempty"`
	DoneThrough uint64 `json:"done_through,omitempty"`
	Pinned      bool   `json:"pinned,omitempty"`
}

// MessageView is a message with where and when it was written.
type MessageView struct {
	Message
	HLC    uint64
	Author identity.NodeID
}

// Time is when the message was written.
func (m MessageView) Time() time.Time { return kb.HLCTime(m.HLC) }

// AssignView is an assignment with when it was made.
type AssignView struct {
	Assign
	HLC uint64
}

// Thread is a thread folded from its entries.
type Thread struct {
	Open
	Author   identity.NodeID
	HLC      uint64
	Assigns  []AssignView
	Messages []MessageView
	State    State
}

// Created is when the thread was opened.
func (t *Thread) Created() time.Time { return kb.HLCTime(t.HLC) }

// Current is the session working on the thread now (the latest assignment).
func (t *Thread) Current() (AssignView, bool) {
	if len(t.Assigns) == 0 {
		return AssignView{}, false
	}
	return t.Assigns[len(t.Assigns)-1], true
}

// Last is the latest message, if any.
func (t *Thread) Last() (MessageView, bool) {
	if len(t.Messages) == 0 {
		return MessageView{}, false
	}
	return t.Messages[len(t.Messages)-1], true
}

// LastReply is the latest agent message, if any.
func (t *Thread) LastReply() (MessageView, bool) {
	for i := len(t.Messages) - 1; i >= 0; i-- {
		if t.Messages[i].Role == RoleAgent {
			return t.Messages[i], true
		}
	}
	return MessageView{}, false
}

// Updated is the HLC of the thread's latest message or assignment.
func (t *Thread) Updated() uint64 {
	u := t.HLC
	if m, ok := t.Last(); ok && m.HLC > u {
		u = m.HLC
	}
	if a, ok := t.Current(); ok && a.HLC > u {
		u = a.HLC
	}
	return u
}

// Unread reports whether an agent replied since the user last read the thread.
func (t *Thread) Unread() bool {
	r, ok := t.LastReply()
	return ok && r.HLC > t.State.ReadThrough
}

// Done reports whether the user marked the thread done with nothing new since.
func (t *Thread) Done() bool {
	return t.State.DoneThrough != 0 && t.Updated() <= t.State.DoneThrough
}

// OnBoard reports whether the thread is a board post nobody has picked up yet.
func (t *Thread) OnBoard() bool { return t.To.Board && len(t.Assigns) == 0 }

// Text is what the user wrote: the first message, or every user message.
func (t *Thread) Text() string {
	var parts []string
	for _, m := range t.Messages {
		if m.Role == RoleUser {
			parts = append(parts, strings.TrimSpace(m.Body))
		}
	}
	return strings.Join(parts, "\n\n")
}

// NewID returns a new thread ID.
func NewID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// SubjectFrom makes a subject from a first message: its first line, shortened.
func SubjectFrom(text string) string {
	s := strings.TrimSpace(text)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return shorten(s, 80)
}

func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// Summarize picks the one line an inbox shows for a reply: a "Summary:" (or "TL;DR:")
// line if the agent wrote one, else its first sentence.
func Summarize(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(strings.Trim(strings.TrimSpace(lines[i]), "*_"))
		lower := strings.ToLower(l)
		for _, p := range []string{"summary:", "tl;dr:", "tldr:"} {
			if strings.HasPrefix(lower, p) {
				if s := strings.TrimSpace(strings.Trim(strings.TrimSpace(l[len(p):]), "*_")); s != "" {
					return shorten(s, 160)
				}
			}
		}
	}
	for _, l := range lines {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#>*-` "))
		if l == "" || strings.HasPrefix(l, "```") {
			continue
		}
		l = strings.NewReplacer("**", "", "__", "", "`", "").Replace(l)
		if i := sentenceEnd(l); i > 0 {
			l = l[:i]
		}
		return shorten(l, 160)
	}
	return ""
}

// sentenceEnd returns the index just past the first sentence, or -1.
func sentenceEnd(s string) int {
	for i := 0; i < len(s)-1; i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && s[i+1] == ' ' {
			return i + 1
		}
	}
	return -1
}

// SummaryInstruction is added to the prompts of sessions working on a thread.
const SummaryInstruction = `This conversation is a thread in the user's TELETYPE inbox: they sent it and moved on, and your final reply is what they will read when they come back. Make the reply self-contained, lead with the outcome, and end it with one line starting with "Summary:" that says in one sentence what happened (for example "Summary: Deployed api v2.3 to staging; 2 migrations ran."). If you need something from the user, ask plainly and say so in the summary.`

// Append writes a thread entry.
func Append(ctx context.Context, store *kb.Store, kind string, v any) (*kb.Entry, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return store.Append(ctx, kind, b)
}

// Load folds every thread entry into threads, most recently updated first.
func Load(ctx context.Context, store *kb.Store) ([]*Thread, error) {
	entries, err := store.ListKinds(ctx, Kinds...)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Thread{}
	// Entries come oldest first; a message can arrive (sync) before its open, so collect
	// the others and attach them after.
	var rest []*kb.Entry
	for _, e := range entries {
		if e.Kind != KindOpen {
			rest = append(rest, e)
			continue
		}
		var o Open
		if json.Unmarshal(e.Payload, &o) != nil || o.ID == "" {
			continue
		}
		if _, dup := byID[o.ID]; dup {
			continue
		}
		byID[o.ID] = &Thread{Open: o, Author: e.Author, HLC: e.HLC, State: State{Thread: o.ID}}
	}
	stateHLC := map[string]uint64{}
	for _, e := range rest {
		switch e.Kind {
		case KindAssign:
			var a Assign
			if json.Unmarshal(e.Payload, &a) != nil {
				continue
			}
			if t := byID[a.Thread]; t != nil {
				t.Assigns = append(t.Assigns, AssignView{Assign: a, HLC: e.HLC})
			}
		case KindMessage:
			var m Message
			if json.Unmarshal(e.Payload, &m) != nil {
				continue
			}
			if t := byID[m.Thread]; t != nil {
				t.Messages = append(t.Messages, MessageView{Message: m, HLC: e.HLC, Author: e.Author})
			}
		case KindState:
			var st State
			if json.Unmarshal(e.Payload, &st) != nil {
				continue
			}
			if t := byID[st.Thread]; t != nil && e.HLC >= stateHLC[st.Thread] {
				stateHLC[st.Thread] = e.HLC
				t.State = st
			}
		}
	}
	out := make([]*Thread, 0, len(byID))
	for _, t := range byID {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated() > out[j].Updated() })
	return out, nil
}

// Get returns one thread.
func Get(ctx context.Context, store *kb.Store, id string) (*Thread, error) {
	all, err := Load(ctx, store)
	if err != nil {
		return nil, err
	}
	for _, t := range all {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
}

// Transcript renders a thread's messages for an agent taking it over (forwarding).
func Transcript(t *Thread) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\n", t.Subject)
	for _, m := range t.Messages {
		who := "The user"
		if m.Role == RoleAgent {
			who = "An agent"
			if m.Specialist != "" {
				who = "@" + m.Specialist
			}
			if m.NodeName != "" {
				who += " (on " + m.NodeName + ")"
			}
		}
		fmt.Fprintf(&b, "\n--- %s wrote:\n%s\n", who, strings.TrimSpace(m.Body))
	}
	return b.String()
}
