package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// CommandCodeBase is the Command Code API root (undocumented /alpha/* quota).
const CommandCodeBase = "https://api.commandcode.ai"

// Window is a rolling usage window with an optional cap.
type Window struct {
	Used    float64
	Cap     float64
	HasCap  bool
	ResetAt int64
}

// Snapshot is the real quota state for a provider account.
type Snapshot struct {
	FiveHour *Window
	Weekly   *Window
	Monthly  *Window // balance-only (no cap) when HasCap is false
	Limited  bool
}

func getJSON(ctx context.Context, client *http.Client, url, apiKey string) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("User-Agent", "goroute-quota")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func num(m map[string]interface{}, keys ...string) (float64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if f, ok := v.(float64); ok {
				return f, true
			}
		}
	}
	return 0, false
}

func obj(m map[string]interface{}, key string) map[string]interface{} {
	if v, ok := m[key]; ok {
		if mm, ok := v.(map[string]interface{}); ok {
			return mm
		}
	}
	return nil
}

// planAllowance maps Command Code plan IDs to their monthly credit allowance.
var planAllowance = map[string]float64{
	"individual-go":       10,
	"individual-goat":     100,
	"individual-pro":      30,
	"individual-pro-v1":   80,
	"individual-provider": 15,
	"individual-max":      150,
	"individual-ultra":    300,
	"teams-pro":           40,
}

func planCap(planID string) (float64, bool) {
	if v, ok := planAllowance[planID]; ok {
		return v, true
	}
	// longest-prefix match (e.g. individual-pro-v1 before individual-pro)
	best := ""
	for k := range planAllowance {
		if strings.HasPrefix(planID, k) && len(k) > len(best) {
			best = k
		}
	}
	if best != "" {
		return planAllowance[best], true
	}
	return 0, false
}

// FetchCommandCode queries the undocumented /alpha endpoints for real quota.
func FetchCommandCode(ctx context.Context, apiKey string) (*Snapshot, error) {
	client := &http.Client{Timeout: 8 * time.Second}
	base := strings.TrimRight(CommandCodeBase, "/")
	snap := &Snapshot{}

	// Monthly remaining balance (credits.monthlyCredits) and plan cap.
	var monthlyRemaining *float64
	resp, err := getJSON(ctx, client, base+"/alpha/billing/credits", apiKey)
	if err != nil {
		return nil, err
	}
	root := resp
	if d := obj(resp, "data"); d != nil {
		root = d
	}
	credits := obj(resp, "credits")
	if credits == nil {
		credits = obj(root, "credits")
	}
	if credits != nil {
		if bal, ok := num(credits, "monthlyCredits", "monthly_credits"); ok {
			monthlyRemaining = &bal
		}
	}

	// Plan allowance → monthly cap.
	var monthlyCap float64
	var hasCap bool
	if sub, err := getJSON(ctx, client, base+"/alpha/billing/subscriptions", apiKey); err == nil {
		data := obj(sub, "data")
		if data == nil {
			data = obj(sub, "subscription")
		}
		if data != nil {
			if planID, ok := data["planId"].(string); ok {
				if c, ok := planCap(planID); ok {
					monthlyCap, hasCap = c, true
				}
			}
		}
	}
	if monthlyRemaining != nil && hasCap && monthlyCap > 0 {
		used := monthlyCap - *monthlyRemaining
		if used < 0 {
			used = 0
		}
		snap.Monthly = &Window{Used: used, Cap: monthlyCap, HasCap: true}
	} else if monthlyRemaining != nil {
		snap.Monthly = &Window{Used: *monthlyRemaining} // balance-only
	} else if usageResp, err := getJSON(ctx, client, base+"/alpha/usage/summary", apiKey); err == nil {
		root := usageResp
		if d := obj(usageResp, "data"); d != nil {
			root = d
		}
		if used, ok := num(root, "totalMonthlyCredits", "total_monthly_credits"); ok {
			snap.Monthly = &Window{Used: used}
		}
	}

	// Rolling windows.
	wl := obj(resp, "windowLimits")
	if wl == nil {
		wl = obj(root, "window_limits")
	}
	if wl != nil {
		snap.Limited, _ = wl["limited"].(bool)
		if w := obj(wl, "fiveHour"); w != nil {
			u, _ := num(w, "used")
			c, hc := num(w, "cap")
			ra, _ := num(w, "resetAt")
			snap.FiveHour = &Window{Used: u, Cap: c, HasCap: hc, ResetAt: int64(ra)}
		}
		if w := obj(wl, "weekly"); w != nil {
			u, _ := num(w, "used")
			c, hc := num(w, "cap")
			ra, _ := num(w, "resetAt")
			snap.Weekly = &Window{Used: u, Cap: c, HasCap: hc, ResetAt: int64(ra)}
		}
	}
	return snap, nil
}