package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func readDistFile(t *testing.T, name string) string {
	t.Helper()
	distFS, err := fs.Sub(content, "dist")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	b, err := fs.ReadFile(distFS, name)
	if err != nil {
		t.Fatalf("read dist/%s: %v", name, err)
	}
	return string(b)
}

func TestSPAHandlerExistingFileServed(t *testing.T) {
	h := Handler()
	body := readDistFile(t, "index.txt")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/index.txt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /index.txt status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != body {
		t.Fatalf("GET /index.txt body mismatch")
	}
}

func TestSPAHandlerRootServesIndex(t *testing.T) {
	h := Handler()
	index := readDistFile(t, "index.html")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != index {
		t.Fatalf("GET / did not serve index.html")
	}
}

func TestSPAHandlerNextMissingAssetStill404(t *testing.T) {
	h := Handler()
	for _, p := range []string{
		"/_next/static/chunks/does-not-exist.js",
		"/_next/does-not-exist",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "<!DOCTYPE html>") {
			t.Errorf("GET %s served index.html body instead of 404", p)
		}
	}
}

func TestSPAHandlerUnknownExtensionlessServesIndex(t *testing.T) {
	h := Handler()
	index := readDistFile(t, "index.html")

	for _, p := range []string{
		"/some/deep/path",
		"/some/deep/path/",
		"/?tab=providers&provider=opencode",
		"/dashboard/deep?tab=combos&combo=fast",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", p, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q, want text/html", p, ct)
		}
		if rec.Body.String() != index {
			t.Errorf("GET %s did not serve index.html", p)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/deep/link", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("HEAD /deep/link status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD /deep/link returned %d body bytes, want 0", rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("HEAD /deep/link Content-Type = %q, want text/html", ct)
	}
}

func TestSPAHandlerUnknownPathWithExtension404(t *testing.T) {
	h := Handler()
	for _, p := range []string{
		"/missing.js",
		"/some/missing.css",
		"/deep/link.json",
		"/providers/missing.svg",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "<!DOCTYPE html>") {
			t.Errorf("GET %s served index.html body instead of 404", p)
		}
	}
}

// TestSPAHandlerDashboardDeepPaths asserts the path-based dashboard routes are
// served index.html so the client router can resolve them. These are the URLs
// buildDashboardLocation emits, including percent-encoded ids and combo names.
func TestSPAHandlerDashboardDeepPaths(t *testing.T) {
	h := Handler()
	index := readDistFile(t, "index.html")

	for _, p := range []string{
		"/providers/opencode",
		"/providers/opencode/",
		"/providers/nvidia",
		"/combos/salam",
		"/combos/salam/",
		"/combos/my%20combo",
		"/apikeys",
		"/connect-wizard",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", p, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q, want text/html", p, ct)
		}
		if rec.Body.String() != index {
			t.Errorf("GET %s did not serve index.html", p)
		}
	}
}

func TestSPAHandlerNonGetKeepsFileServerBehaviour(t *testing.T) {
	h := Handler()
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/deep/link", nil))
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /deep/link status = %d, want 404 or 405", method, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "<!DOCTYPE html>") {
			t.Errorf("%s /deep/link served index.html body", method)
		}
	}
}
