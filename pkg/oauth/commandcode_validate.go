package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CommandCodeVersion is the single source of truth for the Command Code CLI
// version stamped as x-command-code-version on every Command Code API request
// (documented provider path, /alpha/generate fallback and CLI probes). Keep in
// sync with the current CLI release (1.100.0, verified from cli.mjs in
// command-code 1.100.0); the gateway rejects versions below 1.96.0 with 403
// upgrade_required.
const CommandCodeVersion = "1.100.0"

// CommandCodeZDRHeader enables per-connection zero data retention when set to "1".
const CommandCodeZDRHeader = "x-cmd-zdr"

// x-session-id carries the session value: it is the literal SESSION_ID constant
// of the real CLI (Xw in ~/.local/lib/node_modules/command-code/dist/cli.mjs,
// version 1.100.0). CommandCode-Session-Id is NOT sent: grep of that CLI bundle
// finds zero occurrences, so matching the CLI means omitting it entirely.
// See https://commandcode.ai/docs/provider#headers-accepted for the provider
// header docs. No x-co-flag in 1.100.0.
// x-project-slug is a fixed "pi-cc" identity here; the real CLI slugifies the
// full cwd path, which we deliberately do not mimic to avoid per-machine churn.
func CommandCodeCLIHeaders(apiKey, sessionID string) map[string]string {
	return map[string]string{
		"Content-Type":           "application/json",
		"User-Agent":             "cli",
		"Authorization":          "Bearer " + apiKey,
		"x-command-code-version": CommandCodeVersion,
		"x-cli-environment":      "production",
		"x-cli-surface":          "cli",
		"x-project-slug":         "pi-cc",
		"x-taste-learning":       "false",
		"x-session-id":           sessionID,
	}
}

// CommandCodeSessionID derives the conversation-stable id sent as x-session-id
// and as the envelope threadId on the CLI path. Same conversation and same
// tenant key ⇒ same id; when there is nothing to key on, a random UUID is
// minted by the caller. These are UUID hashes, not the CLI's random
// sess_<16hex> shape — that difference is deliberate so a conversation keeps
// one identity across retries.
func CommandCodeSessionID(tenantKey, system string, messages []interface{}) string {
	firstUser := ""
	for _, m := range messages {
		if mm, ok := m.(map[string]interface{}); ok {
			if r, _ := mm["role"].(string); r == "user" {
				b, _ := json.Marshal(mm["content"])
				firstUser = string(b)
				break
			}
		}
	}
	prefix := system + "\x00" + firstUser
	sum := sha256.Sum256([]byte("omniroute:commandcode:prefix\x00" + tenantKey + "\x00" + prefix))
	return uuidV4FromDigest(sum[:])
}

// uuidV4FromDigest shapes a 16-byte digest as an RFC 4122 v4 UUID.
func uuidV4FromDigest(d []byte) string {
	b := make([]byte, 16)
	copy(b, d[:16])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// CommandCodeValidate checks a Command Code API key. It first probes the
// documented chat endpoint; a 403/404 (Go-plan accounts without Provider API
// access, or a model served only on the CLI endpoint) falls back to the
// /alpha/generate CLI endpoint with the CLI envelope + headers. 400/422/429 on
// the fallback mean the key is authentic but the request/credits were rejected.
func CommandCodeValidate(ctx context.Context, baseURL, apiKey string, extraHeaders map[string]string) error {
	if strings.TrimSpace(apiKey) == "" {
		return fmt.Errorf("API key is required")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://api.commandcode.ai"
	}
	zdr := ""
	if v, ok := extraHeaders[CommandCodeZDRHeader]; ok {
		zdr = v
	}

	client := &http.Client{Timeout: 15 * time.Second}

	// 1) Documented chat endpoint.
	chatURL := base + "/provider/v1/chat/completions"
	model := "deepseek/deepseek-v4-flash"
	chatBody, _ := json.Marshal(map[string]interface{}{
		"model":      model,
		"messages":   []map[string]interface{}{{"role": "user", "content": "test"}},
		"stream":     true,
		"max_tokens": 1,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(chatBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "text/event-stream")
	if zdr != "" {
		req.Header.Set(CommandCodeZDRHeader, zdr)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	status := resp.StatusCode
	io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	resp.Body.Close()

	if status >= 200 && status < 300 {
		return nil
	}
	if status != http.StatusForbidden && status != http.StatusNotFound {
		if status == http.StatusUnauthorized {
			return fmt.Errorf("invalid API key")
		}
		return nil // other statuses: key reached the gateway, treat as valid (rate/credit/etc.)
	}

	// 2) /alpha/generate CLI fallback.
	sessionID := CommandCodeSessionID(apiKey, "", nil)
	alphaURL := base + "/alpha/generate"
	alphaBody, _ := json.Marshal(map[string]interface{}{
		"threadId":       sessionID,
		"config":         map[string]interface{}{"environment": "external"},
		"permissionMode": "standard",
		"skills":         "",
		"params": map[string]interface{}{
			"model":      model,
			"stream":     true,
			"max_tokens": 1,
			"messages":   []map[string]interface{}{{"role": "user", "content": "test"}},
		},
	})
	req2, err := http.NewRequestWithContext(ctx, http.MethodPost, alphaURL, bytes.NewReader(alphaBody))
	if err != nil {
		return err
	}
	for k, v := range CommandCodeCLIHeaders(apiKey, sessionID) {
		req2.Header.Set(k, v)
	}
	if zdr != "" {
		req2.Header.Set(CommandCodeZDRHeader, zdr)
	}
	resp2, err := client.Do(req2)
	if err != nil {
		return fmt.Errorf("fallback request failed: %w", err)
	}
	defer resp2.Body.Close()
	st2 := resp2.StatusCode
	io.Copy(io.Discard, io.LimitReader(resp2.Body, 512))

	switch {
	case st2 >= 200 && st2 < 300:
		return nil
	case st2 == http.StatusUnauthorized || st2 == http.StatusForbidden:
		return fmt.Errorf("invalid API key")
	case st2 == http.StatusBadRequest || st2 == 422 || st2 == http.StatusTooManyRequests:
		// Authentic key, rejected request/credits/rate: still valid.
		return nil
	case st2 >= 500:
		return fmt.Errorf("provider unavailable (%d)", st2)
	}
	return nil
}
