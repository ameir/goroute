package providers

import (
	"context"
	"io"
	"net/http"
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

// DefaultSlowResponseTimeout is the global default per-target /
// slow-response timeout for ALL providers: 0, meaning OFF (no timeout).
// It is the single source of truth for that default, shared by the
// router's slow-response budget (all provider types, on both the
// combo-cascade and direct-failover paths) and the opencode-cli
// generation budget below, so the two cannot drift. A budget of 0 must
// never be armed as a timer/context deadline (that would expire
// immediately); every arm site checks for off explicitly. To restore a
// finite budget, set GOROUTE_SLOW_RESPONSE_MS to a positive millisecond
// value (e.g. 300000 for the previous 300s behaviour).
const DefaultSlowResponseTimeout = 0

// maxPositiveMsEnv caps env-derived millisecond budgets at 1 hour.
// Values above it are clamped to the cap (chosen over falling back to
// the default) so an explicitly huge setting becomes a bounded long
// timeout instead of wrapping: time.Duration(n)*time.Millisecond
// overflows int64 near max int64 (e.g. 9223372036854775807ms wraps
// negative), which would diverge the router's Milliseconds() budget
// from the provider's Duration budget. Integers beyond int64 range
// fail ParseInt and fall back per the usual precedence.
const maxPositiveMsEnv = int64(time.Hour / time.Millisecond)

// parseNonNegativeMsEnv parses a milliseconds env var. Only a
// non-empty, parseable, non-negative integer counts as set: 0 means
// "off" and is honoured as an explicit setting (it must not fall back),
// and a positive value is that many milliseconds. Unset, empty,
// whitespace, invalid, negative, or non-integer values do not count as
// set and fall back per the caller's precedence. Positive values above
// maxPositiveMsEnv clamp to 1 hour.
func parseNonNegativeMsEnv(name string) (time.Duration, bool) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			if n > maxPositiveMsEnv {
				return time.Hour, true
			}
			return time.Duration(n) * time.Millisecond, true
		}
	}
	return 0, false
}

// SlowResponseTimeout resolves the global per-target / slow-response
// budget for every provider type. Precedence: a valid non-negative
// GOROUTE_SLOW_RESPONSE_MS (milliseconds) wins (0 = off, N > 0 = N ms);
// otherwise (unset, empty, or invalid/negative) the built-in default
// DefaultSlowResponseTimeout, which is itself 0 (off). So unset and
// invalid behave exactly like an explicit 0 today, while a positive
// value such as 300000 restores a finite 300s budget.
func SlowResponseTimeout() time.Duration {
	if d, ok := parseNonNegativeMsEnv("GOROUTE_SLOW_RESPONSE_MS"); ok {
		return d
	}
	return DefaultSlowResponseTimeout
}

// OpenCodeCLIGenerationTimeout bounds one opencode-cli generation end to
// end (session create/model, prompt, /wait, and the message poll that
// follows) when the budget is on. It is shared by the router's
// per-target timeout and the provider's whole-generation budget context
// so the two budgets cannot drift apart. Precedence: a valid
// non-negative GOROUTE_OPENCODE_CLI_TIMEOUT_MS (milliseconds) is an
// opencode-cli-only override that wins over the global budget (0 turns
// the cli budget off even when the global budget is positive, and a
// positive value can keep the cli type longer, or shorter, than other
// providers if desired); otherwise the cli type inherits the global
// budget from SlowResponseTimeout (a valid non-negative
// GOROUTE_SLOW_RESPONSE_MS, else the off default). Unset, empty,
// invalid, or negative values in either variable fall back per that
// precedence.
//
// WARNING (footgun): setting a small (or 0/off) GOROUTE_SLOW_RESPONSE_MS
// also shrinks/turns off the opencode-cli generation budget when
// GOROUTE_OPENCODE_CLI_TIMEOUT_MS is unset or invalid. Set the
// cli-specific variable explicitly to keep the cli budget independent
// of the global slow-response budget.
func OpenCodeCLIGenerationTimeout() time.Duration {
	if d, ok := parseNonNegativeMsEnv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS"); ok {
		return d
	}
	return SlowResponseTimeout()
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
	// SessionID and ProjectID carry the downstream caller's inbound
	// OpenCode identity headers (see CaptureInboundHeaders). They exist
	// so providers that account quota per session/project (the OpenCode
	// free lane) can key their stable upstream session and stamp the
	// caller's project instead of inventing their own. They are local
	// routing metadata only and are never serialized upstream.
	SessionID string `json:"-"`
	ProjectID string `json:"-"`
}

// InboundSessionID returns the downstream session identity from inbound
// headers, in precedence order: the OpenCode session headers a genuine
// CLI sends, then the generic session/conversation headers.
func InboundSessionID(h http.Header) string {
	if h == nil {
		return ""
	}
	for _, name := range []string{
		"x-opencode-session",
		"x-opencode-session-id",
		"x-session-id",
		"x-session-affinity",
		"x-conversation-id",
	} {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

// InboundProjectID returns the downstream x-opencode-project header, if any.
func InboundProjectID(h http.Header) string {
	if h == nil {
		return ""
	}
	return strings.TrimSpace(h.Get("x-opencode-project"))
}

// CaptureInboundHeaders copies the downstream OpenCode session/project
// identity headers onto the request. Proxies call this right after
// decoding so router clones of the request keep the identity.
func (req *ChatRequest) CaptureInboundHeaders(h http.Header) {
	if req == nil || h == nil {
		return
	}
	if v := InboundSessionID(h); v != "" {
		req.SessionID = v
	}
	if v := InboundProjectID(h); v != "" {
		req.ProjectID = v
	}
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
