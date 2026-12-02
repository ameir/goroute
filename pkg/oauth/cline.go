package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Cline (api.cline.bot) uses WorkOS device-code OAuth, then registers the
// WorkOS tokens with Cline to obtain a Cline API token.
// Reference: cline/cline ClineAuthProvider + pi-cline.
const (
	ClineAPIBase          = "https://api.cline.bot"
	ClineProviderBase     = ClineAPIBase + "/api/v1"
	ClineWorkOSBase       = "https://api.workos.com"
	ClineWorkOSClientID   = "client_01K3A541FN8TA3EPPHTD2325AR"
	ClineDeviceAuthURL    = ClineWorkOSBase + "/user_management/authorize/device"
	ClineDeviceTokenURL   = ClineWorkOSBase + "/user_management/authenticate"
	ClineRegisterURL      = ClineAPIBase + "/api/v1/auth/register"
	ClineUserAgent        = "goroute-cline-provider"
	ClineDeviceGrantType  = "urn:ietf:params:oauth:grant-type:device_code"
)

// ClineDeviceCode is the WorkOS device-authorization response.
type ClineDeviceCode struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// ClinePollResult is the outcome of polling + registering.
type ClinePollResult struct {
	Status    string `json:"status"` // pending | approved | denied | expired
	Token     string `json:"token,omitempty"`
	UserEmail string `json:"userEmail,omitempty"`
}

func clineHeaders() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", ClineUserAgent)
	return h
}

// StartClineDeviceAuth initiates the WorkOS device-code flow for Cline.
func StartClineDeviceAuth(ctx context.Context) (*ClineDeviceCode, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	form := url.Values{"client_id": {ClineWorkOSClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ClineDeviceAuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", ClineUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cline device auth request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cline device auth returned status %d", resp.StatusCode)
	}
	var out ClineDeviceCode
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.DeviceCode == "" || out.VerificationURI == "" {
		return nil, fmt.Errorf("cline device auth returned no device code")
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 300
	}
	return &out, nil
}

// PollClineDeviceAuth polls WorkOS for approval, then registers the tokens with
// Cline to obtain a Cline API token.
func PollClineDeviceAuth(ctx context.Context, deviceCode string) (*ClinePollResult, error) {
	client := &http.Client{Timeout: 15 * time.Second}

	form := url.Values{
		"grant_type":  {ClineDeviceGrantType},
		"device_code": {deviceCode},
		"client_id":   {ClineWorkOSClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ClineDeviceTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", ClineUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cline poll request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		switch e.Error {
		case "authorization_pending":
			return &ClinePollResult{Status: "pending"}, nil
		case "slow_down":
			return &ClinePollResult{Status: "pending"}, nil
		case "access_denied":
			return &ClinePollResult{Status: "denied"}, nil
		case "expired_token":
			return &ClinePollResult{Status: "expired"}, nil
		}
		return nil, fmt.Errorf("cline poll returned status %d", resp.StatusCode)
	}

	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return nil, err
	}
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return &ClinePollResult{Status: "pending"}, nil
	}

	// Register WorkOS tokens with Cline to get a Cline API token.
	regBody, _ := json.Marshal(map[string]string{
		"accessToken":  tok.AccessToken,
		"refreshToken": tok.RefreshToken,
	})
	regReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ClineRegisterURL, bytes.NewReader(regBody))
	if err != nil {
		return nil, err
	}
	regReq.Header = clineHeaders()
	regResp, err := client.Do(regReq)
	if err != nil {
		return nil, fmt.Errorf("cline register failed: %w", err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cline register returned status %d", regResp.StatusCode)
	}
	var reg struct {
		Success bool `json:"success"`
		Data    struct {
			AccessToken string `json:"accessToken"`
			UserInfo    struct {
				Email string `json:"email"`
			} `json:"userInfo"`
		} `json:"data"`
	}
	if err := json.NewDecoder(regResp.Body).Decode(&reg); err != nil {
		return nil, err
	}
	if !reg.Success || reg.Data.AccessToken == "" {
		return nil, fmt.Errorf("cline registration did not return a token")
	}
	return &ClinePollResult{
		Status:    "approved",
		Token:     reg.Data.AccessToken,
		UserEmail: reg.Data.UserInfo.Email,
	}, nil
}