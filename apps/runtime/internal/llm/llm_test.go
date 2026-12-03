package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type captured struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
}

func (c *captured) add(r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	c.mu.Lock()
	c.bodies = append(c.bodies, m)
	c.headers = append(c.headers, r.Header.Clone())
	c.mu.Unlock()
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		var typ struct {
			Type string `json:"type"`
		}
		json.Unmarshal([]byte(e), &typ)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ.Type, e)
	}
}

var anthropicToolTurn = []string{
	`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1,"cache_read_input_tokens":7}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Look at the directory."}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc-123"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Checking "}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"now."}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"fs_list","input":{}}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"/tmp\"}"}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":30}}`,
	`{"type":"message_stop"}`,
}

var anthropicTextTurn = []string{
	`{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":40,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"It is empty."}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`,
	`{"type":"message_stop"}`,
}

func TestAnthropicToolTurnAndReplay(t *testing.T) {
	var cap captured
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.add(r)
		turn++
		if turn == 1 {
			sse(w, anthropicToolTurn...)
		} else {
			sse(w, anthropicTextTurn...)
		}
	}))
	defer srv.Close()
	p := NewAnthropic(AnthropicConfig{APIKey: "test-key", BaseURL: srv.URL})

	tools := []ToolDef{{Name: "fs_list", Description: "List a directory", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	req := Request{Model: "claude-opus-5-5", System: "You are a test.", Tools: tools, Effort: "high",
		Messages: []Message{UserText("What's in /tmp?")}}
	var deltas, thinking strings.Builder
	res, err := p.Stream(context.Background(), req, func(e Event) {
		if e.Kind == EventText {
			deltas.WriteString(e.Text)
		} else {
			thinking.WriteString(e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if deltas.String() != "Checking now." || thinking.String() != "Look at the directory." {
		t.Fatalf("deltas %q, thinking %q", deltas.String(), thinking.String())
	}
	if res.Stop != StopToolUse || res.Model != "claude-opus-5-5" || res.Usage.CacheReadTokens != 7 || res.Usage.OutputTokens != 30 {
		t.Fatalf("response = %+v", res)
	}
	uses := res.Message.ToolUses()
	if len(uses) != 1 || uses[0].ID != "toolu_1" || string(uses[0].Input) != `{"path":"/tmp"}` {
		t.Fatalf("tool uses = %+v", uses)
	}
	if res.Message.Native == nil || !strings.Contains(string(res.Message.Native.Data), "sig-abc-123") {
		t.Fatal("native encoding lost the thinking signature")
	}

	// The request asked for adaptive thinking with summaries, the effort, auto
	// caching, eager tool input streaming, and server-side fallbacks.
	b := cap.bodies[0]
	if th, _ := b["thinking"].(map[string]any); th["type"] != "adaptive" || th["display"] != "summarized" {
		t.Errorf("thinking = %v", b["thinking"])
	}
	if oc, _ := b["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Errorf("output_config = %v", b["output_config"])
	}
	if b["fallbacks"] != "default" || !strings.Contains(cap.headers[0].Get("anthropic-beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("fallbacks = %v, beta = %q", b["fallbacks"], cap.headers[0].Get("anthropic-beta"))
	}
	if cc, _ := b["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("cache_control = %v", b["cache_control"])
	}
	tool := b["tools"].([]any)[0].(map[string]any)
	if tool["eager_input_streaming"] != true || tool["name"] != "fs_list" {
		t.Errorf("tool = %v", tool)
	}
	if b["stream"] != true {
		t.Errorf("not streamed")
	}

	// Second turn: the assistant message is replayed exactly, thinking signature included.
	req.Messages = append(req.Messages, res.Message, Message{Role: RoleUser, Blocks: []Block{
		{Type: BlockToolResult, ToolUseID: "toolu_1", Text: "(empty)"},
	}})
	res2, err := p.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Message.Text() != "It is empty." || res2.Stop != StopEndTurn {
		t.Fatalf("second response = %+v", res2)
	}
	msgs := cap.bodies[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("replayed %d messages", len(msgs))
	}
	asst := msgs[1].(map[string]any)
	content := asst["content"].([]any)
	first := content[0].(map[string]any)
	if asst["role"] != "assistant" || first["type"] != "thinking" || first["signature"] != "sig-abc-123" {
		t.Fatalf("assistant replay = %v", asst)
	}
	result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result = %v", result)
	}
}

func TestAnthropicFromOtherProvider(t *testing.T) {
	// A conversation started on another provider: thinking is dropped, tool calls and
	// results convert, and nothing native from the other provider is replayed.
	var cap captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.add(r)
		sse(w, anthropicTextTurn...)
	}))
	defer srv.Close()
	p := NewAnthropic(AnthropicConfig{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Stream(context.Background(), Request{Model: "claude-haiku-4-5", Messages: []Message{
		UserText("hi"),
		{Role: RoleAssistant, Native: &Native{Provider: "ollama", Data: json.RawMessage(`{"x":1}`)}, Blocks: []Block{
			{Type: BlockThinking, Text: "hmm"},
			{Type: BlockToolUse, ID: "call_0", Name: "fs_list", Input: json.RawMessage(`{}`)},
		}},
		{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "call_0", Text: "a\nb", IsError: false}}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := cap.bodies[0]
	if _, ok := b["thinking"]; ok {
		t.Error("sent adaptive thinking to a model that predates it")
	}
	if _, ok := b["fallbacks"]; ok {
		t.Error("sent fallbacks for a model that doesn't take them")
	}
	asst := b["messages"].([]any)[1].(map[string]any)["content"].([]any)
	if len(asst) != 1 || asst[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant content = %v", asst)
	}
}

func TestAnthropicAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()
	p := NewAnthropic(AnthropicConfig{APIKey: "bad", BaseURL: srv.URL})
	_, err := p.Stream(context.Background(), Request{Model: "claude-opus-5-5", Messages: []Message{UserText("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenAIToolTurn(t *testing.T) {
	var cap captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.add(r)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, "bad request path or auth", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"model":"qwen3","choices":[{"delta":{"reasoning_content":"thinking..."}}]}`,
			`{"model":"qwen3","choices":[{"delta":{"content":"Let me look."}}]}`,
			`{"model":"qwen3","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"fs_list","arguments":"{\"pa"}}]}}]}`,
			`{"model":"qwen3","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/tmp\"}"}}]}}]}`,
			`{"model":"qwen3","choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"kb_search","arguments":"{}"}}]}}]}`,
			`{"model":"qwen3","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"model":"qwen3","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":20}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	p := NewOpenAI(OpenAIConfig{Name: "local", BaseURL: srv.URL + "/v1/", APIKey: "sk-test"})
	var deltas strings.Builder
	res, err := p.Stream(context.Background(), Request{
		Model:  "qwen3",
		System: "sys",
		Tools:  []ToolDef{{Name: "fs_list", Description: "d", Schema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []Message{
			UserText("first"),
			{Role: RoleAssistant, Blocks: []Block{{Type: BlockText, Text: "ok"}, {Type: BlockToolUse, ID: "c0", Name: "fs_list", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "c0", Text: "denied", IsError: true}, {Type: BlockText, Text: "try again"}}},
		},
	}, func(e Event) {
		if e.Kind == EventText {
			deltas.WriteString(e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	uses := res.Message.ToolUses()
	if res.Stop != StopToolUse || len(uses) != 2 || uses[0].ID != "call_a" || string(uses[0].Input) != `{"path":"/tmp"}` || uses[1].Name != "kb_search" {
		t.Fatalf("response = %+v", res)
	}
	if deltas.String() != "Let me look." || res.Usage.InputTokens != 50 || res.Message.Blocks[0].Type != BlockThinking {
		t.Fatalf("deltas %q usage %+v blocks %+v", deltas.String(), res.Usage, res.Message.Blocks)
	}

	msgs := cap.bodies[0]["messages"].([]any)
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,user" {
		t.Fatalf("roles = %v", roles)
	}
	tool := msgs[3].(map[string]any)
	if tool["tool_call_id"] != "c0" || !strings.HasPrefix(tool["content"].(string), "ERROR:") {
		t.Fatalf("tool message = %v", tool)
	}
}

func TestOpenAITruncatedToolCallIsMaxTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"fs_write","arguments":"{\"path\":\"a"}}]}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"length"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	res, err := NewOpenAI(OpenAIConfig{Name: "x", BaseURL: srv.URL}).Stream(context.Background(), Request{Model: "m", Messages: []Message{UserText("hi")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != StopMaxTokens {
		t.Fatalf("stop = %s", res.Stop)
	}
}

func TestRegistryResolve(t *testing.T) {
	r := NewRegistry()
	r.Add(NewOpenAI(OpenAIConfig{Name: "ollama", BaseURL: "http://x"}))
	p, model, err := r.Resolve("ollama:qwen3:8b")
	if err != nil || p.Name() != "ollama" || model != "qwen3:8b" {
		t.Fatalf("Resolve = %v %q %v", p, model, err)
	}
	for _, bad := range []string{"qwen3", "nope:x", ":x", "ollama:"} {
		if _, _, err := r.Resolve(bad); err == nil {
			t.Errorf("Resolve(%q) succeeded", bad)
		}
	}
}
