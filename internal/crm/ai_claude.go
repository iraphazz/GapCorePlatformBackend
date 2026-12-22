package crm

// The Claude API behind the CRM assistant (official Go SDK). Kept to one small
// adapter so the rest of the assistant is tested with a fake model.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// AIModel is the AI provider. Claude implements it; tests use a fake.
type AIModel interface {
	Complete(ctx context.Context, r AIRequest) (AIResult, error)
}

// AIRequest is one structured-output call: a stable system prompt (cached),
// the variable part (the conversation) and the JSON schema of the answer.
type AIRequest struct {
	System string
	User   string
	Schema map[string]any
	// Effort: low | medium | high
	Effort    string
	MaxTokens int64
}

// AIResult is the JSON the model wrote, and what it cost.
type AIResult struct {
	JSON                      string
	InputTokens, OutputTokens int64
}

var (
	// ErrAIRefused: the model (and its fallback) declined the request.
	ErrAIRefused = errors.New("ai refused")
	// ErrAIUnavailable: the provider could not be reached or answered with an error.
	ErrAIUnavailable = errors.New("ai unavailable")
)

// AIModelID is the Claude model the assistant uses.
const AIModelID = "claude-opus-5-5"

type claudeAI struct {
	client anthropic.Client
}

// NewClaude builds the assistant's model from an API key.
func NewClaude(apiKey string) AIModel {
	return &claudeAI{client: anthropic.NewClient(
		option.WithAPIKey(apiKey),
		option.WithRequestTimeout(90*time.Second),
		option.WithMaxRetries(2),
	)}
}

// claudeParams builds the request: adaptive thinking, the effort asked for,
// structured output, the stable system prompt cached, and the server-side
// fallback (a refusal is re-served by the default fallback model).
func claudeParams(r AIRequest) anthropic.BetaMessageNewParams {
	maxTokens := r.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 16000
	}
	return anthropic.BetaMessageNewParams{
		Model:     AIModelID,
		MaxTokens: maxTokens,
		System: []anthropic.BetaTextBlockParam{{
			Text:         r.System,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(r.User)),
		},
		Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{}},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffort(r.Effort),
			Format: anthropic.BetaJSONOutputFormatParam{Schema: r.Schema},
		},
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
}

// claudeResult reads the answer: a refusal is an error, otherwise the text
// blocks hold the JSON.
func claudeResult(m *anthropic.BetaMessage) (AIResult, error) {
	res := AIResult{InputTokens: m.Usage.InputTokens + m.Usage.CacheCreationInputTokens + m.Usage.CacheReadInputTokens, OutputTokens: m.Usage.OutputTokens}
	if m.StopReason == anthropic.BetaStopReasonRefusal {
		return res, ErrAIRefused
	}
	var b strings.Builder
	for _, block := range m.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			b.WriteString(t.Text)
		}
	}
	res.JSON = strings.TrimSpace(b.String())
	if res.JSON == "" {
		return res, ErrAIUnavailable
	}
	return res, nil
}

func (c *claudeAI) Complete(ctx context.Context, r AIRequest) (AIResult, error) {
	m, err := c.client.Beta.Messages.New(ctx, claudeParams(r))
	if err != nil {
		return AIResult{}, errors.Join(ErrAIUnavailable, err)
	}
	return claudeResult(m)
}
