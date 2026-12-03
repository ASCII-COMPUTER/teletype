package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness/harnesstest"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/mcp"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// bridgeCall makes one tool call on TELETYPE's MCP bridge the way Claude Code does
// in a harness session: over HTTP, with its turn's bearer token.
func bridgeCall(srv *harness.MCPServer, tool, args string) (string, error) {
	post := func(session, body string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+srv.Token)
		if session != "" {
			req.Header.Set(mcp.SessionHeader, session)
		}
		return http.DefaultClient.Do(req)
	}
	res, err := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2.1"}}}`)
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	session := res.Header.Get(mcp.SessionHeader)
	if session == "" {
		return "", fmt.Errorf("initialize: %s %s", res.Status, body)
	}
	if res, err = post(session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		return "", err
	}
	res.Body.Close()
	res, err = post(session, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
		Error *struct{ Message string }
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Error != nil || out.Result.IsError || len(out.Result.Content) == 0 {
		return "", fmt.Errorf("tools/call: %+v", out)
	}
	return out.Result.Content[0].Text, nil
}

// A specialist on Claude Code, started from the laptop, runs on the server (the node
// with Claude Code). Its Claude Code reads the knowledge base through the bridge,
// and its shell command waits for the user's approval, which the laptop gives.
func TestHarnessSpecialistAcrossNodes(t *testing.T) {
	ctx := context.Background()
	var token *harness.MCPServer
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		token = s.MCP
		c.Send(harness.Message{Type: "ready", Session: "cc-1", Model: "claude-test"})
		c.Ask("m1", "mcp__teletype__kb_search", `{"query":"nginx"}`)
		known, err := bridgeCall(s.MCP, "kb_search", `{"query":"nginx"}`)
		if err != nil {
			c.Send(harness.Message{Type: "error", Text: err.Error()})
			return
		}
		c.Send(harness.Message{Type: "tool_result", ID: "m1", Text: known})
		if d, _ := c.Ask("t1", "Bash", `{"command":"sudo systemctl reload nginx"}`); !d.Allow {
			c.Finish("Not allowed.")
			return
		}
		c.Send(harness.Message{Type: "tool_result", ID: "t1", Text: ""})
		answer := "Reloaded nginx."
		if strings.Contains(known, "/etc/nginx") {
			answer += " Its config is in /etc/nginx."
		}
		c.Send(harness.Message{Type: "assistant", Text: answer})
		c.Finish(answer)
	}}
	server := startMeshNodeWith(t, meshOpts{seed: 1, name: "server", caps: []string{harness.Capability(harness.ClaudeCode)}, harness: fake.Host()})
	laptop := startMeshNode(t, 2, "laptop", nil, false)
	meshPair(t, server, laptop, harness.Capability(harness.ClaudeCode))
	if _, err := server.kb.Append(ctx, "service.deployed", []byte(`{"service":"nginx","host":"server","config":"/etc/nginx"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.api.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{
		Specialist: &teletypev1.Specialist{Id: "coder", Description: "Writes and ships code", Model: "claude-code"},
	})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the specialist to reach the server", func() bool {
		_, ok, _ := specialist.Get(ctx, server.kb, "coder")
		return ok
	})

	res, err := laptop.api.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{Text: "@coder reload nginx"}))
	if err != nil {
		t.Fatal(err)
	}
	sess := res.Msg.GetSession()
	if sess.GetNodeName() != "server" || sess.GetModel() != "claude-code" {
		t.Fatalf("session = %+v", sess)
	}
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := laptop.api.Watch(wctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: sess.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	var answer string
	var calls []string
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		switch ev.GetKind() {
		case teletypev1.EventKind_EVENT_KIND_TOOL_CALL:
			calls = append(calls, ev.GetTool()+" "+ev.GetDecision().String())
			if ev.GetDecision() == teletypev1.Decision_DECISION_ASK {
				if _, err := laptop.api.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: sess.GetId(), CallId: ev.GetCallId(), Approve: true})); err != nil {
					t.Fatal(err)
				}
			}
		case teletypev1.EventKind_EVENT_KIND_ASSISTANT:
			answer = ev.GetText()
		case teletypev1.EventKind_EVENT_KIND_ERROR:
			t.Fatalf("error: %s", ev.GetText())
		}
		if ev.GetKind() == teletypev1.EventKind_EVENT_KIND_DONE {
			break
		}
	}
	stream.Close()
	if answer != "Reloaded nginx. Its config is in /etc/nginx." {
		t.Fatalf("answer = %q (calls %v, stream err %v)", answer, calls, stream.Err())
	}
	if strings.Join(calls, ", ") != "kb_search DECISION_ALLOW, Bash DECISION_ASK" {
		t.Fatalf("calls = %v", calls)
	}
	if s := fake.Starts()[0]; s.Prompt != "reload nginx" || s.Model != "" || !strings.Contains(s.System, "(@coder)") {
		t.Fatalf("start = %+v", s)
	}

	// The server audited the command as a shell call the laptop's user approved.
	entries, _ := server.kb.List(ctx, kb.Filter{Kind: agent.AuditKind, Limit: 10})
	found := false
	for _, e := range entries {
		var rec map[string]any
		json.Unmarshal(e.Payload, &rec)
		found = found || (rec["harness_tool"] == "Bash" && rec["tool"] == "shell" && rec["requested_by"] == laptop.id.String() && rec["specialist"] == "coder")
	}
	if !found {
		t.Fatalf("audit entries: %d, none for the Bash call", len(entries))
	}
	// The turn's token died with it.
	if _, err := bridgeCall(token, "kb_search", `{"query":"nginx"}`); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("bridge after the turn: %v", err)
	}
}
