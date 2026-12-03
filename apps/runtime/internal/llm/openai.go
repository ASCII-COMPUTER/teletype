package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// OpenAIConfig configures an OpenAI-compatible provider: OpenAI itself, or a local or
// hosted server that speaks the Chat Completions API (Ollama, LM Studio, vLLM,
// llama.cpp, OpenRouter, ...).
type OpenAIConfig struct {
	// Name is the provider name in model specs ("ollama" in "ollama:qwen3").
	Name string
	// BaseURL is the API root, e.g. https://api.openai.com/v1 or
	// http://127.0.0.1:11434/v1.
	BaseURL string
	// APIKey is sent as a bearer token if set. Local servers usually need none.
	APIKey string
	// HTTPClient overrides the HTTP client (tests).
	HTTPClient *http.Client
}

// OpenAI is a Chat Completions provider.
type OpenAI struct {
	cfg OpenAIConfig
	hc  *http.Client
}

// NewOpenAI creates an OpenAI-compatible provider.
func NewOpenAI(cfg OpenAIConfig) *OpenAI {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &OpenAI{cfg: cfg, hc: hc}
}

func (o *OpenAI) Name() string { return o.cfg.Name }

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    *string       `json:"content"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

type oaiToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

type oaiRequest struct {
	Model         string       `json:"model"`
	Messages      []oaiMessage `json:"messages"`
	Tools         []oaiTool    `json:"tools,omitempty"`
	MaxTokens     int          `json:"max_tokens,omitempty"`
	Stream        bool         `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type oaiChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// Reasoning text, under the names different servers use.
			ReasoningContent string        `json:"reasoning_content"`
			Reasoning        string        `json:"reasoning"`
			ToolCalls        []oaiToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func strPtr(s string) *string { return &s }

func (o *OpenAI) request(req Request) oaiRequest {
	r := oaiRequest{Model: req.Model, MaxTokens: req.MaxTokens, Stream: true}
	r.StreamOptions.IncludeUsage = true
	if req.System != "" {
		r.Messages = append(r.Messages, oaiMessage{Role: "system", Content: strPtr(req.System)})
	}
	for _, m := range req.Messages {
		if m.Role == RoleAssistant {
			am := oaiMessage{Role: "assistant"}
			if text := m.Text(); text != "" {
				am.Content = strPtr(text)
			}
			for _, tu := range m.ToolUses() {
				tc := oaiToolCall{ID: tu.ID, Type: "function"}
				tc.Function.Name = tu.Name
				tc.Function.Arguments = string(tu.Input)
				if tc.Function.Arguments == "" {
					tc.Function.Arguments = "{}"
				}
				am.ToolCalls = append(am.ToolCalls, tc)
			}
			if am.Content == nil && len(am.ToolCalls) == 0 {
				continue
			}
			r.Messages = append(r.Messages, am)
			continue
		}
		// User turns: tool results become "tool" messages; text stays "user".
		var text strings.Builder
		for _, b := range m.Blocks {
			switch b.Type {
			case BlockToolResult:
				content := b.Text
				if b.IsError {
					content = "ERROR: " + content
				}
				r.Messages = append(r.Messages, oaiMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: strPtr(content)})
			case BlockText:
				text.WriteString(b.Text)
			}
		}
		if text.Len() > 0 {
			r.Messages = append(r.Messages, oaiMessage{Role: "user", Content: strPtr(text.String())})
		}
	}
	for _, t := range req.Tools {
		var tool oaiTool
		tool.Type = "function"
		tool.Function.Name = t.Name
		tool.Function.Description = t.Description
		tool.Function.Parameters = t.Schema
		r.Tools = append(r.Tools, tool)
	}
	return r
}

func (o *OpenAI) Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error) {
	body, err := json.Marshal(o.request(req))
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if o.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.cfg.APIKey)
	}
	res, err := o.hc.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.cfg.Name, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return nil, fmt.Errorf("%s: HTTP %d: %s", o.cfg.Name, res.StatusCode, strings.TrimSpace(string(msg)))
	}

	var (
		text, reasoning strings.Builder
		calls           = map[int]*oaiToolCall{}
		finish, model   string
		usage           Usage
	)
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var c oaiChunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return nil, fmt.Errorf("%s: bad stream chunk: %w", o.cfg.Name, err)
		}
		if c.Error != nil {
			return nil, fmt.Errorf("%s: %s", o.cfg.Name, c.Error.Message)
		}
		if c.Model != "" {
			model = c.Model
		}
		if c.Usage != nil {
			usage.InputTokens, usage.OutputTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
		}
		for _, ch := range c.Choices {
			d := ch.Delta
			if d.Content != "" {
				text.WriteString(d.Content)
				if onEvent != nil {
					onEvent(Event{Kind: EventText, Text: d.Content})
				}
			}
			if r := d.ReasoningContent + d.Reasoning; r != "" {
				reasoning.WriteString(r)
				if onEvent != nil {
					onEvent(Event{Kind: EventThinking, Text: r})
				}
			}
			for i, tc := range d.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				cur := calls[idx]
				if cur == nil {
					cur = &oaiToolCall{}
					calls[idx] = cur
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Function.Name != "" {
					cur.Function.Name = tc.Function.Name
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: reading stream: %w", o.cfg.Name, err)
	}

	out := Message{Role: RoleAssistant}
	if reasoning.Len() > 0 {
		out.Blocks = append(out.Blocks, Block{Type: BlockThinking, Text: reasoning.String()})
	}
	if text.Len() > 0 {
		out.Blocks = append(out.Blocks, Block{Type: BlockText, Text: text.String()})
	}
	idxs := make([]int, 0, len(calls))
	for i := range calls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for n, i := range idxs {
		tc := calls[i]
		id := tc.ID
		if id == "" { // some local servers omit IDs
			id = fmt.Sprintf("call_%d", n)
		}
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		out.Blocks = append(out.Blocks, Block{Type: BlockToolUse, ID: id, Name: tc.Function.Name, Input: json.RawMessage(args)})
	}
	resp := &Response{Message: out, Model: model, Usage: usage}
	switch {
	case finish == "length": // tool call arguments may be cut off too
		resp.Stop = StopMaxTokens
	case len(calls) > 0:
		resp.Stop = StopToolUse
	case finish == "content_filter":
		resp.Stop, resp.StopDetail = StopRefusal, "content_filter"
	case finish == "stop" || finish == "":
		resp.Stop = StopEndTurn
	default:
		resp.Stop, resp.StopDetail = StopOther, finish
	}
	if len(out.Blocks) == 0 && finish == "" {
		return nil, errors.New(o.cfg.Name + ": empty response")
	}
	return resp, nil
}
