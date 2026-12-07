package storage

import (
	"path/filepath"
	"testing"
)

// newTestProxyStore builds a proxy store over a temp database.
func newTestProxyStore(t *testing.T) *ProxyStore {
	t.Helper()
	db, err := InitDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("NewDBStore: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	s := &ProxyStore{db: db}
	s.ensureTables()
	return s
}

func mustCreateProxy(t *testing.T, s *ProxyStore, id, typ string) {
	t.Helper()
	err := s.CreateProxy(ProxyRecord{
		ID:       id,
		Name:     id,
		Type:     typ,
		Host:     "127.0.0.1",
		Port:     1080,
		Username: "u",
		Password: "p",
		Status:   "active",
	})
	if err != nil {
		t.Fatalf("CreateProxy %s: %v", id, err)
	}
}

func TestGlobalAssignmentAppliesToEveryProvider(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_global", "socks5")

	if err := s.SetAssignment("prx_global", "global", ""); err != nil {
		t.Fatalf("SetAssignment: %v", err)
	}

	for _, provider := range []string{"openai", "kiro", "codex", ""} {
		got, err := s.ResolveProxy(provider)
		if err != nil {
			t.Fatalf("ResolveProxy(%q): %v", provider, err)
		}
		if got == nil || got.ID != "prx_global" {
			t.Fatalf("provider %q resolved to %v, want prx_global", provider, got)
		}
	}
}

func TestProviderAssignmentOverridesGlobal(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_global", "socks5")
	mustCreateProxy(t, s, "prx_openai", "socks5")

	if err := s.SetAssignment("prx_global", "global", ""); err != nil {
		t.Fatalf("global assignment: %v", err)
	}
	if err := s.SetAssignment("prx_openai", "provider", "openai"); err != nil {
		t.Fatalf("provider assignment: %v", err)
	}

	// The overridden provider uses its own proxy.
	got, _ := s.ResolveProxy("openai")
	if got == nil || got.ID != "prx_openai" {
		t.Fatalf("openai resolved to %v, want prx_openai", got)
	}

	// Every other provider still uses the global one.
	got, _ = s.ResolveProxy("kiro")
	if got == nil || got.ID != "prx_global" {
		t.Fatalf("kiro resolved to %v, want prx_global", got)
	}
}

func TestProviderAssignmentWithoutGlobal(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_openai", "socks5")
	if err := s.SetAssignment("prx_openai", "provider", "openai"); err != nil {
		t.Fatalf("SetAssignment: %v", err)
	}

	got, _ := s.ResolveProxy("openai")
	if got == nil || got.ID != "prx_openai" {
		t.Fatalf("openai resolved to %v", got)
	}

	// A provider with no assignment and no global falls through to direct.
	got, _ = s.ResolveProxy("kiro")
	if got != nil {
		t.Fatalf("kiro resolved to %v, want nil (direct)", got)
	}
}

func TestNoAssignmentsMeansDirect(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_unused", "socks5")

	got, err := s.ResolveProxy("openai")
	if err != nil {
		t.Fatalf("ResolveProxy: %v", err)
	}
	if got != nil {
		t.Fatalf("resolved to %v with no assignment, want nil", got)
	}
}

func TestInactiveProxyIsTreatedAsAbsent(t *testing.T) {
	s := newTestProxyStore(t)
	err := s.CreateProxy(ProxyRecord{
		ID: "prx_off", Name: "off", Type: "socks5",
		Host: "127.0.0.1", Port: 1080, Status: "inactive",
	})
	if err != nil {
		t.Fatalf("CreateProxy: %v", err)
	}
	if err := s.SetAssignment("prx_off", "global", ""); err != nil {
		t.Fatalf("SetAssignment: %v", err)
	}

	got, _ := s.ResolveProxy("openai")
	if got != nil {
		t.Fatalf("inactive proxy still resolved: %v", got)
	}
}

func TestClearAssignmentRestoresDirect(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_global", "socks5")
	if err := s.SetAssignment("prx_global", "global", ""); err != nil {
		t.Fatalf("SetAssignment: %v", err)
	}
	if got, _ := s.ResolveProxy("openai"); got == nil {
		t.Fatal("assignment did not take effect")
	}

	if err := s.ClearAssignment("global", ""); err != nil {
		t.Fatalf("ClearAssignment: %v", err)
	}
	if got, _ := s.ResolveProxy("openai"); got != nil {
		t.Fatalf("assignment survived clear: %v", got)
	}
}

func TestAssignmentReplacesRatherThanDuplicates(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_a", "socks5")
	mustCreateProxy(t, s, "prx_b", "socks5")

	if err := s.SetAssignment("prx_a", "provider", "openai"); err != nil {
		t.Fatalf("first assignment: %v", err)
	}
	if err := s.SetAssignment("prx_b", "provider", "openai"); err != nil {
		t.Fatalf("second assignment: %v", err)
	}

	got, _ := s.ResolveProxy("openai")
	if got == nil || got.ID != "prx_b" {
		t.Fatalf("openai resolved to %v, want prx_b (the newer assignment)", got)
	}

	list, err := s.ListAssignments()
	if err != nil {
		t.Fatalf("ListAssignments: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 assignment after replacement, got %d", len(list))
	}
}

func TestAssignmentValidatesScope(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_a", "socks5")

	if err := s.SetAssignment("prx_a", "bogus", "x"); err == nil {
		t.Fatal("invalid scope accepted")
	}
	if err := s.SetAssignment("prx_a", "provider", ""); err == nil {
		t.Fatal("provider scope without a scope id accepted")
	}
	if err := s.SetAssignment("prx_missing", "global", ""); err == nil {
		t.Fatal("assignment to a nonexistent proxy accepted")
	}
}

func TestDeleteProxyRemovesItsAssignments(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_a", "socks5")
	if err := s.SetAssignment("prx_a", "global", ""); err != nil {
		t.Fatalf("SetAssignment: %v", err)
	}

	if err := s.DeleteProxy("prx_a"); err != nil {
		t.Fatalf("DeleteProxy: %v", err)
	}

	list, err := s.ListAssignments()
	if err != nil {
		t.Fatalf("ListAssignments: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("dangling assignment left after proxy delete: %+v", list)
	}
	if got, _ := s.ResolveProxy("openai"); got != nil {
		t.Fatalf("deleted proxy still resolved: %v", got)
	}
}

func TestGetProxyReturnsCredentials(t *testing.T) {
	s := newTestProxyStore(t)
	mustCreateProxy(t, s, "prx_a", "socks5")

	got, err := s.GetProxy("prx_a")
	if err != nil {
		t.Fatalf("GetProxy: %v", err)
	}
	if got.Username != "u" || got.Password != "p" {
		t.Fatalf("credentials not returned: %+v", got)
	}

	if _, err := s.GetProxy("nope"); err == nil {
		t.Fatal("GetProxy on a missing id returned no error")
	}
}
