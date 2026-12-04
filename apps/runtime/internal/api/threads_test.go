package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// drive follows a session's turn that starts with a user message containing marker,
// approving every tool call that asks, until the turn ends.
func drive(t *testing.T, c teletypev1connect.AgentServiceClient, id, marker string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	stream, err := c.Watch(ctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: id}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	started := false
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		switch {
		case ev == nil:
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_USER:
			started = strings.Contains(ev.GetText(), marker)
		case !started:
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_TOOL_CALL && ev.GetDecision() == teletypev1.Decision_DECISION_ASK:
			if _, err := c.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: id, CallId: ev.GetCallId(), Approve: true})); err != nil {
				t.Fatal(err)
			}
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_DONE, ev.GetKind() == teletypev1.EventKind_EVENT_KIND_ERROR:
			return
		}
	}
	t.Fatalf("the session's stream ended: %v", stream.Err())
}

// only returns the inbox's single thread, or nil.
func only(t *testing.T, n *meshNode) (*teletypev1.Thread, *teletypev1.BoxCounts) {
	t.Helper()
	res, err := n.inbox.ListThreads(context.Background(), connect.NewRequest(&teletypev1.ListThreadsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.GetThreads()) != 1 {
		return nil, res.Msg.GetCounts()
	}
	return res.Msg.GetThreads()[0], res.Msg.GetCounts()
}

func TestThreads(t *testing.T) {
	ctx := context.Background()
	server := startMeshNode(t, 1, "server", []string{"gpu"}, false)
	laptop := startMeshNode(t, 2, "laptop", nil, false)
	desk := startMeshNode(t, 3, "desk", nil, false)
	meshPair(t, server, laptop, "gpu")
	meshPair(t, server, desk, "gpu")
	waitUntil(t, "the nodes to connect", func() bool {
		for _, n := range []*meshNode{server, laptop, desk} {
			n.peers.SyncAll(ctx)
		}
		return desk.peers.PeerStatus(server.id).Online && laptop.peers.PeerStatus(desk.id).Online && desk.peers.PeerStatus(laptop.id).Online
	})
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "gpu", Requires: []string{"gpu"}},
	})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the specialist to reach the server", func() bool {
		_, ok, _ := specialist.Get(ctx, server.kb, "gpu")
		return ok
	})

	// The laptop sends a thread to @gpu, which runs on the server.
	sent, err := laptop.inbox.SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{Text: "Check the card\nand report back", Specialist: "@gpu", From: "laptop"}))
	if err != nil {
		t.Fatal(err)
	}
	th := sent.Msg.GetThread()
	if th.GetSubject() != "Check the card" || th.GetSession().GetNodeName() != "server" || th.GetSession().GetThreadId() != th.GetId() || th.GetTo().GetSpecialist() != "gpu" {
		t.Fatalf("sent thread = %+v", th)
	}
	sessID := th.GetSession().GetId()

	// The desk, which didn't send it, sees it blocked on an approval, and approves it.
	waitUntil(t, "the desk to see the thread need the user", func() bool {
		got, counts := only(t, desk)
		return got != nil && got.GetBox() == teletypev1.Box_BOX_NEEDS_YOU && got.GetLive() && counts.GetNeedsYou() == 1
	})
	drive(t, desk.api, sessID, "Check the card")

	// The reply lands in every inbox, unread, with a summary.
	waitUntil(t, "the reply in the laptop's inbox", func() bool {
		got, counts := only(t, laptop)
		return got != nil && got.GetBox() == teletypev1.Box_BOX_INBOX && got.GetUnread() && counts.GetUnread() == 1 &&
			strings.HasPrefix(got.GetSummary(), "done: from-the-server") && got.GetOutcome() == "done"
	})
	full, err := laptop.inbox.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: th.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	msgs := full.Msg.GetMessages()
	if len(msgs) != 2 || msgs[0].GetRole() != "user" || msgs[0].GetFrom() != "laptop" ||
		msgs[1].GetRole() != "agent" || msgs[1].GetNodeName() != "server" || msgs[1].GetSpecialist() != "gpu" || msgs[1].GetSessionId() != sessID {
		t.Fatalf("messages = %+v", msgs)
	}
	if as := full.Msg.GetAssignments(); len(as) != 1 || as[0].GetBy() != "send" || as[0].GetSessionId() != sessID {
		t.Fatalf("assignments = %+v", as)
	}

	// Read on the desk is read everywhere; done moves it to Done.
	if _, err := desk.inbox.SetThreadState(ctx, connect.NewRequest(&teletypev1.SetThreadStateRequest{Id: th.GetId(), Read: new(true)})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the laptop to see it read", func() bool {
		got, _ := only(t, laptop)
		return got != nil && !got.GetUnread()
	})
	if _, err := laptop.inbox.SetThreadState(ctx, connect.NewRequest(&teletypev1.SetThreadStateRequest{Id: th.GetId(), Done: new(true), Pinned: new(true)})); err != nil {
		t.Fatal(err)
	}
	if got, counts := only(t, laptop); got.GetBox() != teletypev1.Box_BOX_DONE || !got.GetPinned() || counts.GetDone() != 1 || counts.GetInbox() != 0 {
		t.Fatalf("after done: %+v %+v", got, counts)
	}

	// A reply reopens it and continues the same session (driven from the laptop).
	if _, err := laptop.inbox.ReplyThread(ctx, connect.NewRequest(&teletypev1.ReplyThreadRequest{Id: th.GetId(), Text: "once more"})); err != nil {
		t.Fatal(err)
	}
	if got, _ := only(t, laptop); got.GetBox() == teletypev1.Box_BOX_DONE {
		t.Fatalf("still done after a reply: %+v", got)
	}
	// While it works, another reply is refused.
	if _, err := laptop.inbox.ReplyThread(ctx, connect.NewRequest(&teletypev1.ReplyThreadRequest{Id: th.GetId(), Text: "and again"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("reply while working: %v", err)
	}
	drive(t, laptop.api, sessID, "once more")
	waitUntil(t, "the second reply", func() bool {
		got, _ := only(t, laptop)
		return got != nil && got.GetBox() == teletypev1.Box_BOX_INBOX && got.GetUnread() && got.GetMessageCount() == 4
	})

	// Forwarding hands it to the desk's general agent, with the thread as context.
	fwd, err := laptop.inbox.ForwardThread(ctx, connect.NewRequest(&teletypev1.ForwardThreadRequest{Id: th.GetId(), NodeId: "desk", Note: "double-check this"}))
	if err != nil {
		t.Fatal(err)
	}
	newSess := fwd.Msg.GetThread().GetSession()
	if newSess.GetNodeName() != "desk" || newSess.GetId() == sessID || newSess.GetSpecialist() != "" {
		t.Fatalf("forwarded to %+v", newSess)
	}
	desk2, _, err := desk.agents.Get(ctx, newSess.GetId())
	if err != nil || desk2.Thread != th.GetId() {
		t.Fatalf("desk session = %+v, %v", desk2, err)
	}
	drive(t, desk.api, newSess.GetId(), "double-check this")
	waitUntil(t, "the desk's reply in the laptop's inbox", func() bool {
		full, err := laptop.inbox.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: th.GetId()}))
		if err != nil {
			return false
		}
		m := full.Msg.GetMessages()
		return len(m) == 6 && m[4].GetBody() == "double-check this" && m[5].GetNodeName() == "desk" && len(full.Msg.GetAssignments()) == 2
	})
}

