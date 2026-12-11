package providers

import (
	"context"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MuseMinOutputTokens floors the output budget for Meta Muse models on
// every provider. These models run a hidden server-side reasoning phase
// that consumes the output budget before any visible content (measured
// ~6.7k reasoning tokens on one prompt, with no reasoning deltas at all),
// so a small caller-set budget ends as finish_reason=length with little
// or no visible output. Only explicit positive budgets are raised; when
// the caller sent none, no budget is synthesized (the upstream default
// applies). OmniRoute parity: applyMuseSparkMinOutputTokens, widened to
// muse-ember with a floor sized to the observed reasoning burn.
const MuseMinOutputTokens = 16_384

// OpenCodeCLIGenerationTimeout bounds one opencode-cli generation end to
// end (session create/model, prompt, /wait, and the message poll that
// follows). Large contexts legitimately take far longer than the router's
// generic 30s slow-response budget, so this provider type gets its own
// finite bound, shared by the router's per-target timeout and the
// provider's whole-generation budget context so the two budgets cannot
// drift apart. The default is 300s. Override with
// GOROUTE_OPENCODE_CLI_TIMEOUT_MS (milliseconds), following the existing
// GOROUTE_SLOW_RESPONSE_MS pattern in the router.
const defaultOpenCodeCLIGenerationTimeout = 300 * time.Second

func OpenCodeCLIGenerationTimeout() time.Duration {
	if v := strings.TrimSpace(os.Getenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return defaultOpenCodeCLIGenerationTimeout
}

var museModelRegex = regexp.MustCompile(`(?i)(?:^|/|\b)muse-(?:spark|ember)\b`)

// IsMuseModel reports whether model is a Meta Muse Spark/Ember model,
// bare or vendor-prefixed (e.g. "meta/muse-ember-1.1:free").
func IsMuseModel(model string) bool {
	return museModelRegex.MatchString(model)
}

type ChatMessage struct {
	Role       string        `json:"role"`
	Content    interface{}   `json:"content"`
	Name       string        `json:"name,omitempty"`
	ToolCalls  []interface{} `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

type ChatRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Stream      bool          `json:"stream,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
	MaxTokens   *int          `json:"max_tokens,omitempty"`
	// MaxCompletionTokens is the newer OpenAI spelling of MaxTokens. Clients
	// send one or the other; the translator normalizes it into MaxTokens.
	MaxCompletionTokens *int          `json:"max_completion_tokens,omitempty"`
	Tools               []interface{} `json:"tools,omitempty"`
	ToolChoice          interface{}   `json:"tool_choice,omitempty"`
	// StreamOptions mirrors OpenAI's stream_options (e.g.
	// {"include_usage":true}); the OpenCode CLI sends it on streamed
	// requests. Its producer is the opencode anonymous-lane synthesis;
	// translator.SanitizeChatRequest strips a caller-supplied value
	// for every non-opencode provider type so it is not forwarded
	// everywhere by virtue of living on this shared struct.
	StreamOptions    interface{} `json:"stream_options,omitempty"`
	ReasoningEffort  string      `json:"reasoning_effort,omitempty"`
	Thinking         interface{} `json:"thinking,omitempty"`
	ResponseFormat   interface{} `json:"response_format,omitempty"`
	Stop             interface{} `json:"stop,omitempty"`
	Seed             *int        `json:"seed,omitempty"`
	PresencePenalty  *float64    `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64    `json:"frequency_penalty,omitempty"`
	User             string      `json:"user,omitempty"`
}

type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

type EmbeddingRequest struct {
	Model string      `json:"model"`
	Input interface{} `json:"input"` // string or []string
	User  string      `json:"user,omitempty"`
}

type EmbeddingItem struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding"`
}

type EmbeddingResponse struct {
	Object string          `json:"object"`
	Data   []EmbeddingItem `json:"data"`
	Model  string          `json:"model"`
	Usage  map[string]int  `json:"usage"`
}

type Provider interface {
	ID() string
	Type() string
	ChatCompletion(ctx context.Context, req *ChatRequest) (body io.ReadCloser, isStream bool, statusCode int, err error)
	Embeddings(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error)
	Models(ctx context.Context) ([]ModelInfo, error)
	IsHealthy() bool
}
