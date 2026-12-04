package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// echoModel calls shell once, then answers with the tool's output.
type echoModel struct{}

func (echoModel) Name() string { return "fake" }

func (echoModel) Stream(_ context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	for _, b := range last.Blocks {
		if b.Type == llm.BlockToolResult {
			return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "done: " + strings.TrimSpace(b.Text)}}}, Stop: llm.StopEndTurn}, nil
		}
	}
	// "post X" posts X to the board.
	if task, ok := strings.CutPrefix(last.Text(), "post "); ok {
		input, _ := json.Marshal(map[string]string{"to": "board", "task": task})
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockToolUse, ID: "p1", Name: "delegate", Input: input},
		}}, Stop: llm.StopToolUse}, nil
	}
	// "delegate X" hands X to @gpu.
	if task, ok := strings.CutPrefix(last.Text(), "delegate "); ok {
		input, _ := json.Marshal(map[string]string{"to": "gpu", "task": task})
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockToolUse, ID: "d1", Name: "delegate", Input: input},
		}}, Stop: llm.StopToolUse}, nil
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		{Type: llm.BlockToolUse, ID: "c1", Name: "shell", Input: json.RawMessage(`{"command":"echo from-the-server"}`)},
	}}, Stop: llm.StopToolUse}, nil
}

type meshNode struct {
	id     identity.NodeID
	kb     *kb.Store
	peers  *peer.Manager
	agents *agent.Manager
	api    teletypev1connect.AgentServiceClient
	inbox  teletypev1connect.ThreadServiceClient
	// threads is the node's thread service, for driving the board's dispatcher.
	threads *ThreadService
	// url is the node's local API (with the MCP bridge at MCPPath).
	url string
}

func startMeshNode(t *testing.T, seed byte, name string, caps []string, refuse bool) *meshNode {
	t.Helper()
	return startMeshNodeWith(t, meshOpts{seed: seed, name: name, caps: caps, refuse: refuse})
}

type meshOpts struct {
	seed   byte
	name   string
	caps   []string
	refuse bool
	// model defaults to echoModel; runbooks turns on automatic runbook distillation.
	model    llm.Provider
	runbooks bool
	// harness runs sessions on external harnesses (Claude Code).
	harness *harness.Host
	// maxRunning refuses board work while this many sessions are working.
	maxRunning int
	// routerModel helps pick who takes board posts; router is an extra provider for it.
	routerModel string
	router      llm.Provider
}

