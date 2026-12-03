package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// streamClient has no overall timeout: Watch streams last as long as a turn.
var streamClient = &http.Client{}

func agentClient() teletypev1connect.AgentServiceClient {
	return teletypev1connect.NewAgentServiceClient(streamClient, apiAddr())
}

const (
	dim   = "\x1b[2m"
	red   = "\x1b[31m"
	cyan  = "\x1b[36m"
	reset = "\x1b[0m"
)

// colorOK reports whether stdout looks like a terminal that takes ANSI colors.
func colorOK() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

type inputLine struct {
	text string
	err  error
}

type chatUI struct {
	client teletypev1connect.AgentServiceClient
	// lines carries stdin, read in the background so prompts can be interrupted.
	lines chan inputLine
	color bool
	// lastSeq is the last stored event shown, so reconnects don't repeat or skip.
	lastSeq int64
	// midLine is true while streamed text hasn't ended with a newline.
	midLine bool
	// streaming is what the current line is streaming: "text", "thinking" or "".
	streaming string
	// thoughtLive is set once thinking has streamed in this model call, so the
	// stored copy that follows isn't printed again.
	thoughtLive bool
	// textLive is the same for text: when following a turn that started before the
	// watch, the deltas were missed and the stored text is printed instead.
	textLive bool
}

func (u *chatUI) paint(code, s string) string {
	if !u.color {
		return s
	}
	return code + s + reset
}

func (u *chatUI) endLine() {
	if u.midLine {
		fmt.Println()
		u.midLine = false
	}
	u.streaming = ""
}

func (u *chatUI) stream(kind, text string) {
	if u.streaming != kind {
		u.endLine()
		if kind == "thinking" {
			fmt.Print(u.paint(dim, "✻ "))
		}
		u.streaming = kind
	}
	if kind == "thinking" {
		text = u.paint(dim, strings.ReplaceAll(text, "\n", "\n  "))
	}
	fmt.Print(text)
	u.midLine = !strings.HasSuffix(text, "\n")
}

func newChatUI() *chatUI {
	u := &chatUI{client: agentClient(), lines: make(chan inputLine), color: colorOK()}
	go func() {
		in := bufio.NewReader(os.Stdin)
		for {
			s, err := in.ReadString('\n')
			if s != "" {
				u.lines <- inputLine{text: strings.TrimSpace(s)}
			}
			if err != nil {
				u.lines <- inputLine{err: err}
				close(u.lines)
				return
			}
		}
	}()
	return u
}

func (u *chatUI) readLine(ctx context.Context, prompt string) (string, error) {
	fmt.Print(prompt)
	select {
	case l, ok := <-u.lines:
		if !ok {
			return "", io.EOF
		}
		return l.text, l.err
	case <-ctx.Done():
		fmt.Println()
		return "", ctx.Err()
	}
}

func summarizeInput(tool, input string) string {
	var m map[string]any
	if tool == "delegate" && json.Unmarshal([]byte(input), &m) == nil {
		to, _ := m["to"].(string)
		if task, ok := m["task"].(string); ok {
			return "@" + to + ": " + clip(task)
		}
		t, _ := m["tool"].(string)
		in, _ := json.Marshal(m["input"])
		return "@" + to + " · " + t + " " + summarizeInput(t, string(in))
	}
	if json.Unmarshal([]byte(input), &m) == nil {
		for _, k := range []string{"command", "path", "query", "kind"} {
			if v, ok := m[k].(string); ok {
				if len(v) > 120 {
					v = v[:117] + "…"
				}
				return v
			}
		}
	}
	if len(input) > 120 {
		input = input[:117] + "…"
	}
	return input
}

func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:117] + "…"
	}
	return s
}

// viaLabel names where a mirrored event came from: "@gpu on server".
func viaLabel(ev *teletypev1.SessionEvent) string {
	l := "@" + ev.GetViaSpecialist()
	if n := ev.GetViaNode(); n != "" {
		l += " on " + n
	}
	return l
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("… (%d more lines)", len(lines)-n))
	}
	return "  " + strings.Join(lines, "\n  ")
}

// turn sends text and shows the session's events until the turn ends.
func (u *chatUI) turn(ctx context.Context, sessionID, text string) error {
	return u.follow(ctx, sessionID, func(ctx context.Context) error {
		_, err := u.client.SendMessage(ctx, connect.NewRequest(&teletypev1.SendMessageRequest{SessionId: sessionID, Text: text}))
		return err
	})
}

