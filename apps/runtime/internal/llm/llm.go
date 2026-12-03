// Package llm is TELETYPE's provider-neutral model interface: one conversation format
// and one streaming call, with adapters for each provider (Anthropic, and any
// OpenAI-compatible endpoint such as OpenAI, Ollama, LM Studio, vLLM or OpenRouter).
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Role is who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Block types.
const (
	BlockText       = "text"
	BlockThinking   = "thinking"
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"
)

// Block is one piece of a message.
type Block struct {
	Type string `json:"type"`
	// Text is the text of a text block, the readable reasoning of a thinking block, or
	// the output of a tool_result block.
	Text string `json:"text,omitempty"`
	// ID and Name identify a tool_use block; Input is its arguments (a JSON object).
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// ToolUseID links a tool_result to its tool_use.
	ToolUseID string `json:"tool_use_id,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// Message is one turn of a conversation.
type Message struct {
	Role   Role    `json:"role"`
	Blocks []Block `json:"blocks"`
	// Native is the provider's own encoding of an assistant message. When the same
	// provider sees the conversation again it replays this verbatim instead of the
	// neutral blocks, which preserves things the neutral format can't carry (e.g.
	// Anthropic thinking blocks, which must be passed back unchanged).
	Native *Native `json:"native,omitempty"`
}

// Native is a provider-specific message encoding.
type Native struct {
	Provider string          `json:"provider"`
	Data     json.RawMessage `json:"data"`
}

// Text concatenates the message's text blocks.
func (m Message) Text() string {
	var b strings.Builder
	for _, bl := range m.Blocks {
		if bl.Type == BlockText {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

// ToolUses returns the message's tool_use blocks.
func (m Message) ToolUses() []Block {
	var out []Block
	for _, bl := range m.Blocks {
		if bl.Type == BlockToolUse {
			out = append(out, bl)
		}
	}
	return out
}

// UserText builds a user message with one text block.
func UserText(text string) Message {
	return Message{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: text}}}
}

// ToolDef describes a tool the model may call.
type ToolDef struct {
	Name        string
	Description string
	// Schema is a JSON Schema object for the tool's input.
	Schema json.RawMessage
}

// Request is one model call.
type Request struct {
	Model    string
	System   string
	Messages []Message
	Tools    []ToolDef
	// MaxTokens caps the response; zero means the adapter's default.
	MaxTokens int
	// Effort is a provider-neutral reasoning effort hint: low, medium, high, xhigh or
	// max. Adapters map it to what the provider supports, or ignore it.
	Effort string
}

// StopReason is why the model stopped.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	// StopPause means the model paused a long turn; send the conversation again to
	// let it continue.
	StopPause StopReason = "pause_turn"
	StopOther StopReason = "other"
)

// Usage is token accounting for one call.
type Usage struct {
	InputTokens      int64 `json:"input_tokens,omitempty"`
	OutputTokens     int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
}

// Response is the result of one model call.
type Response struct {
	Message Message
	Stop    StopReason
	// StopDetail explains a refusal or other unusual stop, if the provider says.
	StopDetail string
	// Model is the model that actually answered (it can differ from the request
	// when a provider falls back to another model).
	Model string
	Usage Usage
}

// EventKind is the kind of a streaming event.
type EventKind int

const (
	EventText EventKind = iota + 1
	EventThinking
)

// Event is an incremental piece of a response, for live display.
type Event struct {
	Kind EventKind
	Text string
}

// Provider streams model responses.
type Provider interface {
	// Name is the provider's name in model specs ("anthropic" in
	// "anthropic:claude-opus-5-5").
	Name() string
	// Stream runs one model call, calling onEvent with incremental output, and
	// returns the complete response.
	Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error)
}

// ErrUnknownProvider is returned for a model spec naming an unconfigured provider.
var ErrUnknownProvider = errors.New("unknown model provider")

// Registry resolves model specs ("provider:model") to providers.
type Registry struct {
	providers map[string]Provider
	order     []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{providers: map[string]Provider{}} }

// Add registers p under its name, replacing any provider with the same name.
func (r *Registry) Add(p Provider) {
	if _, ok := r.providers[p.Name()]; !ok {
		r.order = append(r.order, p.Name())
	}
	r.providers[p.Name()] = p
}

// Names lists registered providers in registration order.
func (r *Registry) Names() []string { return append([]string(nil), r.order...) }

// Resolve splits spec into provider and model and returns the provider.
func (r *Registry) Resolve(spec string) (Provider, string, error) {
	name, model, ok := strings.Cut(spec, ":")
	if !ok || name == "" || model == "" {
		return nil, "", fmt.Errorf("model %q: want provider:model, e.g. anthropic:claude-opus-5-5", spec)
	}
	p, ok := r.providers[name]
	if !ok {
		return nil, "", fmt.Errorf("%w %q (configured: %s)", ErrUnknownProvider, name, strings.Join(r.order, ", "))
	}
	return p, model, nil
}
