package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
)

const deployCmd = "docker compose -f /srv/acme/compose.yml up -d"

// opsModel stands in for a real model in the end-to-end demo: it deploys acme when
// asked, distills runbooks, and answers questions by searching the knowledge base.
type opsModel struct {
	mu      sync.Mutex
	systems []string
}

func (*opsModel) Name() string { return "fake" }

func reply(blocks ...llm.Block) *llm.Response {
	stop := llm.StopEndTurn
	for _, b := range blocks {
		if b.Type == llm.BlockToolUse {
			stop = llm.StopToolUse
		}
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: blocks}, Stop: stop}
}

func call(name string, input any) llm.Block {
	b, _ := json.Marshal(input)
	return llm.Block{Type: llm.BlockToolUse, ID: "call-" + name, Name: name, Input: b}
}

func say(text string) llm.Block { return llm.Block{Type: llm.BlockText, Text: text} }

func (m *opsModel) Stream(_ context.Context, req llm.Request, _ func(llm.Event)) (*llm.Response, error) {
	m.mu.Lock()
	m.systems = append(m.systems, req.System)
	m.mu.Unlock()
	first := req.Messages[0].Text()

	// Distillation: turn the deployment transcript into a runbook.
	if strings.Contains(req.System, "into a runbook") {
		if !strings.Contains(first, deployCmd) {
			return reply(say(`{"action":"skip","reason":"nothing was deployed"}`)), nil
		}
		rb, _ := json.Marshal(map[string]any{"action": "save", "runbook": runbook.Runbook{
			ID: "deploy-acme", Title: "Deploy acme to the home server",
			Summary:   "acme runs as the acme-web container on server, started with docker compose.",
			AppliesTo: []string{"project:acme", "host:server"},
			Steps:     []runbook.Step{{Do: "Start or update the containers", Run: deployCmd, On: "server"}},
			Verify:    []string{"curl http://server:8080/health"},
		}})
		return reply(say("```json\n" + string(rb) + "\n```")), nil
	}

	var results []string
	for _, msg := range req.Messages {
		for _, b := range msg.Blocks {
			if b.Type == llm.BlockToolResult {
				results = append(results, b.Text)
			}
		}
	}
	switch {
	case strings.HasPrefix(first, "deploy acme"):
		switch len(results) {
		case 0:
			return reply(say("Deploying."), call("shell", map[string]string{"command": "echo '" + deployCmd + ": acme-web started'"})), nil
		case 1:
			return reply(call("kb_record", map[string]any{"kind": "service.deployed", "data": map[string]string{
				"project": "acme", "service": "acme-web", "host": "server", "how": deployCmd, "url": "http://server:8080",
			}})), nil
		}
		return reply(say("Deployed acme on server.")), nil
	case strings.HasPrefix(first, "how is"):
		if len(results) == 0 {
			return reply(call("kb_search", map[string]string{"query": "acme deploy"})), nil
		}
		return reply(say("From the knowledge base:\n" + results[0])), nil
	}
	return reply(say("ok")), nil
}

// converse starts a session, approves everything it asks, and returns its answer and
// event kinds once the turn is done.
func converse(t *testing.T, n *meshNode, text string) (string, *teletypev1.Session) {
	t.Helper()
	ctx := context.Background()
	res, err := n.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: text}))
	if err != nil {
		t.Fatal(err)
	}
	sess := res.Msg.GetSession()
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := n.api.Watch(wctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: sess.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var answer string
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		switch {
		case ev == nil:
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_TOOL_CALL && ev.GetDecision() == teletypev1.Decision_DECISION_ASK:
			if _, err := n.api.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: sess.GetId(), CallId: ev.GetCallId(), Approve: true})); err != nil {
				t.Fatal(err)
			}
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_ASSISTANT:
			answer = ev.GetText()
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_ERROR:
			t.Fatalf("session failed: %s", ev.GetText())
		case ev.GetKind() == teletypev1.EventKind_EVENT_KIND_DONE:
			return answer, sess
		}
	}
	t.Fatalf("watch ended: %v", stream.Err())
	return "", nil
}

// TestDemoNewNodeKnowsHowProjectIsDeployed is the first end-to-end demo: a node that
// just joined the network answers "how is project X deployed?" from what another node
// recorded while deploying it.
func TestDemoNewNodeKnowsHowProjectIsDeployed(t *testing.T) {
	ctx := context.Background()
	server := startMeshNodeWith(t, meshOpts{seed: 1, name: "server", model: &opsModel{}, runbooks: true})

	// 1. The server deploys acme. Along the way the agent records the deployment as a
	//    fact, and when the turn ends the node distills a runbook from the session.
	if answer, _ := converse(t, server, "deploy acme to this server"); answer != "Deployed acme on server." {
		t.Fatalf("deploy answer = %q", answer)
	}
	waitUntil(t, "the runbook to be distilled", func() bool {
		_, ok, _ := runbook.Get(ctx, server.kb, "deploy-acme")
		return ok
	})

	// 2. A new machine joins the network and syncs the knowledge base.
	model := &opsModel{}
	newbie := startMeshNodeWith(t, meshOpts{seed: 3, name: "newbie", model: model})
	meshPairNoCaps(t, server, newbie)
	waitUntil(t, "the runbook to reach the new node", func() bool {
		_, ok, _ := runbook.Get(ctx, newbie.kb, "deploy-acme")
		return ok
	})

	// 3. Asked how acme is deployed, the new node's agent knows a runbook exists, finds
	//    it and the recorded fact, and answers from them.
	answer, _ := converse(t, newbie, "how is project acme deployed?")
	for _, want := range []string{"Deploy acme to the home server", deployCmd, `"kind": "service.deployed"`, `"kind": "runbook"`} {
		if !strings.Contains(answer, want) {
			t.Errorf("the answer is missing %q:\n%s", want, answer)
		}
	}
	if strings.Contains(answer, "agent.tool_call") {
		t.Errorf("search results include the audit log:\n%s", answer)
	}
	model.mu.Lock()
	system := model.systems[0]
	model.mu.Unlock()
	if !strings.Contains(system, "- deploy-acme: Deploy acme to the home server [project:acme, host:server]") {
		t.Errorf("the system prompt doesn't list the runbook:\n%s", system)
	}

	// The runbook says where it came from.
	list, err := newbie.api.ListRunbooks(ctx, connect.NewRequest(&teletypev1.ListRunbooksRequest{Query: "acme"}))
	if err != nil || len(list.Msg.GetRunbooks()) != 1 {
		t.Fatalf("runbooks = %v, %v", list, err)
	}
	if rb := list.Msg.GetRunbooks()[0]; rb.GetSourceNodeName() != "server" || !strings.Contains(rb.GetMarkdown(), "## Steps") {
		t.Fatalf("runbook = %+v", rb)
	}
}

// meshPairNoCaps joins b to a's network and waits until b is a member.
func meshPairNoCaps(t *testing.T, a, b *meshNode) {
	t.Helper()
	ctx := context.Background()
	code, _, err := a.peers.CreateInvite(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.peers.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
}
