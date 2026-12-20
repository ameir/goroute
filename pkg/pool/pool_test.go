package pool

import (
	"testing"
	"time"
)

func TestAccountPoolFairShareBalancing(t *testing.T) {
	mgr := NewPoolManager()
	p := mgr.GetOrCreatePool("kiro", "balanced")

	accounts := []string{"acc-alice", "acc-bob", "acc-charlie"}
	for _, a := range accounts {
		p.RegisterAccount(a, 1.0)
	}

	// 1. Initial selection should pick any
	first := p.SelectBestAccount(accounts)
	if first == "" {
		t.Fatalf("expected valid account selection")
	}

	// 2. Simulate Alice consuming 5,000 tokens
	p.RecordUsage("acc-alice", 5000)

	// 3. Next selection must NOT pick Alice; it must pick Bob or Charlie (0 tokens)
	second := p.SelectBestAccount(accounts)
	if second == "acc-alice" {
		t.Fatalf("expected fair share to avoid heavy user acc-alice, got %s", second)
	}

	// 4. Simulate Bob consuming 3,000 tokens
	p.RecordUsage("acc-bob", 3000)

	// 5. Next selection must pick Charlie (0 tokens)
	third := p.SelectBestAccount(accounts)
	if third != "acc-charlie" {
		t.Fatalf("expected acc-charlie (lowest usage), got %s", third)
	}

	// 6. Test cooldown
	p.SetCooldown("acc-charlie", 5*time.Minute)
	afterCooldown := p.SelectBestAccount(accounts)
	if afterCooldown == "acc-charlie" {
		t.Fatalf("expected cooling down account not to be selected")
	}
}

func TestSelectBestAccountAllDisabledReturnsEmpty(t *testing.T) {
	for _, mode := range []string{"priority", "failover", "round_robin", "balanced"} {
		t.Run(mode, func(t *testing.T) {
			mgr := NewPoolManager()
			p := mgr.GetOrCreatePool("disabled-"+mode, mode)
			candidates := []string{"acc-1", "acc-2"}
			for _, id := range candidates {
				p.RegisterAccount(id, 1.0)
				p.SetAccountDisabled(id, true)
			}
			if got := p.SelectBestAccount(candidates); got != "" {
				t.Fatalf("SelectBestAccount(all disabled) = %q, want empty", got)
			}
			if !p.AllDisabled(candidates) {
				t.Fatalf("AllDisabled(all disabled) = false, want true")
			}
		})
	}
}

func TestSelectBestAccountMixedDisabledPicksEnabled(t *testing.T) {
	for _, mode := range []string{"priority", "failover", "round_robin", "balanced"} {
		t.Run(mode, func(t *testing.T) {
			mgr := NewPoolManager()
			p := mgr.GetOrCreatePool("mixed-"+mode, mode)
			candidates := []string{"disabled-first", "enabled-second"}
			for _, id := range candidates {
				p.RegisterAccount(id, 1.0)
			}
			p.SetAccountDisabled("disabled-first", true)
			if got := p.SelectBestAccount(candidates); got != "enabled-second" {
				t.Fatalf("SelectBestAccount(mixed) = %q, want enabled-second", got)
			}
			if p.AllDisabled(candidates) {
				t.Fatalf("AllDisabled(mixed) = true, want false")
			}
		})
	}
}

// A pool with no registration for its candidates must still report not-all-
// disabled so nextKey keeps its legacy round-robin fallback.
func TestAllDisabledFalseForUnregisteredCandidates(t *testing.T) {
	p := NewPoolManager().GetOrCreatePool("unregistered", "priority")
	if p.AllDisabled([]string{"k1", "k2"}) {
		t.Fatal("AllDisabled(unregistered) = true, want false")
	}
	if p.AllDisabled(nil) {
		t.Fatal("AllDisabled(nil) = true, want false")
	}
}

// Cooldown fallback for non-disabled accounts must remain: earliest recovery wins.
func TestSelectBestAccountDisabledDoesNotMaskCooldownFallback(t *testing.T) {
	p := NewPoolManager().GetOrCreatePool("cooldown-mix", "priority")
	p.RegisterAccount("disabled", 1.0)
	p.RegisterAccount("cooled-a", 1.0)
	p.RegisterAccount("cooled-b", 1.0)
	p.SetAccountDisabled("disabled", true)
	p.SetCooldown("cooled-a", time.Minute)
	p.SetCooldown("cooled-b", -time.Minute)
	got := p.SelectBestAccount([]string{"disabled", "cooled-a", "cooled-b"})
	if got != "cooled-b" {
		t.Fatalf("SelectBestAccount = %q, want cooled-b (earliest recovery among non-disabled)", got)
	}
}
