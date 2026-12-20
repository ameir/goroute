package router

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/resilience"
)

// always400Provider always fails with a non-transient 400 and a client-error
// body, mirroring the production "insufficient credits" BAD_REQUEST.
type always400Provider struct {
	id    string
	calls int
}

func (m *always400Provider) ID() string      { return m.id }
func (m *always400Provider) Type() string    { return "mock" }
func (m *always400Provider) IsHealthy() bool { return true }
func (m *always400Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "claude-3-7-sonnet", Object: "model"}}, nil
}
func (m *always400Provider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (m *always400Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.calls++
	return io.NopCloser(bytes.NewReader([]byte(`{"error":{"type":"BAD_REQUEST","message":"You have insufficient credits."}}`))), false, http.StatusBadRequest, nil
}

// Owner decision: a 400 from a combo target must cool the provider/model
// target down (3-minute base lockout from ClassifyFailure) instead of being
// retried on every request. First request fails over to the healthy backup
// and leaves the primary cooling; a second request within the cooldown must
// skip the primary entirely and go straight to the backup.
func TestRouterComboBadRequestCoolsTarget(t *testing.T) {
	primary := &always400Provider{id: "cd400-combo-primary"}
	backup := &mockProvider{id: "cd400-combo-backup"}
	model := "claude-3-7-sonnet"

	defer resilience.GlobalCooldown.Reset(primary.id + "/" + model)

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)
	r.RegisterCombo("cd400-combo", "failover", []Target{
		{ProviderID: primary.id, Model: model},
		{ProviderID: backup.id, Model: model},
	})

	// Request 1: primary 400, cascade to the healthy backup.
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "cd400-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("expected 200 from backup after primary 400, got %d", status)
	}
	if meta == nil || meta.ProviderID != backup.id {
		t.Errorf("expected failover to %s, got meta %+v", backup.id, meta)
	}
	body.Close()

	// The 400 must have cooled the primary target with the invalid-request
	// 3-minute base lockout.
	if !resilience.GlobalCooldown.IsCooling(primary.id, model) {
		t.Fatal("expected primary to be cooling after a 400, got no cooldown (400/422 were skipped)")
	}
	rem := resilience.GlobalCooldown.CooldownRemaining(primary.id, model)
	if rem <= 0 || rem > 3*time.Minute {
		t.Fatalf("CooldownRemaining = %v, want in (0, 3m] (invalid-request base lockout)", rem)
	}

	// Request 2 within the cooldown: the primary must be skipped, not called.
	body, _, status, meta, err = r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "cd400-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("expected 200 from backup on second request, got %d", status)
	}
	if meta == nil || meta.ProviderID != backup.id {
		t.Errorf("expected second request to go to %s, got meta %+v", backup.id, meta)
	}
	body.Close()

	if primary.calls != 1 {
		t.Errorf("expected primary called exactly once (cooling target skipped), got %d", primary.calls)
	}
	if backup.callCount != 2 {
		t.Errorf("expected backup called twice, got %d", backup.callCount)
	}
}

// Same owner decision on the direct (non-combo) failover path: a 400 leaves
// the provider cooling and the next request skips it.
func TestRouterDirectBadRequestCoolsTarget(t *testing.T) {
	primary := &always400Provider{id: "a-cd400-direct"}
	backup := &mockProvider{id: "b-cd400-direct"}
	model := "unknown/cd400-direct-model"

	defer resilience.GlobalCooldown.Reset(primary.id + "/" + model)

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)

	// Request 1: direct failover candidate order is ID order, so
	// a-cd400-direct (the 400) is tried first.
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    model,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("expected 200 from backup after primary 400, got %d", status)
	}
	if meta == nil || meta.ProviderID != backup.id {
		t.Errorf("expected failover to %s, got meta %+v", backup.id, meta)
	}
	body.Close()

	if !resilience.GlobalCooldown.IsCooling(primary.id, model) {
		t.Fatal("expected primary to be cooling after a direct 400")
	}
	rem := resilience.GlobalCooldown.CooldownRemaining(primary.id, model)
	if rem <= 0 || rem > 3*time.Minute {
		t.Fatalf("CooldownRemaining = %v, want in (0, 3m] (invalid-request base lockout)", rem)
	}

	// Request 2 within the cooldown: primary must be skipped.
	body, _, status, meta, err = r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    model,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("expected 200 from backup on second request, got %d", status)
	}
	if meta == nil || meta.ProviderID != backup.id {
		t.Errorf("expected second request to go to %s, got meta %+v", backup.id, meta)
	}
	body.Close()

	if primary.calls != 1 {
		t.Errorf("expected primary called exactly once (cooling target skipped), got %d", primary.calls)
	}
}
