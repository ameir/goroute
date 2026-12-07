package proxy

import (
	"github.com/ziuus/goroute/pkg/config"
)

// recordKeyUsage attributes token usage to the virtual API key that made the
// request. It is a no-op when the request was unauthenticated or when no keys
// are configured, which is the local single-user default. TrackUsage updates
// the in-memory total and persists it to SQLite.
func (s *Server) recordKeyUsage(key *config.VirtualKey, tokens int) {
	if s == nil || key == nil || tokens <= 0 {
		return
	}
	km := s.keyManager()
	if km == nil {
		return
	}
	km.TrackUsage(key.ID, tokens)
}
