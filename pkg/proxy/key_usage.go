package proxy

import (
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/storage"
)

// recordKeyUsage attributes token usage to the virtual API key that made the
// request. It is a no-op when the request was unauthenticated or when no keys
// are configured, which is the local single-user default.
func (s *Server) recordKeyUsage(key *config.VirtualKey, tokens int) {
	if s == nil || s.keyMgr == nil || key == nil || tokens <= 0 {
		return
	}
	s.keyMgr.TrackUsage(key.ID, tokens)

	// Persist the running total so usage survives a restart. Failures here
	// must never break an inference response, so the error is dropped.
	if db := storage.GetDB(); db != nil {
		if prev, err := db.GetVirtualKeyUsage(key.ID); err == nil {
			_ = db.SetVirtualKeyUsage(key.ID, prev+tokens)
		}
	}
}
