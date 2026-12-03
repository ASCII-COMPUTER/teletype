package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
)

// DefaultAnthropicModel is the model used when a node doesn't configure one.
const DefaultAnthropicModel = "claude-opus-5-5"

// anthropicMaxTokens is the default output cap. Responses are always streamed, so a
// high cap doesn't risk HTTP timeouts.
const anthropicMaxTokens = 64000

// AnthropicConfig configures the Anthropic provider.
type AnthropicConfig struct {
	// Name overrides the provider name (default "anthropic").
	Name string
	// APIKey, if set, is used instead of the SDK's own credential lookup
	// (ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN, or an `ant auth login` profile).
	APIKey string
	// BaseURL overrides the API endpoint (tests, proxies).
	BaseURL string
}

// Anthropic talks to the Claude API through the official SDK.
type Anthropic struct {
	name   string
	client anthropic.Client
}

// NewAnthropic creates the provider. Credentials are resolved by the SDK when a
// request is made, so a node without them still starts.
func NewAnthropic(cfg AnthropicConfig) *Anthropic {
	var opts []option.RequestOption
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	name := cfg.Name
	if name == "" {
		name = "anthropic"
	}
	return &Anthropic{name: name, client: anthropic.NewClient(opts...)}
}

func (a *Anthropic) Name() string { return a.name }

// legacyModel reports models that predate adaptive thinking and effort.
func legacyModel(model string) bool {
	return strings.HasPrefix(model, "claude-3") || strings.HasPrefix(model, "claude-haiku-4") ||
		strings.HasPrefix(model, "claude-sonnet-4-5") || strings.HasPrefix(model, "claude-opus-4-5") ||
		strings.HasPrefix(model, "claude-opus-4-1") || strings.HasPrefix(model, "claude-opus-4-0") ||
		strings.HasPrefix(model, "claude-sonnet-4-0")
}

// fallbackModels accept server-side refusal fallbacks.
func fallbackModel(model string) bool {
	for _, p := range []string{"claude-fable-5", "claude-opus-5", "claude-sonnet-5-5"} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (a *Anthropic) Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error) {
	params, err := a.params(req)
	if err != nil {
		return nil, err
	}
	stream := a.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, fmt.Errorf("anthropic stream: %w", err)
		}
		if onEvent == nil {
			continue
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			switch delta := d.Delta.AsAny().(type) {
			case anthropic.BetaTextDelta:
				onEvent(Event{Kind: EventText, Text: delta.Text})
			case anthropic.BetaThinkingDelta:
				onEvent(Event{Kind: EventThinking, Text: delta.Thinking})
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, anthropicError(err)
	}
	return a.response(msg)
}

func (a *Anthropic) params(req Request) (anthropic.BetaMessageNewParams, error) {
	messages, err := a.messages(req.Messages)
	if err != nil {
		return anthropic.BetaMessageNewParams{}, err
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicMaxTokens
	}
	p := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: int64(maxTokens),
		Messages:  messages,
		// Cache the stable prefix (tools, system, earlier turns) automatically.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
	}
	if req.System != "" {
		p.System = []anthropic.BetaTextBlockParam{{Text: req.System}}
	}
	for _, t := range req.Tools {
		var schema struct {
			Properties any      `json:"properties"`
			Required   []string `json:"required"`
		}
		if len(t.Schema) > 0 {
			if err := json.Unmarshal(t.Schema, &schema); err != nil {
				return p, fmt.Errorf("tool %s: schema: %w", t.Name, err)
			}
		}
		tool := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: schema.Properties, Required: schema.Required},
			// Stream large inputs (file contents) as they're generated. The runtime
			// validates every input before running a tool, as eager streaming requires.
			EagerInputStreaming: anthropic.Bool(true),
		}
		p.Tools = append(p.Tools, anthropic.BetaToolUnionParam{OfTool: &tool})
	}
	if !legacyModel(req.Model) {
		// Show a readable summary of the model's reasoning while it works.
		p.Thinking = anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
			Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized,
		}}
		if req.Effort != "" {
			p.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(req.Effort)}
		}
	}
	if fallbackModel(req.Model) {
		// If a safety classifier declines the request, let the API re-run it on a
		// fallback model instead of failing the turn.
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
	}
	return p, nil
}