func startMeshNodeWith(t *testing.T, o meshOpts) *meshNode {
	t.Helper()
	seed, name, caps, refuse := o.seed, o.name, o.caps, o.refuse
	if o.model == nil {
		o.model = echoModel{}
	}
	dir := t.TempDir()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	state, err := network.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	peers, err := peer.New(peer.Config{
		Identity: ident, Store: store, State: state, Name: name, ListenAddr: "127.0.0.1:0",
		SyncInterval: time.Hour, DisableLAN: true, Capabilities: caps, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := agent.OpenStore(filepath.Join(dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	reg := llm.NewRegistry()
	reg.Add(o.model)
	if o.router != nil {
		reg.Add(o.router)
	}
	self := specialist.Node{ID: ident.ID(), Name: name, Capabilities: caps}
	// The API server starts first: harnesses reach the MCP bridge on its address.
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	var threads *ThreadService
	agents, err := agent.NewManager(agent.Config{
		RouterModel: o.routerModel,
		PostBoard: func(ctx context.Context, p agent.BoardPost) (string, error) {
			return threads.PostBoard(ctx, p)
		},
		Store: sessions, KB: store, Providers: reg, DefaultModel: "fake:m", WorkDir: dir, NodeName: name,
		OnAppend: peers.NotifyPeers, Self: self, Log: log,
		Remote: &PeerSessions{Peers: peers, Store: sessions}, DisableAutoRunbooks: !o.runbooks,
		Harness: o.harness, BridgeURL: srv.URL + MCPPath,
		Members: func(ctx context.Context) ([]specialist.Node, error) {
			nodes := []specialist.Node{self}
			mem, err := peers.Membership(ctx)
			if err != nil {
				return nodes, err
			}
			for _, m := range mem.Sorted() {
				if m.ID != ident.ID() {
					nodes = append(nodes, specialist.Node{ID: m.ID, Name: m.Name, Capabilities: m.Capabilities})
				}
			}
			return nodes, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	peers.Handle(teletypev1connect.NewAgentServiceHandler(&AgentService{Agents: agents, Self: ident.ID(), SelfName: name, ForPeers: true, RefuseRemote: refuse, MaxRunning: o.maxRunning}))
	if err := peers.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = peers.Run(ctx); close(done) }()

	agentSvc := &AgentService{Agents: agents, Self: ident.ID(), SelfName: name, Peers: peers, MaxRunning: o.maxRunning}
	mux.Handle(teletypev1connect.NewAgentServiceHandler(agentSvc))
	threads = &ThreadService{Agents: agentSvc, KB: store, OnAppend: peers.NotifyPeers, Log: log}
	mux.Handle(teletypev1connect.NewThreadServiceHandler(threads))
	boardDone := make(chan struct{})
	go func() { threads.RunBoard(ctx); close(boardDone) }()
	mux.Handle(MCPPath, NewMCP(agents))
	t.Cleanup(func() {
		srv.Close()
		agents.Close()
		cancel()
		<-done
		<-boardDone
		sessions.Close()
		store.Close()
	})
	return &meshNode{id: ident.ID(), kb: store, peers: peers, agents: agents, api: teletypev1connect.NewAgentServiceClient(srv.Client(), srv.URL), inbox: teletypev1connect.NewThreadServiceClient(srv.Client(), srv.URL), threads: threads, url: srv.URL}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRemoteSessions(t *testing.T) {
	ctx := context.Background()
	server := startMeshNode(t, 1, "server", []string{"gpu"}, false)
	laptop := startMeshNode(t, 2, "laptop", nil, false)

	code, _, err := server.peers.CreateInvite(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := laptop.peers.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the laptop to see the server's capabilities", func() bool {
		mem, _ := laptop.peers.Membership(ctx)
		m := mem.Members[server.id]
		return m != nil && slices.Contains(m.Capabilities, "gpu")
	})

	// A specialist defined on the laptop that only the server can run.
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "gpu", Requires: []string{"gpu"}},
	})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the specialist to reach the server", func() bool {
		_, ok, _ := specialist.Get(ctx, server.kb, "gpu")
		return ok
	})

	// Starting it on the laptop runs it on the server.
	res, err := laptop.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: "@gpu check the card"}))
	if err != nil {
		t.Fatal(err)
	}
	sess := res.Msg.GetSession()
	if sess.GetNodeId() != server.id.String() || sess.GetNodeName() != "server" || sess.GetOriginNode() != laptop.id.String() || sess.GetSpecialist() != "gpu" {
		t.Fatalf("session = %+v", sess)
	}

	// The laptop follows it, approves the shell call, and sees it finish.
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := laptop.api.Watch(wctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: sess.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	var answer string
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		if ev == nil {
			continue
		}
		if ev.GetKind() == teletypev1.EventKind_EVENT_KIND_TOOL_CALL && ev.GetDecision() == teletypev1.Decision_DECISION_ASK {
			if _, err := laptop.api.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: sess.GetId(), CallId: ev.GetCallId(), Approve: true})); err != nil {
				t.Fatal(err)
			}
		}
		if ev.GetKind() == teletypev1.EventKind_EVENT_KIND_ASSISTANT {
			answer = ev.GetText()
		}
		if ev.GetKind() == teletypev1.EventKind_EVENT_KIND_DONE || ev.GetKind() == teletypev1.EventKind_EVENT_KIND_ERROR {
			break
		}
	}
	stream.Close()
	if !strings.HasPrefix(answer, "done: from-the-server") {
		t.Fatalf("answer = %q (stream err %v)", answer, stream.Err())
	}

	// Both nodes list it: the laptop as a remote session, the server as one the laptop started.
	waitUntil(t, "the session to go idle in the laptop's list", func() bool {
		list, err := laptop.api.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{}))
		return err == nil && len(list.Msg.GetSessions()) == 1 && list.Msg.GetSessions()[0].GetNodeName() == "server" &&
			list.Msg.GetSessions()[0].GetStatus() == teletypev1.SessionStatus_SESSION_STATUS_IDLE
	})
	list, _ := server.api.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{}))
	if len(list.Msg.GetSessions()) != 1 || list.Msg.GetSessions()[0].GetOriginNode() != laptop.id.String() {
		t.Fatalf("server's sessions = %+v", list.Msg.GetSessions())
	}
	got, err := laptop.api.GetSession(ctx, connect.NewRequest(&teletypev1.GetSessionRequest{Id: sess.GetId()}))
	if err != nil || len(got.Msg.GetEvents()) < 5 {
		t.Fatalf("GetSession via the laptop = %v, %v", got, err)
	}

	// Over the peer link, the laptop only sees sessions it started, and can't edit specialists.
	own, err := server.api.CreateSession(ctx, connect.NewRequest(&teletypev1.CreateSessionRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	hc, base, err := laptop.peers.Dial(ctx, server.id)
	if err != nil {
		t.Fatal(err)
	}
	direct := teletypev1connect.NewAgentServiceClient(hc, base)
	if _, err := direct.GetSession(ctx, connect.NewRequest(&teletypev1.GetSessionRequest{Id: own.Msg.GetSession().GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("peer read of a local session: %v", err)
	}
	if _, err := direct.SendMessage(ctx, connect.NewRequest(&teletypev1.SendMessageRequest{SessionId: own.Msg.GetSession().GetId(), Text: "hi"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("peer send to a local session: %v", err)
	}
	peerList, _ := direct.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{}))
	if len(peerList.Msg.GetSessions()) != 1 || peerList.Msg.GetSessions()[0].GetId() != sess.GetId() {
		t.Fatalf("peer list = %+v", peerList.Msg.GetSessions())
	}
	if _, err := direct.DeleteSpecialist(ctx, connect.NewRequest(&teletypev1.DeleteSpecialistRequest{Id: "gpu"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("peer delete: %v", err)
	}

	// A specialist no node can run is refused with an explanation.
	laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "quantum", Requires: []string{"qpu"}},
	}))
	_, err = laptop.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: "@quantum factor 15"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "missing qpu") {
		t.Fatalf("unplaceable specialist: %v", err)
	}

	// A node with disable_remote_sessions answers with its refusal.
	vault := startMeshNode(t, 3, "vault", []string{"hsm"}, true)
	code, _, err = server.peers.CreateInvite(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := vault.peers.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the laptop to see the vault's capabilities", func() bool {
		laptop.peers.SyncAll(ctx) // what the periodic sync would do
		mem, _ := laptop.peers.Membership(ctx)
		m := mem.Members[vault.id]
		return m != nil && slices.Contains(m.Capabilities, "hsm")
	})
	laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "signer", Requires: []string{"hsm"}},
	}))
	_, err = laptop.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: "@signer sign the release"}))
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "disable_remote_sessions") {
		t.Fatalf("refusing node: %v", err)
	}
}