// follow shows a session's events after u.lastSeq until its turn ends. If send is
// set, it's called once the watch is live, to start the turn.
func (u *chatUI) follow(ctx context.Context, sessionID string, send func(context.Context) error) error {
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	stream, err := u.client.Watch(watchCtx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: sessionID, AfterSeq: u.lastSeq}))
	if err != nil {
		return err
	}
	defer stream.Close()
	// The first message is the session's current state; the watch is now live.
	if !stream.Receive() {
		return stream.Err()
	}
	idle := stream.Msg().GetSession().GetStatus() == teletypev1.SessionStatus_SESSION_STATUS_IDLE
	if send != nil {
		if err := send(ctx); err != nil {
			return err
		}
	}

	// The turn is over once it has finished (DONE or ERROR) and the session is idle
	// again. When following a turn that already ended, its events come from the
	// backlog after an idle status.
	finished := false
	u.thoughtLive, u.textLive = false, false
events:
	for stream.Receive() {
		msg := stream.Msg()
		if s := msg.GetSession(); s != nil {
			idle = s.GetStatus() == teletypev1.SessionStatus_SESSION_STATUS_IDLE
			if finished && idle {
				return nil
			}
		}
		ev := msg.GetEvent()
		if ev == nil {
			continue
		}
		if ev.GetSeq() > 0 {
			if ev.GetSeq() <= u.lastSeq {
				continue
			}
			u.lastSeq = ev.GetSeq()
		}
		// Events mirrored from a delegated session are shown indented, by who did them.
		if ev.GetViaSession() != "" && ev.GetKind() != teletypev1.EventKind_EVENT_KIND_DELEGATION {
			if err := u.showDelegated(ctx, sessionID, ev); err != nil {
				if ctx.Err() != nil {
					break events
				}
				return err
			}
			continue
		}
		switch ev.GetKind() {
		case teletypev1.EventKind_EVENT_KIND_DELEGATION:
			u.endLine()
			what := "working on it"
			if ev.GetText() == "tool" {
				what = "running the call"
			}
			fmt.Println(u.paint(cyan, "  ⇢ "+viaLabel(ev)) + u.paint(dim, " · "+what+" (session "+ev.GetViaSession()+")"))
		case teletypev1.EventKind_EVENT_KIND_TOOL_RESULT:
			if ev.GetTool() == "delegate" && !ev.GetIsError() {
				break // the delegated session's answer was already shown as it came in
			}
			u.showResult(ev)
		case teletypev1.EventKind_EVENT_KIND_RUNBOOK:
			u.endLine()
			fmt.Println(u.paint(dim, "  ≡ "+ev.GetText()))
		case teletypev1.EventKind_EVENT_KIND_TEXT_DELTA:
			u.stream("text", ev.GetText())
			u.textLive = true
		case teletypev1.EventKind_EVENT_KIND_THINKING_DELTA:
			u.stream("thinking", ev.GetText())
			u.thoughtLive = true
		case teletypev1.EventKind_EVENT_KIND_THINKING:
			if !u.thoughtLive {
				u.endLine()
				fmt.Println(u.paint(dim, "✻ "+strings.ReplaceAll(strings.TrimSpace(ev.GetText()), "\n", "\n  ")))
			}
		case teletypev1.EventKind_EVENT_KIND_ASSISTANT:
			if !u.textLive {
				u.endLine()
				fmt.Print(ev.GetText())
				u.midLine = !strings.HasSuffix(ev.GetText(), "\n")
			}
			u.endLine()
			u.textLive = false
		case teletypev1.EventKind_EVENT_KIND_TOOL_CALL:
			u.endLine()
			fmt.Println(u.paint(cyan, "⏺ "+ev.GetTool()) + " " + summarizeInput(ev.GetTool(), ev.GetInputJson()))
			if ev.GetDecision() == teletypev1.Decision_DECISION_ASK {
				if err := u.approve(ctx, sessionID, ev); err != nil {
					if ctx.Err() != nil {
						break events
					}
					return err
				}
			}
		case teletypev1.EventKind_EVENT_KIND_APPROVAL:
			if ev.GetDecision() == teletypev1.Decision_DECISION_DENY {
				fmt.Println(u.paint(red, "  denied"))
			}
		case teletypev1.EventKind_EVENT_KIND_ERROR:
			u.endLine()
			fmt.Println(u.paint(red, "error: "+ev.GetText()))
			finished = true
		case teletypev1.EventKind_EVENT_KIND_DONE:
			u.endLine()
			if us := ev.GetUsage(); us != nil {
				fmt.Println(u.paint(dim, fmt.Sprintf("  %s · %d in (%d cached) · %d out",
					ev.GetModel(), us.GetInputTokens()+us.GetCacheReadTokens()+us.GetCacheWriteTokens(), us.GetCacheReadTokens(), us.GetOutputTokens())))
			}
			if ev.GetText() == "cancelled" {
				fmt.Println(u.paint(dim, "  cancelled"))
			}
			finished = true
		}
		if finished && idle {
			return nil
		}
	}
	if ctx.Err() != nil {
		// Interrupted: stop the turn on the node too.
		_, _ = u.client.Cancel(context.Background(), connect.NewRequest(&teletypev1.CancelRequest{SessionId: sessionID}))
		u.endLine()
		return ctx.Err()
	}
	return stream.Err()
}