func (a *Anthropic) messages(in []Message) ([]anthropic.BetaMessageParam, error) {
	out := make([]anthropic.BetaMessageParam, 0, len(in))
	for _, m := range in {
		if m.Native != nil && m.Native.Provider == a.name {
			if !json.Valid(m.Native.Data) {
				return nil, errors.New("replaying message: invalid native encoding")
			}
			// Send the stored message byte for byte: thinking blocks must come back
			// exactly as the API returned them.
			out = append(out, param.Override[anthropic.BetaMessageParam](json.RawMessage(m.Native.Data)))
			continue
		}
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, b := range m.Blocks {
			switch b.Type {
			case BlockText:
				if b.Text != "" {
					blocks = append(blocks, anthropic.NewBetaTextBlock(b.Text))
				}
			case BlockToolUse:
				input := b.Input
				if len(input) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, anthropic.NewBetaToolUseBlock(b.ID, input, b.Name))
			case BlockToolResult:
				blocks = append(blocks, anthropic.NewBetaToolResultBlock(b.ToolUseID, b.Text, b.IsError))
			case BlockThinking:
				// Reasoning from another provider can't be replayed here; drop it.
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == RoleAssistant {
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		} else {
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	return out, nil
}

func (a *Anthropic) response(msg anthropic.BetaMessage) (*Response, error) {
	res := &Response{
		Model: string(msg.Model),
		Usage: Usage{
			InputTokens:      msg.Usage.InputTokens,
			OutputTokens:     msg.Usage.OutputTokens,
			CacheReadTokens:  msg.Usage.CacheReadInputTokens,
			CacheWriteTokens: msg.Usage.CacheCreationInputTokens,
		},
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonEndTurn, anthropic.BetaStopReasonStopSequence:
		res.Stop = StopEndTurn
	case anthropic.BetaStopReasonToolUse:
		res.Stop = StopToolUse
	case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
		res.Stop = StopMaxTokens
	case anthropic.BetaStopReasonPauseTurn:
		res.Stop = StopPause
	case anthropic.BetaStopReasonRefusal:
		res.Stop = StopRefusal
		res.StopDetail = strings.TrimSpace(string(msg.StopDetails.Category) + ": " + msg.StopDetails.Explanation)
	default:
		res.Stop = StopOther
		res.StopDetail = string(msg.StopReason)
	}
	out := Message{Role: RoleAssistant}
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			out.Blocks = append(out.Blocks, Block{Type: BlockText, Text: b.Text})
		case anthropic.BetaThinkingBlock:
			out.Blocks = append(out.Blocks, Block{Type: BlockThinking, Text: b.Thinking})
		case anthropic.BetaToolUseBlock:
			input := json.RawMessage(b.JSON.Input.Raw())
			if len(input) == 0 {
				input, _ = json.Marshal(b.Input)
			}
			out.Blocks = append(out.Blocks, Block{Type: BlockToolUse, ID: b.ID, Name: b.Name, Input: input})
		}
	}
	// Keep the exact message for replay. If it can't be encoded (a tool call cut off
	// mid-input), fall back to the neutral blocks.
	if native, err := json.Marshal(msg.ToParam()); err == nil && json.Valid(native) {
		out.Native = &Native{Provider: a.name, Data: native}
	}
	res.Message = out
	return res, nil
}

// anthropicError adds the HTTP status to API errors.
func anthropicError(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case 401, 403:
			return fmt.Errorf("anthropic: not authorized (run `ant auth login` or set ANTHROPIC_API_KEY): %w", err)
		case 429:
			return fmt.Errorf("anthropic: rate limited: %w", err)
		}
		return fmt.Errorf("anthropic: HTTP %d: %w", apiErr.StatusCode, err)
	}
	return fmt.Errorf("anthropic: %w", err)
}