// meshPair joins b to a's network and waits until b sees a's capabilities.
func meshPair(t *testing.T, a, b *meshNode, capability string) {
	t.Helper()
	ctx := context.Background()
	code, _, err := a.peers.CreateInvite(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.peers.Join(ctx, code); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "capabilities to replicate", func() bool {
		mem, _ := b.peers.Membership(ctx)
		m := mem.Members[a.id]
		return m != nil && slices.Contains(m.Capabilities, capability)
	})
}

func TestRemoteDelegation(t *testing.T) {
	ctx := context.Background()
	server := startMeshNode(t, 1, "server", []string{"gpu"}, false)
	laptop := startMeshNode(t, 2, "laptop", nil, false)
	meshPair(t, server, laptop, "gpu")
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "gpu", Description: "The GPU box", Requires: []string{"gpu"}},
	})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the specialist to reach the server", func() bool {
		_, ok, _ := specialist.Get(ctx, server.kb, "gpu")
		return ok
	})

	// The laptop's general agent delegates to @gpu, which can only run on the server.
	res, err := laptop.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: "delegate check the card"}))
	if err != nil {
		t.Fatal(err)
	}
	parent := res.Msg.GetSession()
	if parent.GetNodeName() != "laptop" || parent.GetSpecialist() != "" {
		t.Fatalf("parent = %+v", parent)
	}

	// Everything is followed and approved from the laptop: the delegation itself, then
	// the shell call @gpu makes on the server.
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := laptop.api.Watch(wctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: parent.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	var answer, childID string
	var relayed *teletypev1.SessionEvent
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		if ev == nil {
			continue
		}
		switch ev.GetKind() {
		case teletypev1.EventKind_EVENT_KIND_DELEGATION:
			childID = ev.GetViaSession()
			if ev.GetViaNode() != "server" || ev.GetViaSpecialist() != "gpu" || ev.GetText() != "task" {
				t.Fatalf("delegation event = %+v", ev)
			}
		case teletypev1.EventKind_EVENT_KIND_TOOL_CALL:
			if ev.GetDecision() != teletypev1.Decision_DECISION_ASK {
				continue
			}
			if ev.GetViaSession() != "" {
				relayed = ev
			}
			if _, err := laptop.api.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: parent.GetId(), CallId: ev.GetCallId(), Approve: true})); err != nil {
				t.Fatal(err)
			}
		case teletypev1.EventKind_EVENT_KIND_ASSISTANT:
			if ev.GetViaSession() == "" {
				answer = ev.GetText()
			}
		}
		if k := ev.GetKind(); k == teletypev1.EventKind_EVENT_KIND_DONE || k == teletypev1.EventKind_EVENT_KIND_ERROR {
			break
		}
	}
	stream.Close()
	if relayed == nil || relayed.GetTool() != "shell" || relayed.GetViaNode() != "server" || relayed.GetCallId() != childID+"/c1" {
		t.Fatalf("relayed approval = %+v", relayed)
	}
	if !strings.HasPrefix(answer, "done: done: from-the-server") {
		t.Fatalf("answer = %q", answer)
	}

	// The delegated session ran on the server, for the laptop, recording its parent.
	waitUntil(t, "the delegated session in both lists", func() bool {
		list, err := laptop.api.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{}))
		if err != nil {
			return false
		}
		for _, s := range list.Msg.GetSessions() {
			if s.GetId() == childID {
				return s.GetNodeName() == "server" && s.GetOriginNode() == laptop.id.String() &&
					s.GetDelegation().GetParentSession() == parent.GetId() && s.GetDelegation().GetParentNode() == laptop.id.String()
			}
		}
		return false
	})
}