// showResult prints a tool's result. The next model call starts after it.
func (u *chatUI) showResult(ev *teletypev1.SessionEvent) {
	u.thoughtLive = false
	u.textLive = false
	code := dim
	if ev.GetIsError() {
		code = red
	}
	var lines []string
	for _, l := range strings.Split(ev.GetText(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	fmt.Println(u.paint(code, firstLines(strings.Join(lines, "\n"), 6)))
}

// showDelegated prints an event from a delegated session, and asks for approvals it
// waits on (they're answered through this session).
func (u *chatUI) showDelegated(ctx context.Context, sessionID string, ev *teletypev1.SessionEvent) error {
	u.endLine()
	who := u.paint(cyan, "  │ "+viaLabel(ev))
	switch ev.GetKind() {
	case teletypev1.EventKind_EVENT_KIND_ASSISTANT:
		fmt.Println(who + " " + u.paint(dim, clip(ev.GetText())))
	case teletypev1.EventKind_EVENT_KIND_TOOL_CALL:
		fmt.Println(who + " " + u.paint(cyan, "⏺ "+ev.GetTool()) + " " + summarizeInput(ev.GetTool(), ev.GetInputJson()))
		if ev.GetDecision() == teletypev1.Decision_DECISION_ASK {
			return u.approve(ctx, sessionID, ev)
		}
	case teletypev1.EventKind_EVENT_KIND_TOOL_RESULT:
		code := dim
		if ev.GetIsError() {
			code = red
		}
		fmt.Println(u.paint(code, "  │   "+clip(ev.GetText())))
	case teletypev1.EventKind_EVENT_KIND_APPROVAL:
		if ev.GetDecision() == teletypev1.Decision_DECISION_DENY {
			fmt.Println(u.paint(red, "  │   denied"))
		}
	}
	return nil
}

func (u *chatUI) approve(ctx context.Context, sessionID string, ev *teletypev1.SessionEvent) error {
	if ev.GetTool() == "fs_write" || ev.GetTool() == "fs_edit" || len(ev.GetInputJson()) > 120 {
		var pretty map[string]any
		if json.Unmarshal([]byte(ev.GetInputJson()), &pretty) == nil {
			b, _ := json.MarshalIndent(pretty, "  ", "  ")
			fmt.Println(u.paint(dim, "  "+firstLines(string(b), 20)))
		}
	}
	for {
		answer, err := u.readLine(ctx, "  Allow? [y]es, [n]o, [a]lways this session: ")
		if err != nil {
			return err
		}
		approve, always := false, false
		switch strings.ToLower(answer) {
		case "y", "yes":
			approve = true
		case "a", "always":
			approve, always = true, true
		case "n", "no":
		default:
			continue
		}
		_, err = u.client.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{
			SessionId: sessionID, CallId: ev.GetCallId(), Approve: approve, Always: always,
		}))
		return err
	}
}

func (u *chatUI) header(s *teletypev1.Session) {
	who := "general agent"
	if s.GetSpecialist() != "" {
		who = "@" + s.GetSpecialist()
	}
	if s.GetOriginNode() != "" && s.GetNodeName() != "" {
		who += " on " + s.GetNodeName() // started by one node, running on another
	}
	if d := s.GetDelegation(); d != nil {
		who += " · delegated by session " + d.GetParentSession()
	}
	fmt.Println(u.paint(dim, fmt.Sprintf("session %s · %s · %s · %s", s.GetId(), who, s.GetModel(), s.GetWorkdir())))
}

