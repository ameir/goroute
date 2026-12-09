package opencodecli

import (
	"context"
	"os"
	"testing"
)

// TestLiveServiceModels is opt-in (GOROUTE_TEST_LIVE_OPENCODE=1): it talks to
// the real local OpenCode service in the developer's HOME. Skipped otherwise
// so CI never starts (or depends on) a local service.
func TestLiveServiceModels(t *testing.T) {
	if os.Getenv("GOROUTE_TEST_LIVE_OPENCODE") != "1" {
		t.Skip("set GOROUTE_TEST_LIVE_OPENCODE=1 to run against the live local service")
	}
	p := New("opencode-cli", "", "", nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models against live service: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("live service returned no models")
	}
	t.Logf("live service models (%d): first=%s", len(models), models[0].ID)
}
