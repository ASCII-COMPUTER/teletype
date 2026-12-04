package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// getThread fetches a thread with its messages and assignments.
func getThread(t *testing.T, n *meshNode, id string) *teletypev1.GetThreadResponse {
	t.Helper()
	res, err := n.inbox.GetThread(context.Background(), connect.NewRequest(&teletypev1.GetThreadRequest{Id: id}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func send(t *testing.T, n *meshNode, req *teletypev1.SendThreadRequest) *teletypev1.Thread {
	t.Helper()
	res, err := n.inbox.SendThread(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetThread()
}

func TestBoard(t *testing.T) {
	ctx := context.Background()
	server := startMeshNode(t, 1, "server", []string{"gpu"}, false)
	laptop := startMeshNode(t, 2, "laptop", nil, false)
	meshPair(t, server, laptop, "gpu")
	waitUntil(t, "the nodes to connect", func() bool {
		server.peers.SyncAll(ctx)
		laptop.peers.SyncAll(ctx)
		return laptop.peers.PeerStatus(server.id).Online && server.peers.PeerStatus(laptop.id).Online
	})
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "gpu", Requires: []string{"gpu"}, Description: "Trains models on the GPU card"},
	})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the specialist to reach the server", func() bool {
		_, ok, _ := specialist.Get(ctx, server.kb, "gpu")
		return ok
	})

	// With no addressee, it goes on the board, and the laptop's dispatcher gives it to
	// @gpu on the server, the only agent whose job fits.
	th := send(t, laptop, &teletypev1.SendThreadRequest{Text: "Retrain the model on the gpu card", From: "laptop"})
	if !th.GetTo().GetBoard() || th.GetTo().GetSpecialist() != "" {
		t.Fatalf("board post = %+v", th)
	}
	var picked *teletypev1.GetThreadResponse
	waitUntil(t, "the board to pick @gpu", func() bool {
		picked = getThread(t, laptop, th.GetId())
		return len(picked.GetAssignments()) == 1
	})
	a := picked.GetAssignments()[0]
	if a.GetBy() != "board" || a.GetSpecialist() != "gpu" || a.GetNodeName() != "server" || !strings.Contains(a.GetReason(), "its job fits") {
		t.Fatalf("pick = %+v", a)
	}
	if got := picked.GetThread(); got.GetAssigned().GetReason() != a.GetReason() || got.GetBox() == teletypev1.Box_BOX_BOARD {
		t.Fatalf("picked thread = %+v", got)
	}
	first := a.GetSessionId()
	waitUntil(t, "@gpu to wait for approval", func() bool {
		got, _ := only(t, laptop)
		return got != nil && got.GetBox() == teletypev1.Box_BOX_NEEDS_YOU
	})

	// Plain forwarding is refused while it works; reassigning stops @gpu and gives it
	// to the laptop's general agent.
	if _, err := laptop.inbox.ForwardThread(ctx, connect.NewRequest(&teletypev1.ForwardThreadRequest{Id: th.GetId(), NodeId: "laptop"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("forward while working: %v", err)
	}
	if _, err := laptop.inbox.ForwardThread(ctx, connect.NewRequest(&teletypev1.ForwardThreadRequest{Id: th.GetId(), NodeId: "laptop", Reassign: true})); err != nil {
		t.Fatal(err)
	}
	full := getThread(t, laptop, th.GetId())
	if as := full.GetAssignments(); len(as) != 2 || as[1].GetBy() != "reassign" || as[1].GetNodeName() != "laptop" || as[1].GetSpecialist() != "" {
		t.Fatalf("after reassign: %+v", as)
	}
	waitUntil(t, "@gpu's session to stop", func() bool {
		in, _, err := server.agents.Get(ctx, first)
		return err == nil && in.Status == agent.StatusIdle
	})

	// The board learned: a similar post now goes to the general agent.
	th2 := send(t, laptop, &teletypev1.SendThreadRequest{Text: "Retrain the other model on the gpu card"})
	waitUntil(t, "the second pick", func() bool {
		return len(getThread(t, laptop, th2.GetId()).GetAssignments()) == 1
	})
	a2 := getThread(t, laptop, th2.GetId()).GetAssignments()[0]
	if a2.GetSpecialist() != "" || a2.GetNodeName() != "laptop" || !strings.Contains(a2.GetReason(), "you gave it a similar post") {
		t.Fatalf("second pick = %+v", a2)
	}
}

func TestBoardWaitsForRoom(t *testing.T) {
	ctx := context.Background()
	laptop := startMeshNodeWith(t, meshOpts{seed: 2, name: "laptop", maxRunning: 1})

	// One session is working (waiting on an approval), so the laptop has no room.
	busy := send(t, laptop, &teletypev1.SendThreadRequest{Text: "look around", NodeId: "laptop"})
	post := send(t, laptop, &teletypev1.SendThreadRequest{Text: "tidy the logs"})
	waitUntil(t, "the post to wait for room", func() bool {
		got := getThread(t, laptop, post.GetId()).GetThread()
		return got.GetBox() == teletypev1.Box_BOX_BOARD && strings.HasPrefix(got.GetSummary(), "Waiting for a free agent")
	})
	res, err := laptop.inbox.ListThreads(ctx, connect.NewRequest(&teletypev1.ListThreadsRequest{Box: teletypev1.Box_BOX_BOARD}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.GetThreads()) != 1 || res.Msg.GetCounts().GetBoard() != 1 {
		t.Fatalf("board = %+v", res.Msg)
	}

	// A reply while it waits goes along with it.
	if _, err := laptop.inbox.ReplyThread(ctx, connect.NewRequest(&teletypev1.ReplyThreadRequest{Id: post.GetId(), Text: "keep a week of them"})); err != nil {
		t.Fatal(err)
	}

	// When the first session finishes, the post is picked up.
	drive(t, laptop.api, busy.GetSession().GetId(), "look around")
	waitUntil(t, "the first session to finish", func() bool { return laptop.agents.Active() == 0 })
	laptop.threads.Kick()
	waitUntil(t, "the post to be picked", func() bool {
		return len(getThread(t, laptop, post.GetId()).GetAssignments()) == 1
	})
	a := getThread(t, laptop, post.GetId()).GetAssignments()[0]
	if a.GetBy() != "board" || a.GetNodeName() != "laptop" || a.GetSpecialist() != "" || a.GetReason() == "" {
		t.Fatalf("pick = %+v", a)
	}
	_, events, err := laptop.agents.Get(ctx, a.GetSessionId())
	if err != nil || len(events) == 0 || !strings.Contains(events[0].Text, "tidy the logs") || !strings.Contains(events[0].Text, "keep a week of them") {
		t.Fatalf("picked session's first message: %+v, %v", events, err)
	}
}

func TestBoardPostByAgent(t *testing.T) {
	ctx := context.Background()
	laptop := startMeshNode(t, 2, "laptop", nil, false)

	// The agent posts work to the board with delegate {"to": "board"} (after approval).
	th := send(t, laptop, &teletypev1.SendThreadRequest{Text: "post check the backups every night", NodeId: "laptop"})
	drive(t, laptop.api, th.GetSession().GetId(), "post check the backups")

	res, err := laptop.inbox.ListThreads(ctx, connect.NewRequest(&teletypev1.ListThreadsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var posted *teletypev1.Thread
	for _, x := range res.Msg.GetThreads() {
		if x.GetId() != th.GetId() {
			posted = x
		}
	}
	if posted == nil || posted.GetPostedBySession() != th.GetSession().GetId() || posted.GetFrom() != "agent on laptop" ||
		posted.GetSubject() != "check the backups every night" || !posted.GetTo().GetBoard() {
		t.Fatalf("posted = %+v", posted)
	}
	waitUntil(t, "the post to be picked", func() bool {
		return len(getThread(t, laptop, posted.GetId()).GetAssignments()) == 1
	})
	a := getThread(t, laptop, posted.GetId()).GetAssignments()[0]
	_, events, err := laptop.agents.Get(ctx, a.GetSessionId())
	if err != nil || len(events) == 0 || !strings.HasPrefix(events[0].Text, "Another of the user's agents (agent on laptop) posted") {
		t.Fatalf("picked session's first message: %+v, %v", events, err)
	}
	// The poster was told where it went.
	full := getThread(t, laptop, th.GetId())
	if m := full.GetMessages(); len(m) != 2 || !strings.Contains(m[1].GetBody(), "Posted to the board as thread "+posted.GetId()[:8]) {
		t.Fatalf("poster's reply = %+v", m)
	}
}

// routerModel names the candidate whose line mentions want.
type routerModel struct{ want string }

func (routerModel) Name() string { return "router" }

func (r routerModel) Stream(_ context.Context, req llm.Request, _ func(llm.Event)) (*llm.Response, error) {
	answer := "none"
	for _, line := range strings.Split(req.Messages[0].Text(), "\n") {
		if num, rest, ok := strings.Cut(line, ". "); ok && strings.HasPrefix(rest, r.want+" ") {
			answer = fmt.Sprintf("%s: the router likes it", num)
		}
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: answer}}}, Stop: llm.StopEndTurn}, nil
}

func TestBoardRouter(t *testing.T) {
	ctx := context.Background()
	laptop := startMeshNodeWith(t, meshOpts{seed: 2, name: "laptop", router: routerModel{want: "@beta"}, routerModel: "router:small"})
	for _, s := range []*teletypev1.Specialist{{Id: "alpha", Description: "Writes docs"}, {Id: "beta", Description: "Fixes printers"}} {
		if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{Specialist: s})); err != nil {
			t.Fatal(err)
		}
	}
	post := send(t, laptop, &teletypev1.SendThreadRequest{Text: "sort out the thing in room 4"})
	waitUntil(t, "the post to be picked", func() bool {
		return len(getThread(t, laptop, post.GetId()).GetAssignments()) == 1
	})
	a := getThread(t, laptop, post.GetId()).GetAssignments()[0]
	if a.GetSpecialist() != "beta" || a.GetReason() != "the router likes it" {
		t.Fatalf("pick = %+v", a)
	}
}
