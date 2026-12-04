package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
)

func threadClient() teletypev1connect.ThreadServiceClient {
	return teletypev1connect.NewThreadServiceClient(streamClient, apiAddr())
}

var boxNames = map[string]teletypev1.Box{
	"inbox":   teletypev1.Box_BOX_INBOX,
	"needs":   teletypev1.Box_BOX_NEEDS_YOU,
	"working": teletypev1.Box_BOX_WORKING,
	"done":    teletypev1.Box_BOX_DONE,
	"board":   teletypev1.Box_BOX_BOARD,
}

func boxLabel(b teletypev1.Box) string {
	switch b {
	case teletypev1.Box_BOX_NEEDS_YOU:
		return "needs you"
	case teletypev1.Box_BOX_WORKING:
		return "working"
	case teletypev1.Box_BOX_DONE:
		return "done"
	case teletypev1.Box_BOX_BOARD:
		return "board"
	}
	return "inbox"
}

// agentLabel says who works on a thread: "@ops on server", "agent on laptop", or
// "the board" for a post nobody has picked up.
func agentLabel(t *teletypev1.Thread) string {
	s := t.GetSession()
	if s == nil && t.GetTo().GetBoard() {
		return "the board"
	}
	who := cmp.Or(s.GetSpecialist(), t.GetTo().GetSpecialist())
	if who == "" {
		who = "agent"
	} else {
		who = "@" + who
	}
	if n := cmp.Or(s.GetNodeName(), t.GetTo().GetNodeName()); n != "" {
		who += " on " + n
	}
	return who
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func shortID(id string) string { return id[:min(8, len(id))] }

// runInbox lists threads: everything not done by default.
func runInbox(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("inbox", flag.ExitOnError)
	all := fs.Bool("all", false, "include done threads")
	box := fs.String("box", "", "only one box: inbox, needs, working, board or done")
	_ = fs.Parse(args)
	req := &teletypev1.ListThreadsRequest{}
	if *box != "" {
		b, ok := boxNames[*box]
		if !ok {
			return fmt.Errorf("unknown box %q (inbox, needs, working, board, done)", *box)
		}
		req.Box = b
	}
	res, err := threadClient().ListThreads(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	c := res.Msg.GetCounts()
	fmt.Printf("%d need you · %d working · %d on the board · %d in the inbox (%d unread) · %d done\n\n", c.GetNeedsYou(), c.GetWorking(), c.GetBoard(), c.GetInbox(), c.GetUnread(), c.GetDone())
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	shown := 0
	// What needs you comes first, as at the top of the inbox elsewhere.
	threads := res.Msg.GetThreads()
	slices.SortStableFunc(threads, func(a, b *teletypev1.Thread) int {
		needs := func(t *teletypev1.Thread) int {
			if t.GetBox() == teletypev1.Box_BOX_NEEDS_YOU {
				return 0
			}
			return 1
		}
		return cmp.Compare(needs(a), needs(b))
	})
	for _, t := range threads {
		if t.GetBox() == teletypev1.Box_BOX_DONE && !*all && *box == "" {
			continue
		}
		mark := " "
		if t.GetUnread() {
			mark = "•"
		}
		fmt.Fprintf(tw, "%s %s\t%s\t%s\t%s\t%s\t%s\n", mark, shortID(t.GetId()), boxLabel(t.GetBox()), agentLabel(t), ago(t.GetUpdatedAt().AsTime()),
			clip(t.GetSubject()), clip(t.GetSummary()))
		shown++
	}
	if shown == 0 {
		fmt.Println("Nothing here. Send something with `teletype send \"...\"`.")
		return nil
	}
	return tw.Flush()
}

// findThread resolves a thread ID or a unique prefix of one.
func findThread(ctx context.Context, c teletypev1connect.ThreadServiceClient, prefix string) (*teletypev1.Thread, error) {
	res, err := c.ListThreads(ctx, connect.NewRequest(&teletypev1.ListThreadsRequest{Limit: 1000}))
	if err != nil {
		return nil, err
	}
	var found *teletypev1.Thread
	for _, t := range res.Msg.GetThreads() {
		if strings.HasPrefix(t.GetId(), prefix) {
			if found != nil {
				return nil, fmt.Errorf("%q matches more than one thread; give more of the ID", prefix)
			}
			found = t
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no thread %q (see `teletype inbox --all`)", prefix)
	}
	return found, nil
}

// address splits "[@specialist] text" and a --to node into an address.
func address(text string) (spec, rest string) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "@") {
		id, after, _ := strings.Cut(text[1:], " ")
		return id, strings.TrimSpace(after)
	}
	return "", text
}

// runSend starts a thread.
func runSend(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	to := fs.String("to", "", "node to run on (name or ID); with no node or @specialist, it goes to the board")
	workdir := fs.String("workdir", "", "working directory on that node")
	model := fs.String("model", "", "model as provider:model")
	wait := fs.Bool("wait", false, "follow the agent's work until it replies")
	_ = fs.Parse(args)
	spec, text := address(strings.Join(fs.Args(), " "))
	if text == "" {
		return errors.New(`usage: teletype send [--to NODE] [--wait] [@specialist] "message"  (no NODE or @specialist: the board)`)
	}
	res, err := threadClient().SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{
		Text: text, Specialist: spec, NodeId: *to, Workdir: *workdir, Model: *model, From: "cli",
	}))
	if err != nil {
		return err
	}
	t := res.Msg.GetThread()
	if t.GetBox() == teletypev1.Box_BOX_NEEDS_YOU && t.GetSession() == nil {
		return fmt.Errorf("thread %s: %s", shortID(t.GetId()), t.GetSummary())
	}
	if t.GetBox() == teletypev1.Box_BOX_BOARD {
		fmt.Printf("Posted to the board (thread %s). The best free agent will pick it up.\n", shortID(t.GetId()))
	} else {
		fmt.Printf("Sent to %s (thread %s).\n", agentLabel(t), shortID(t.GetId()))
	}
	if !*wait {
		fmt.Println("The reply will land in `teletype inbox`.")
		return nil
	}
	if t.GetSession() == nil {
		if t, err = waitForPick(ctx, t.GetId()); err != nil {
			return err
		}
	}
	return newChatUI().follow(ctx, t.GetSession().GetId(), nil)
}