func TestThreadErrors(t *testing.T) {
	ctx := context.Background()
	laptop := startMeshNode(t, 2, "laptop", nil, false)

	if _, err := laptop.inbox.SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{Text: "  "})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty: %v", err)
	}
	if _, err := laptop.inbox.SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{Text: "hi", NodeId: "nowhere"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown node: %v", err)
	}
	if _, err := laptop.inbox.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing: %v", err)
	}

	// A specialist no node can run: the thread records the failure and needs the user.
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "tpu", Requires: []string{"tpu"}},
	})); err != nil {
		t.Fatal(err)
	}
	res, err := laptop.inbox.SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{Text: "train it", Specialist: "tpu"}))
	if err != nil {
		t.Fatal(err)
	}
	th := res.Msg.GetThread()
	if th.GetBox() != teletypev1.Box_BOX_NEEDS_YOU || th.GetOutcome() != "error" || !strings.HasPrefix(th.GetSummary(), "Not delivered") || th.GetSession() != nil {
		t.Fatalf("undeliverable thread = %+v", th)
	}

	// Sent to this node by name, it runs here.
	res, err = laptop.inbox.SendThread(ctx, connect.NewRequest(&teletypev1.SendThreadRequest{Text: "look around", NodeId: "LAPTOP"}))
	if err != nil {
		t.Fatal(err)
	}
	th = res.Msg.GetThread()
	if th.GetTo().GetNodeName() != "laptop" || th.GetSession().GetNodeName() != "laptop" || !th.GetLive() {
		t.Fatalf("local thread = %+v", th)
	}
	drive(t, laptop.api, th.GetSession().GetId(), "look around")
	waitUntil(t, "the local reply", func() bool {
		got, err := laptop.inbox.GetThread(ctx, connect.NewRequest(&teletypev1.GetThreadRequest{Id: th.GetId()}))
		return err == nil && len(got.Msg.GetMessages()) == 2 && got.Msg.GetThread().GetBox() == teletypev1.Box_BOX_INBOX
	})

	// Only the Inbox box.
	list, err := laptop.inbox.ListThreads(ctx, connect.NewRequest(&teletypev1.ListThreadsRequest{Box: teletypev1.Box_BOX_INBOX}))
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Msg.GetThreads()) != 1 || list.Msg.GetCounts().GetNeedsYou() != 1 || list.Msg.GetCounts().GetInbox() != 1 {
		t.Fatalf("inbox = %+v", list.Msg)
	}
}
