package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
)

// buildInfo is the build identity stamped into the binary at link time and
// handed to the server by the serve command (see SetBuildInfo).
type buildInfo struct {
	Version string
	Build   string
}

// buildInfoResponse is the JSON payload of GET /api/build-info.
type buildInfoResponse struct {
	Version string `json:"version,omitempty"`
	Build   string `json:"build"`
}

// resolveBuildID normalizes a stamped build/commit identifier for display:
// surrounding whitespace is trimmed, an empty value (unstamped build) falls
// back to "dev", and a full-length hex commit hash is shortened to 7
// characters so the dashboard always shows the short form. Values that are
// already short (7-12 chars) or are not plain hex pass through unchanged.
func resolveBuildID(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "dev"
	}
	if len(v) > 12 && isHexString(v) {
		return v[:7]
	}
	return v
}

func isHexString(s string) bool {
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return len(s) > 0
}

// SetBuildInfo records the version and build/commit identifier stamped into
// the binary. The serve command calls it once at startup; the zero value
// (never called, as in most tests) resolves to the "dev" fallback.
func (s *Server) SetBuildInfo(version, commit string) {
	s.buildInfo.Store(&buildInfo{
		Version: strings.TrimSpace(version),
		Build:   resolveBuildID(commit),
	})
}

func (s *Server) resolvedBuildInfo() buildInfo {
	if p := s.buildInfo.Load(); p != nil {
		return *p
	}
	return buildInfo{Build: "dev"}
}

// handleBuildInfo reports the stamped build identity so the dashboard can
// show it next to its version label. Like the other management endpoints it
// is not auth-exempt: once a dashboard account exists the auth middleware
// requires a session, matching /api/settings and friends.
func (s *Server) handleBuildInfo(w http.ResponseWriter, r *http.Request) {
	info := s.resolvedBuildInfo()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(buildInfoResponse{
		Version: info.Version,
		Build:   info.Build,
	})
}