// waitForPick waits until the board's dispatcher gives a thread to an agent.
func waitForPick(ctx context.Context, id string) (*teletypev1.Thread, error) {
	c := threadClient()
	said := ""
	for {
		res, err := c.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: id}))
		if err != nil {
			return nil, err
		}
		t := res.Msg.GetThread()
		if t.GetSession() != nil {
			fmt.Printf("Picked %s: %s\n", agentLabel(t), t.GetAssigned().GetReason())
			return t, nil
		}
		if t.GetBox() != teletypev1.Box_BOX_BOARD {
			return nil, fmt.Errorf("thread %s left the board without an agent (%s)", shortID(id), boxLabel(t.GetBox()))
		}
		if s := t.GetSummary(); s != said {
			fmt.Println(s)
			said = s
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// runReply continues a thread.
func runReply(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("reply", flag.ExitOnError)
	wait := fs.Bool("wait", false, "follow the agent's work until it replies")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		return errors.New(`usage: teletype reply [--wait] THREAD "message"`)
	}
	c := threadClient()
	t, err := findThread(ctx, c, fs.Arg(0))
	if err != nil {
		return err
	}
	text := strings.Join(fs.Args()[1:], " ")
	reply := func(ctx context.Context) error {
		_, err := c.ReplyThread(ctx, connect.NewRequest(&teletypev1.ReplyThreadRequest{Id: t.GetId(), Text: text, From: "cli"}))
		return err
	}
	sess := t.GetSession().GetId()
	if !*wait || sess == "" {
		if err := reply(ctx); err != nil {
			return err
		}
		fmt.Printf("Replied to %s.\n", agentLabel(t))
		return nil
	}
	// Show only the new turn: start after the session's latest event.
	u := newChatUI()
	got, err := u.client.GetSession(ctx, connect.NewRequest(&teletypev1.GetSessionRequest{Id: sess}))
	if err != nil {
		return err
	}
	if evs := got.Msg.GetEvents(); len(evs) > 0 {
		u.lastSeq = evs[len(evs)-1].GetSeq()
	}
	return u.follow(ctx, sess, reply)
}

