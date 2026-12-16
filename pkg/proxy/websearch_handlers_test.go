package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/websearch"
)

// TestWebSearchHandlerStatusCodes pins the HTTP status mapping of the
// /v1/search handlers: client-input errors (missing/empty query, unknown
// provider, GET without q) are HTTP 400, while upstream engine failures
// stay HTTP 500. No t.Parallel: the Bing failure case mutates the
// process-global websearch.BingSearchURL test seam.
func TestWebSearchHandlerStatusCodes(t *testing.T) {
	server := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	handler := server.Handler()

	do := func(method, target, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, target, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// POST with no query at all -> 400.
	rr := do(http.MethodPost, "/v1/search", `{}`)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST {}: got %d, want %d (body %q)", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "query parameter is required") {
		t.Errorf("POST {}: body %q does not contain %q", rr.Body.String(), "query parameter is required")
	}

	// POST with an unknown provider -> 400.
	rr = do(http.MethodPost, "/v1/search", `{"query":"x","provider":"google"}`)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST unknown provider: got %d, want %d (body %q)", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `unknown provider "google"`) {
		t.Errorf("POST unknown provider: body %q does not contain %q", rr.Body.String(), `unknown provider "google"`)
	}

	// GET with an unknown provider -> 400.
	rr = do(http.MethodGet, "/v1/search?q=test&provider=google", "")
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET unknown provider: got %d, want %d (body %q)", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `unknown provider "google"`) {
		t.Errorf("GET unknown provider: body %q does not contain %q", rr.Body.String(), `unknown provider "google"`)
	}

	// GET without q -> 400.
	rr = do(http.MethodGet, "/v1/search", "")
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET no q: got %d, want %d (body %q)", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "q parameter is required") {
		t.Errorf("GET no q: body %q does not contain %q", rr.Body.String(), "q parameter is required")
	}

	// Valid query but the (only) engine fails upstream -> 500.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer upstream.Close()
	oldBingURL := websearch.BingSearchURL
	websearch.BingSearchURL = upstream.URL + "/search"
	t.Cleanup(func() { websearch.BingSearchURL = oldBingURL })

	rr = do(http.MethodPost, "/v1/search", `{"query":"x","provider":"bing"}`)
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("POST failing engine: got %d, want %d (body %q)", rr.Code, http.StatusInternalServerError, rr.Body.String())
	}
}
