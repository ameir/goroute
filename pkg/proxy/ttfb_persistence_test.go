package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

// localHTTPProvider forwards chat requests to a real local HTTP server so the
// router's RouteMeta.ElapsedMs (header/TTFB timing) is measurably > 0ms.
type localHTTPProvider struct {
	id      string
	baseURL string
}

func (p *localHTTPProvider) ID() string      { return p.id }
func (p *localHTTPProvider) Type() string    { return "openai" }
func (p *localHTTPProvider) IsHealthy() bool { return true }
func (p *localHTTPProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "local-model"}}, nil
}
func (p *localHTTPProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return &providers.EmbeddingResponse{}, nil
}
func (p *localHTTPProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, false, 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		return nil, false, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, false, 0, err
	}
	return resp.Body, resp.Header.Get("Content-Type") == "text/event-stream", resp.StatusCode, nil
}

// TestChatLogTTFBPersistedToSQLite verifies that a non-zero TTFB measured on a
// real upstream HTTP round-trip is persisted to call_logs and returned by the
// call-log APIs (both QueryRecentLogs and QueryFilteredLogs).
func TestChatLogTTFBPersistedToSQLite(t *testing.T) {
	const headerDelay = 20 * time.Millisecond
	const bodyDelay = 25 * time.Millisecond

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(headerDelay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(bodyDelay)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	r := router.NewRouter()
	r.RegisterProvider(&localHTTPProvider{id: "local", baseURL: upstream.URL})
	srv := NewServer(r, quota.NewLimiter(), false)
	srv.SetConfigPaths("", "")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"local/local-model","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	WaitForLogWrites()

	logs := GetRecentLogs()
	if len(logs) == 0 {
		t.Fatal("expected a recorded request log")
	}
	last := logs[len(logs)-1]
	if last.TTFBMs <= 0 {
		t.Fatalf("RequestLog.TTFBMs=%d, want > 0", last.TTFBMs)
	}

	db := storage.GetDB()
	if db == nil {
		t.Fatal("expected an initialized SQLite store")
	}
	recent, err := db.QueryRecentLogs(50, 0)
	if err != nil {
		t.Fatalf("QueryRecentLogs: %v", err)
	}
	var persisted *storage.CallLog
	for i := range recent {
		if recent[i].ID == last.ID {
			persisted = &recent[i]
			break
		}
	}
	if persisted == nil {
		t.Fatalf("request %s not found in call_logs", last.ID)
	}
	if persisted.TTFBMs != last.TTFBMs || persisted.TTFBMs <= 0 {
		t.Errorf("call_logs.ttfb_ms=%d, want %d (>0)", persisted.TTFBMs, last.TTFBMs)
	}
	if persisted.LatencyMs < persisted.TTFBMs {
		t.Errorf("call_logs.latency_ms=%d should be >= ttfb_ms=%d", persisted.LatencyMs, persisted.TTFBMs)
	}

	filtered, err := db.QueryFilteredLogs(storage.CallLogFilter{Search: last.ID})
	if err != nil || len(filtered) != 1 {
		t.Fatalf("QueryFilteredLogs: len=%d err=%v", len(filtered), err)
	}
	if filtered[0].TTFBMs != last.TTFBMs {
		t.Errorf("QueryFilteredLogs ttfb_ms=%d, want %d", filtered[0].TTFBMs, last.TTFBMs)
	}

	// TTFB must also survive the API response / GetLogByID mapping.
	recovered, found := GetLogByID(last.ID)
	if !found || recovered.TTFBMs != last.TTFBMs {
		t.Errorf("GetLogByID: found=%v ttfb_ms=%d, want %d", found, recovered.TTFBMs, last.TTFBMs)
	}
}