// start begins a session from its first message (routing "@id ..." to a specialist)
// and shows the turn. It returns the new session.
func (u *chatUI) start(ctx context.Context, text, model string) (*teletypev1.Session, error) {
	res, err := u.client.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: text, Model: model}))
	if err != nil {
		var ce *connect.Error
		if errors.As(err, &ce) && ce.Code() == connect.CodeUnavailable && !connect.IsWireError(ce) {
			return nil, fmt.Errorf("can't reach the daemon at %s: %w", apiAddr(), err)
		}
		return nil, err
	}
	s := res.Msg.GetSession()
	u.lastSeq = 0
	u.header(s)
	if _, rest, _ := specialist.ParseMention(text); rest == "" {
		return s, nil // a bare @id only opens the session
	}
	return s, u.follow(ctx, s.GetId(), nil)
}

func runChat(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("chat", flag.ExitOnError)
	model := fs.String("model", "", "model as provider:model (default: the specialist's or node's)")
	resume := fs.String("session", "", "continue an existing session")
	spec := fs.String("specialist", "", "chat with a specialist (or pass @id)")
	_ = fs.Parse(args)
	if a := fs.Arg(0); strings.HasPrefix(a, "@") && *spec == "" {
		*spec = strings.TrimPrefix(a, "@")
	}

	u := newChatUI()
	var session *teletypev1.Session
	switch {
	case *resume != "":
		res, err := u.client.GetSession(ctx, connect.NewRequest(&teletypev1.GetSessionRequest{Id: *resume}))
		if err != nil {
			return err
		}
		session = res.Msg.GetSession()
		if evs := res.Msg.GetEvents(); len(evs) > 0 {
			u.lastSeq = evs[len(evs)-1].GetSeq()
		}
		u.header(session)
	case *spec != "":
		res, err := u.client.CreateSession(ctx, connect.NewRequest(&teletypev1.CreateSessionRequest{Model: *model, Specialist: *spec}))
		if err != nil {
			return err
		}
		session = res.Msg.GetSession()
		u.header(session)
	}
	fmt.Println(u.paint(dim, "Type a message; start it with @name to switch to a specialist. Ctrl-C stops a turn; Ctrl-D or /exit quits."))
	for {
		line, err := u.readLine(ctx, "› ")
		if errors.Is(err, io.EOF) {
			fmt.Println()
			return nil
		}
		if err != nil {
			return err
		}
		switch line {
		case "":
			continue
		case "/exit", "/quit":
			return nil
		}
		// Ctrl-C stops the turn, not the chat (main leaves SIGINT alone for chat).
		turnCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
		if _, _, mention := specialist.ParseMention(line); mention || session == nil {
			var s *teletypev1.Session
			s, err = u.start(turnCtx, line, *model)
			if s != nil {
				session = s
			}
		} else {
			err = u.turn(turnCtx, session.GetId(), line)
		}
		stop()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Println(u.paint(red, "error: "+err.Error()))
		}
	}
}

func runAsk(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	model := fs.String("model", "", "model as provider:model (default: the specialist's or node's)")
	_ = fs.Parse(args)
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if prompt == "" {
		return errors.New(`usage: teletype ask [@specialist] "question"`)
	}
	_, err := newChatUI().start(ctx, prompt, *model)
	return err
}

func runSessions(ctx context.Context) error {
	res, err := agentClient().ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{Limit: 30}))
	if err != nil {
		return err
	}
	if len(res.Msg.GetSessions()) == 0 {
		fmt.Println("No sessions yet. Start one with `teletype chat`.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tAGENT\tNODE\tMODEL\tTITLE")
	for _, s := range res.Msg.GetSessions() {
		status := strings.ToLower(strings.TrimPrefix(s.GetStatus().String(), "SESSION_STATUS_"))
		who := "-"
		if s.GetSpecialist() != "" {
			who = "@" + s.GetSpecialist()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.GetId(), status, who, cmp.Or(s.GetNodeName(), "-"), s.GetModel(), s.GetTitle())
	}
	return tw.Flush()
}

// runHarnesses shows whether each external harness is installed and signed in here.
func runHarnesses(ctx context.Context) error {
	res, err := agentClient().ListHarnesses(ctx, connect.NewRequest(&teletypev1.ListHarnessesRequest{}))
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HARNESS\tSTATUS\tACCOUNT\tVERSION")
	var problems []string
	for _, h := range res.Msg.GetHarnesses() {
		status := "signed in"
		switch {
		case h.GetCli() == "":
			status = "not installed"
		case !h.GetSignedIn():
			status = "not signed in"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", h.GetName(), status, cmp.Or(h.GetAccount(), "-"), cmp.Or(h.GetVersion(), "-"))
		if !h.GetSignedIn() && h.GetProblem() != "" {
			problems = append(problems, h.GetName()+": "+h.GetProblem())
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(problems) > 0 {
		fmt.Println()
		for _, p := range problems {
			fmt.Println(p)
		}
	}
	return nil
}
