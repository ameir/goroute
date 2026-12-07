package proxy

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/oauth"
)

// startClineRefresher periodically refreshes expired Cline access tokens using
// the stored refresh token, so the provider keeps working without re-auth.
func (s *Server) startClineRefresher() {
	go func() {
		s.refreshClineTokens()
		t := time.NewTicker(1 * time.Minute)
		defer t.Stop()
		for range t.C {
			s.refreshClineTokens()
		}
	}()
}

func (s *Server) refreshClineTokens() {
	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return
	}
	changed := false
	for i, p := range cfg.Providers {
		if p.ID != "cline" {
			continue
		}
		for j, a := range p.Accounts {
			if a.RefreshToken == "" || !oauth.ClineTokenExpired(a.APIKey) {
				continue
			}
			tok, rt, _, rErr := oauth.RefreshClineToken(context.Background(), a.RefreshToken)
			if rErr != nil {
				log.Printf("[GoRoute] Cline token refresh failed for %s: %v", a.ID, rErr)
				continue
			}
			cfg.Providers[i].Accounts[j].APIKey = tok
			cfg.Providers[i].Accounts[j].RefreshToken = rt
			changed = true
			log.Printf("[GoRoute] Refreshed Cline access token for %s", a.ID)
		}
	}
	if changed {
		if err := cfg.Save(cfgPath); err == nil {
			_ = s.Reload()
		}
	}
}

// saveOpenAICompatibleProvider upserts an openai-type provider whose credential
// is stored as an AccountConfig (so it appears in the accounts list and works
// with test/toggle/delete). Used by the Kilo Code and Command Code OAuth flows.
func (s *Server) saveOpenAICompatibleProvider(id, baseURL, apiKey, label, refreshToken string, headers map[string]string) error {
	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	if strings.TrimSpace(apiKey) == "" {
		return nil
	}
	if label == "" {
		label = "oauth"
	}
	accID := id + "-oauth"
	newAcc := config.AccountConfig{
		ID:           accID,
		Pool:         "pool1",
		Email:        label,
		APIKey:       apiKey,
		RefreshToken: refreshToken,
		Weight:       1.0,
		Status:       "active",
	}
	newProv := config.ProviderConfig{
		ID:       id,
		Type:     "openai",
		BaseURL:  baseURL,
		Headers:  headers,
		Accounts: []config.AccountConfig{newAcc},
	}
	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			// Preserve any existing accounts; upsert the OAuth account by ID.
			merged := p.Accounts
			replaced := false
			for j, a := range merged {
				if a.ID == accID {
					merged[j] = newAcc
					replaced = true
					break
				}
			}
			if !replaced {
				merged = append(merged, newAcc)
			}
			newProv.Accounts = merged
			cfg.Providers[i] = newProv
			found = true
			break
		}
	}
	if !found {
		cfg.Providers = append(cfg.Providers, newProv)
	}
	if err := cfg.Save(cfgPath); err != nil {
		return err
	}
	_ = s.Reload()
	return nil
}

// GET /api/oauth/kilocode/device-authorize
func (s *Server) handleKiloDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	resp, err := oauth.StartKiloDeviceAuth(r.Context())
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":          "ok",
		"code":            resp.Code,
		"verificationUrl": resp.VerificationURL,
		"expiresIn":       resp.ExpiresIn,
	})
}

// POST /api/oauth/kilocode/device-poll  { code }
func (s *Server) handleKiloDevicePoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Code == "" {
		http.Error(w, "code required", http.StatusBadRequest)
		return
	}

	res, err := oauth.PollKiloDeviceAuth(r.Context(), req.Code)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	if res.Status != "approved" {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": res.Status, "approved": false})
		return
	}
	if res.Token == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "approved but no token received"})
		return
	}

	if err := s.saveOpenAICompatibleProvider("kilocode", oauth.KiloGatewayBase, res.Token, res.UserEmail, "", oauth.KiloProviderHeaders("")); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "save failed: " + err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "ok",
		"approved":  true,
		"provider":  "kilocode",
		"userEmail": res.UserEmail,
	})
}

// GET /api/oauth/cline/device-authorize
func (s *Server) handleClineDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	resp, err := oauth.StartClineDeviceAuth(r.Context())
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":          "ok",
		"code":            resp.DeviceCode,
		"userCode":        resp.UserCode,
		"verificationUrl": resp.VerificationURIComplete,
		"expiresIn":       resp.ExpiresIn,
		"interval":        resp.Interval,
	})
}

// POST /api/oauth/cline/device-poll  { code }
func (s *Server) handleClineDevicePoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Code == "" {
		http.Error(w, "code required", http.StatusBadRequest)
		return
	}
	res, err := oauth.PollClineDeviceAuth(r.Context(), req.Code)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	if res.Status != "approved" {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": res.Status, "approved": false})
		return
	}
	if err := s.saveOpenAICompatibleProvider("cline", oauth.ClineProviderBase, res.Token, res.UserEmail, res.RefreshToken, oauth.ClineProviderHeaders()); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "save failed: " + err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "ok",
		"approved":  true,
		"provider":  "cline",
		"userEmail": res.UserEmail,
	})
}

// POST /api/oauth/commandcode/authorize
func (s *Server) handleCommandCodeAuthorize(w http.ResponseWriter, r *http.Request) {
	flow, err := oauth.StartCommandCodeOAuth(r.Context())
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "ok",
		"state":       flow.State,
		"authUrl":     flow.AuthURL,
		"callbackUrl": flow.CallbackURL,
	})
}

// POST /api/oauth/commandcode/poll  { state }
func (s *Server) handleCommandCodePoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	flow, ok := oauth.GetCommandCodeFlow(req.State)
	if !ok {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "expired", "approved": false})
		return
	}
	switch flow.StateName() {
	case "success":
		cb, _ := flow.Result()
		if err := s.saveOpenAICompatibleProvider("commandcode", oauth.CommandCodeProviderBase, cb.APIKey, cb.UserName, "", oauth.CommandCodeProviderHeaders()); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "save failed: " + err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":    "ok",
			"approved":  true,
			"provider":  "commandcode",
			"userName":  cb.UserName,
			"keyName":   cb.KeyName,
		})
	case "failed":
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "failed", "approved": false, "error": flow.Err().Error()})
	default:
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "pending", "approved": false})
	}
}

// POST /api/oauth/commandcode/manual  { url }
func (s *Server) handleCommandCodeManual(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	cb, err := oauth.ParseCommandCodeCallback(req.URL)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
		return
	}
	// If a matching pending flow exists, deliver through it (enforces state check);
	// otherwise accept the pasted credential directly.
	if flow, ok := oauth.GetCommandCodeFlow(cb.State); ok {
		flow.Deliver(cb)
	}
	if err := s.saveOpenAICompatibleProvider("commandcode", oauth.CommandCodeProviderBase, cb.APIKey, cb.UserName, "", oauth.CommandCodeProviderHeaders()); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "save failed: " + err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "ok",
		"approved":  true,
		"provider":  "commandcode",
		"userName":  cb.UserName,
		"keyName":   cb.KeyName,
	})
}