// runOpen shows a thread's messages and marks it read.
func runOpen(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: teletype open THREAD")
	}
	c := threadClient()
	t, err := findThread(ctx, c, args[0])
	if err != nil {
		return err
	}
	res, err := c.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: t.GetId()}))
	if err != nil {
		return err
	}
	u := newChatUI()
	t = res.Msg.GetThread()
	fmt.Println(u.paint(cyan, t.GetSubject()))
	fmt.Println(u.paint(dim, fmt.Sprintf("%s · %s · %s", shortID(t.GetId()), boxLabel(t.GetBox()), agentLabel(t))))
	if a := t.GetAssigned(); a.GetBy() == "board" && a.GetReason() != "" {
		fmt.Println(u.paint(dim, "Picked from the board: "+a.GetReason()))
	}
	for i, m := range res.Msg.GetMessages() {
		who := "you"
		if i == 0 && t.GetPostedBySession() != "" {
			who = t.GetFrom()
		}
		if m.GetRole() == "agent" {
			who = "agent"
			if m.GetSpecialist() != "" {
				who = "@" + m.GetSpecialist()
			}
			if m.GetNodeName() != "" {
				who += " on " + m.GetNodeName()
			}
		}
		fmt.Printf("\n%s\n%s\n", u.paint(dim, fmt.Sprintf("— %s, %s", who, m.GetTime().AsTime().Local().Format("Jan 2 15:04"))), strings.TrimSpace(m.GetBody()))
	}
	switch t.GetBox() {
	case teletypev1.Box_BOX_WORKING:
		fmt.Println(u.paint(dim, "\n… working: "+t.GetSummary()))
	case teletypev1.Box_BOX_BOARD:
		fmt.Println(u.paint(dim, "\n… "+t.GetSummary()))
	}
	if t.GetUnread() {
		_, err = c.SetThreadState(ctx, connect.NewRequest(&teletypev1.SetThreadStateRequest{Id: t.GetId(), Read: new(true)}))
	}
	return err
}

// runDone marks threads done (or not, with --undo).
func runDone(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("done", flag.ExitOnError)
	undo := fs.Bool("undo", false, "move back to the inbox")
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("usage: teletype done [--undo] THREAD...")
	}
	c := threadClient()
	for _, id := range fs.Args() {
		t, err := findThread(ctx, c, id)
		if err != nil {
			return err
		}
		if _, err := c.SetThreadState(ctx, connect.NewRequest(&teletypev1.SetThreadStateRequest{Id: t.GetId(), Done: new(!*undo)})); err != nil {
			return err
		}
	}
	return nil
}

// runForward hands a thread to another agent.
func runForward(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("forward", flag.ExitOnError)
	to := fs.String("to", "", "node to run on (name or ID)")
	reassign := fs.Bool("reassign", false, "stop the agent working on it now, if any (the board learns from it)")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New(`usage: teletype forward [--to NODE] [--reassign] THREAD [@specialist] ["note"]`)
	}
	c := threadClient()
	t, err := findThread(ctx, c, fs.Arg(0))
	if err != nil {
		return err
	}
	spec, note := address(strings.Join(fs.Args()[1:], " "))
	if spec == "" && *to == "" {
		return errors.New("forward to whom? Give @specialist and/or --to NODE")
	}
	res, err := c.ForwardThread(ctx, connect.NewRequest(&teletypev1.ForwardThreadRequest{Id: t.GetId(), Specialist: spec, NodeId: *to, Note: note, From: "cli", Reassign: *reassign}))
	if err != nil {
		return err
	}
	verb := "Forwarded"
	if *reassign {
		verb = "Reassigned"
	}
	fmt.Printf("%s to %s.\n", verb, agentLabel(res.Msg.GetThread()))
	return nil
}
