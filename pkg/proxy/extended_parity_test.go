package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/auth"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
	"github.com/ziuus/goroute/pkg/websearch"
)

func TestExtendedOmniRouteParitySubsystems(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_parity.db")
	store, err := storage.InitDB(dbPath)
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer store.Close()

	r := router.NewRouter()
	limiter := quota.NewLimiter()
	server := NewServer(r, limiter, false)
	handler := server.Handler()

	// 1. Agent-to-Agent Agent Card
	t.Run("A2A Agent Card", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/.well-known/agent.json", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var card map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &card); err != nil {
			t.Fatalf("failed to parse card: %v", err)
		}
		if card["name"] == "" {
			t.Fatalf("expected non-empty agent card name")
		}
	})

	// 2. A2A Status & Tasks
	t.Run("A2A Tasks Lifecycle", func(t *testing.T) {
		// Status
		req := httptest.NewRequest(http.MethodGet, "/api/a2a/status", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}

		// Create Task
		createBody := `{"skill":"smart-routing","input":"route to fastest"}`
		req = httptest.NewRequest(http.MethodPost, "/api/a2a/tasks", strings.NewReader(createBody))
		req.Header.Set("Content-Type", "application/json")
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d", rr.Code)
		}
		var task map[string]interface{}
		json.Unmarshal(rr.Body.Bytes(), &task)
		taskId := task["id"].(string)

		// Get Task
		req = httptest.NewRequest(http.MethodGet, "/api/a2a/tasks/"+taskId, nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for get task, got %d", rr.Code)
		}

		// Cancel Task
		req = httptest.NewRequest(http.MethodPost, "/api/a2a/tasks/"+taskId+"/cancel", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for cancel task, got %d", rr.Code)
		}
	})

	// 3. Agent Skills Catalog & Coverage
	t.Run("Agent Skills", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/agent-skills", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for skills, got %d", rr.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "/api/agent-skills/coverage", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for coverage, got %d", rr.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "/api/agent-skills/goroute-auth/raw", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for raw skill, got %d", rr.Code)
		}
	})

	// 4. VNC Sessions
	t.Run("VNC Sessions", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/vnc-session", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}

		// Start session
		req = httptest.NewRequest(http.MethodPost, "/api/vnc-session/claude/start", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d", rr.Code)
		}
		var sess map[string]interface{}
		json.Unmarshal(rr.Body.Bytes(), &sess)
		sessId := sess["sessionId"].(string)

		// Harvest
		req = httptest.NewRequest(http.MethodPost, "/api/vnc-session/claude/"+sessId+"/harvest", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for harvest, got %d", rr.Code)
		}

		// Delete
		req = httptest.NewRequest(http.MethodDelete, "/api/vnc-session/claude/"+sessId, nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for delete, got %d", rr.Code)
		}
	})

	// 5. Auth Login & Logout
	t.Run("Auth Lifecycle", func(t *testing.T) {
		// Login now requires a real account. Create one directly in the auth
		// store, then exercise the HTTP surface against it.
		store := auth.GetStore()
		for _, name := range store.ListUsernames() {
			_ = store.DeleteUser(name)
		}
		const testPassword = "parity-test-password"
		if err := store.SetPassword("admin", testPassword); err != nil {
			t.Fatalf("seed account: %v", err)
		}
		t.Cleanup(func() {
			for _, name := range store.ListUsernames() {
				_ = store.DeleteUser(name)
			}
		})

		// A wrong password must be rejected.
		badBody := `{"username":"admin","password":"not-the-password"}`
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(badBody))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for bad password, got %d", rr.Code)
		}

		body := `{"username":"admin","password":"` + testPassword + `"}`
		req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for login, got %d: %s", rr.Code, rr.Body.String())
		}

		cookie := rr.Result().Cookies()
		foundToken := false
		for _, c := range cookie {
			if c.Name == SessionCookieName && c.Value != "" {
				foundToken = true
			}
		}
		if !foundToken {
			t.Fatalf("expected %s cookie to be set", SessionCookieName)
		}

		// Logout
		req = httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for logout, got %d", rr.Code)
		}
	})

	// 6. Web Search
	t.Run("Web Search Endpoints", func(t *testing.T) {
		// Hermetic: serve a trimmed real Bing SERP and point the websearch
		// test seam at it, so this subtest never depends on live network
		// reachability of Bing (Search fails loudly when unreachable).
		// Mutating websearch.BingSearchURL is process-global; safe only
		// because these parity subtests run sequentially (no t.Parallel).
		fixture, err := os.ReadFile(filepath.Join("..", "websearch", "testdata", "bing_results.html"))
		if err != nil {
			t.Fatalf("read bing fixture: %v", err)
		}
		var gotQ, gotCount string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQ = r.URL.Query().Get("q")
			gotCount = r.URL.Query().Get("count")
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(fixture)
		}))
		defer upstream.Close()
		oldSearchURL := websearch.BingSearchURL
		websearch.BingSearchURL = upstream.URL + "/search"
		t.Cleanup(func() { websearch.BingSearchURL = oldSearchURL })

		searchBody := `{"query":"GoRoute high performance","max_results":3}`
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(searchBody))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for search, got %d: %s", rr.Code, rr.Body.String())
		}

		var resp websearch.SearchResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode search response: %v", err)
		}
		if resp.Provider != "bing" {
			t.Errorf("provider = %q, want bing", resp.Provider)
		}
		if resp.Total < 1 || len(resp.Results) < 1 {
			t.Fatalf("expected at least 1 result, got total=%d results=%v", resp.Total, resp.Results)
		}
		if resp.Results[0].URL != "https://opencode.ai/" {
			t.Errorf("first result URL = %q, want decoded destination https://opencode.ai/", resp.Results[0].URL)
		}
		if strings.Contains(resp.Results[0].URL, "/ck/a") {
			t.Errorf("first result URL still a Bing redirect: %q", resp.Results[0].URL)
		}
		if gotQ != "GoRoute high performance" {
			t.Errorf("upstream q = %q, want %q", gotQ, "GoRoute high performance")
		}
		if gotCount != "3" {
			t.Errorf("upstream count = %q, want 3", gotCount)
		}
	})
}
