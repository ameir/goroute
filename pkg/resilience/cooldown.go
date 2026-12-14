package resilience

import (
	"strings"
	"sync"
	"time"
)

type CooldownTarget struct {
	ProviderID   string    `json:"provider_id"`
	Model        string    `json:"model"`
	Reason       string    `json:"reason"`
	StatusCode   int       `json:"status_code"`
	CoolingUntil time.Time `json:"cooling_until"`
	Attempts     int       `json:"attempts"`
	Exhausted    bool      `json:"exhausted,omitempty"`
}

type CooldownManager struct {
	mu         sync.RWMutex
	cooldowns  map[string]*CooldownTarget
	defaultTTL time.Duration
}

var GlobalCooldown = NewCooldownManager(30 * time.Second)

// maxCooldown caps exponential backoff so a flapping provider can't be locked
// out indefinitely.
const maxCooldown = 1 * time.Hour

// expBackoff returns base * 2^attempts, capped at maxCooldown. attempts is the
// number of prior consecutive failures (0 on the first failure).
func expBackoff(base time.Duration, attempts int) time.Duration {
	if base <= 0 {
		base = 30 * time.Second
	}
	d := base
	for i := 0; i < attempts && d < maxCooldown; i++ {
		d *= 2
	}
	if d > maxCooldown {
		d = maxCooldown
	}
	return d
}

func NewCooldownManager(defaultTTL time.Duration) *CooldownManager {
	if defaultTTL <= 0 {
		defaultTTL = 30 * time.Second
	}
	return &CooldownManager{
		cooldowns:  make(map[string]*CooldownTarget),
		defaultTTL: defaultTTL,
	}
}

// IsDailyQuotaExhausted checks error text for daily quota exhaustion signals
func IsDailyQuotaExhausted(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "today's quota") ||
		strings.Contains(lower, "daily quota") ||
		strings.Contains(lower, "try again tomorrow") ||
		strings.Contains(lower, "quota_exhausted") ||
		strings.Contains(lower, "exceeded your current quota") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "usage limit reached")
}

func (cm *CooldownManager) MarkCooldown(providerID, model string, statusCode int, reason string, ttl time.Duration) {
	// The caller decides the lockout duration (ClassifyFailure via
	// the router): a daily-quota-looking reason no longer overrides
	// an explicit ttl to a fixed 1h. Reasons such as "Free usage
	// limit reached" carry no reset time, so a 429 without a real
	// Retry-After keeps its short transient lockout; a real
	// Retry-After goes through MarkCooldownExact instead. The
	// exhausted flag below is still recorded for observability.
	exhausted := IsDailyQuotaExhausted(reason)
	if ttl <= 0 {
		ttl = cm.defaultTTL
	}
	key := providerID + "/" + model
	cm.mu.Lock()
	defer cm.mu.Unlock()

	target, exists := cm.cooldowns[key]
	now := time.Now()
	if !exists {
		target = &CooldownTarget{
			ProviderID: providerID,
			Model:      model,
		}
		cm.cooldowns[key] = target
	} else if now.After(target.CoolingUntil) {
		// Previous cooldown elapsed: start a fresh failure streak.
		target.Attempts = 0
	}
	target.Reason = reason
	target.StatusCode = statusCode
	target.Attempts++
	target.Exhausted = exhausted
	target.CoolingUntil = now.Add(expBackoff(ttl, target.Attempts-1))
}

// MarkCooldownExact records a cooldown of exactly ttl: no exponential
// backoff, no maxCooldown cap, and no 1h daily-quota override. It exists
// for upstream-supplied Retry-After values, where ttl is the provider's
// own stated reset time (already clamped by the caller to a sane max);
// a quota reset can legitimately be ~24h, far beyond the 1h cap that
// MarkCooldown applies to ordinary transient failures. The exhausted
// flag is still recorded for observability.
func (cm *CooldownManager) MarkCooldownExact(providerID, model string, statusCode int, reason string, ttl time.Duration) {
	if ttl <= 0 {
		cm.MarkCooldown(providerID, model, statusCode, reason, ttl)
		return
	}
	key := providerID + "/" + model
	cm.mu.Lock()
	defer cm.mu.Unlock()

	target, exists := cm.cooldowns[key]
	now := time.Now()
	if !exists {
		target = &CooldownTarget{
			ProviderID: providerID,
			Model:      model,
		}
		cm.cooldowns[key] = target
	} else if now.After(target.CoolingUntil) {
		// Previous cooldown elapsed: start a fresh failure streak.
		target.Attempts = 0
	}
	target.Reason = reason
	target.StatusCode = statusCode
	target.Attempts++
	target.Exhausted = IsDailyQuotaExhausted(reason)
	target.CoolingUntil = now.Add(ttl)
}

func (cm *CooldownManager) IsCooling(providerID, model string) bool {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	// Check model level
	key := providerID + "/" + model
	if target, exists := cm.cooldowns[key]; exists {
		if time.Now().Before(target.CoolingUntil) {
			return true
		}
	}

	// Check provider level
	if target, exists := cm.cooldowns[providerID]; exists {
		if time.Now().Before(target.CoolingUntil) {
			return true
		}
	}

	return false
}

// CooldownRemaining returns how long the provider/model (or provider) has left
// in its cooldown, or 0 if it is not cooling.
func (cm *CooldownManager) CooldownRemaining(providerID, model string) time.Duration {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	now := time.Now()
	key := providerID + "/" + model
	if t, ok := cm.cooldowns[key]; ok && now.Before(t.CoolingUntil) {
		return t.CoolingUntil.Sub(now)
	}
	if t, ok := cm.cooldowns[providerID]; ok && now.Before(t.CoolingUntil) {
		return t.CoolingUntil.Sub(now)
	}
	return 0
}

func (cm *CooldownManager) Reset(key string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if key == "" {
		cm.cooldowns = make(map[string]*CooldownTarget)
		return
	}
	delete(cm.cooldowns, key)
}

func (cm *CooldownManager) List() []*CooldownTarget {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	var res []*CooldownTarget
	now := time.Now()
	for _, target := range cm.cooldowns {
		if now.Before(target.CoolingUntil) {
			res = append(res, target)
		}
	}
	return res
}
