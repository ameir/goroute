package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Kilo Code (Kilo Gateway) device-authorization endpoints.
// Reference: Kilo-Org/kilocode device auth + Kilo Gateway API.
const (
	KiloAPIBase         = "https://api.kilo.ai"
	KiloDeviceAuthCodes = KiloAPIBase + "/api/device-auth/codes"
	// OpenAI-compatible gateway base (openai adapter appends /chat/completions, /models).
	KiloGatewayBase = KiloAPIBase + "/api/openrouter/v1"
	KiloUserAgent   = "opencode-kilo-provider"
)

// KiloDeviceCode is the response from POST /api/device-auth/codes.
type KiloDeviceCode struct {
	Code            string `json:"code"`
	VerificationURL string `json:"verificationUrl"`
	ExpiresIn       int    `json:"expiresIn"`
}

// KiloPollResult is the response from GET /api/device-auth/codes/{code}.
type KiloPollResult struct {
	Status    string `json:"status"` // "pending" | "approved" | "denied" | "expired"
	Token     string `json:"token,omitempty"`
	UserEmail string `json:"userEmail,omitempty"`
}

// StartKiloDeviceAuth initiates the Kilo Code device-authorization flow.
func StartKiloDeviceAuth(ctx context.Context) (*KiloDeviceCode, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, KiloDeviceAuthCodes, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", KiloUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kilo device auth request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("too many pending kilo authorizations; try again later")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("kilo device auth returned status %d", resp.StatusCode)
	}

	var out KiloDeviceCode
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Code == "" || out.VerificationURL == "" {
		return nil, fmt.Errorf("kilo device auth returned no code")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 300
	}
	return &out, nil
}

// PollKiloDeviceAuth polls for the user's approval of a Kilo device code.
func PollKiloDeviceAuth(ctx context.Context, code string) (*KiloPollResult, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	url := KiloDeviceAuthCodes + "/" + code
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", KiloUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kilo poll request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusAccepted: // 202
		return &KiloPollResult{Status: "pending"}, nil
	case http.StatusForbidden: // 403
		return &KiloPollResult{Status: "denied"}, nil
	case http.StatusGone: // 410
		return &KiloPollResult{Status: "expired"}, nil
	case http.StatusOK:
		var out KiloPollResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, err
		}
		if out.Status == "" {
			out.Status = "approved"
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("kilo poll returned status %d", resp.StatusCode)
	}
}

// KiloProviderHeaders returns the required Kilo Gateway headers.
func KiloProviderHeaders(orgID string) map[string]string {
	h := map[string]string{
		"X-KILOCODE-EDITORNAME": "Kilo CLI",
		"X-KILOCODE-FEATURE":    "cli",
		"HTTP-Referer":          "https://kilocode.ai",
		"X-Title":               "Kilo Code",
	}
	if orgID != "" {
		h["X-KILOCODE-ORGANIZATIONID"] = orgID
	}
	return h
}
