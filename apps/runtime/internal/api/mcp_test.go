package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/mcp"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// stdioClient drives mcp.Proxy the way `teletype mcp` is driven by an MCP client.
type stdioClient struct {
	t   *testing.T
	in  *io.PipeWriter
	out chan map[string]any
	id  int
}

func newStdioClient(t *testing.T, url string) *stdioClient {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &stdioClient{t: t, in: inW, out: make(chan map[string]any, 16)}
	go func() {
		mcp.Proxy(context.Background(), inR, outW, url, nil)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 1<<22)
		for sc.Scan() {
			var m map[string]any
			json.Unmarshal(sc.Bytes(), &m)
			c.out <- m
		}
		close(c.out)
	}()
	t.Cleanup(func() { inW.Close() })
	return c
}

// call sends a request; the response arrives on c.out.
func (c *stdioClient) call(method string, params any) int {
	c.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	fmt.Fprintf(c.in, "%s\n", b)
	return c.id
}

func (c *stdioClient) notify(method string) {
	fmt.Fprintf(c.in, `{"jsonrpc":"2.0","method":%q}`+"\n", method)
}

func (c *stdioClient) response(id int, timeout time.Duration) map[string]any {
	c.t.Helper()
	select {
	case m := <-c.out:
		if m["id"] != float64(id) {
			c.t.Fatalf("expected response %d, got %v", id, m)
		}
		if e, ok := m["error"]; ok {
			c.t.Fatalf("request %d failed: %v", id, e)
		}
		return m["result"].(map[string]any)
	case <-time.After(timeout):
		c.t.Fatalf("no response to %d", id)
	}
	return nil
}

func resultText(r map[string]any) string {
	return r["content"].([]any)[0].(map[string]any)["text"].(string)
}

// An MCP client on the laptop (say, the user's own Claude Code) gets the network's
// knowledge and team: it delegates to @gpu, which only the server can run, and the
// calls ask for approval in TELETYPE, where the client's session shows up.
func TestMCPBridgeDelegatesAcrossNodes(t *testing.T) {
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

	c := newStdioClient(t, laptop.url+MCPPath)
	init := c.response(c.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "claude-code", "version": "2.0"},
	}), 5*time.Second)
	if ins, _ := init["instructions"].(string); !strings.Contains(ins, "- @gpu: The GPU box (runs on server)") {
		t.Fatalf("instructions = %q", ins)
	}
	c.notify("notifications/initialized")
	tools := c.response(c.call("tools/list", nil), 5*time.Second)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "delegate,kb_record,kb_search,memory_save" {
		t.Fatalf("tools = %v", names)
	}
	// Connecting doesn't make a session; using a tool does.
	if res, _ := laptop.api.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{})); len(res.Msg.GetSessions()) != 0 {
		t.Fatalf("sessions before any call: %v", res.Msg.GetSessions())
	}

	id := c.call("tools/call", map[string]any{"name": "delegate", "arguments": map[string]any{"to": "gpu", "task": "check the card"}})

	// Approve from the laptop, as the web UI would: the delegation, then @gpu's shell call.
	var session *teletypev1.Session
	waitUntil(t, "the client's session", func() bool {
		res, _ := laptop.api.ListSessions(ctx, connect.NewRequest(&teletypev1.ListSessionsRequest{}))
		for _, s := range res.Msg.GetSessions() {
			if s.GetModel() == "mcp:claude-code" {
				session = s
			}
		}
		return session != nil
	})
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := laptop.api.Watch(wctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: session.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	approved := 0
	for approved < 2 && stream.Receive() {
		ev := stream.Msg().GetEvent()
		if ev.GetKind() == teletypev1.EventKind_EVENT_KIND_TOOL_CALL && ev.GetDecision() == teletypev1.Decision_DECISION_ASK {
			if _, err := laptop.api.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: session.GetId(), CallId: ev.GetCallId(), Approve: true})); err != nil {
				t.Fatal(err)
			}
			approved++
		}
	}
	if approved != 2 {
		t.Fatalf("approved %d calls: %v", approved, stream.Err())
	}
	if got := resultText(c.response(id, 15*time.Second)); !strings.HasPrefix(got, "done: from-the-server") {
		t.Fatalf("delegate result = %q", got)
	}
}

func TestMCPBridgeRefusesUnplaceableSpecialist(t *testing.T) {
	laptop := startMeshNode(t, 2, "laptop", nil, false)
	ctx := context.Background()
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "gpu", Requires: []string{"gpu"}},
	})); err != nil {
		t.Fatal(err)
	}
	c := newStdioClient(t, laptop.url+MCPPath+"?specialist=gpu")
	c.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": "x"}})
	select {
	case m := <-c.out:
		e, _ := m["error"].(map[string]any)
		if msg, _ := e["message"].(string); !strings.Contains(msg, "@gpu can't run on this node") {
			t.Fatalf("initialize = %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no response")
	}
}
