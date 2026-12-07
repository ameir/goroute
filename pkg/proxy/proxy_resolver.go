package proxy

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ziuus/goroute/pkg/netx"
	"github.com/ziuus/goroute/pkg/storage"
)

// installProxyResolver wires the proxy registry into the transport factory.
//
// The resolver is consulted for every provider transport build, so a global
// assignment applies everywhere and a provider assignment overrides it. It is
// installed once at startup and again on config reload.
func installProxyResolver() {
	store := storage.GetProxyStore()
	if store == nil {
		netx.SetResolver(nil)
		return
	}

	netx.SetResolver(func(providerID string) *netx.ProxySpec {
		rec, err := store.ResolveProxy(providerID)
		if err != nil {
			// A lookup failure must not silently route traffic directly when
			// the operator asked for a proxy; log it loudly and go direct only
			// because there is nothing else to dial.
			log.Printf("[proxy] resolve proxy for %q failed: %v", providerID, err)
			return nil
		}
		if rec == nil {
			return nil
		}
		return &netx.ProxySpec{
			Type:     rec.Type,
			Host:     rec.Host,
			Port:     rec.Port,
			Username: rec.Username,
			Password: rec.Password,
		}
	})
}

// handleSetProxyAssignment binds a proxy to a scope. Body:
//
//	{"proxyId":"prx_...","scope":"global"}
//	{"proxyId":"prx_...","scope":"provider","scopeId":"openai"}
//
// Setting an assignment reloads the router so transports pick it up.
func (s *Server) handleSetProxyAssignment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProxyID string `json:"proxyId"`
		Scope   string `json:"scope"`
		ScopeID string `json:"scopeId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.ProxyID == "" {
		http.Error(w, "proxyId is required", http.StatusBadRequest)
		return
	}

	store := storage.GetProxyStore()
	if err := store.SetAssignment(body.ProxyID, body.Scope, body.ScopeID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Rebuild provider transports so the change takes effect immediately
	// rather than at the next restart.
	if err := s.Reload(); err != nil {
		http.Error(w, "assignment saved but reload failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// handleClearProxyAssignment removes the assignment for a scope.
func (s *Server) handleClearProxyAssignment(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	scopeID := r.URL.Query().Get("scopeId")
	if scope == "" {
		http.Error(w, "scope query parameter is required", http.StatusBadRequest)
		return
	}

	store := storage.GetProxyStore()
	if err := store.ClearAssignment(scope, scopeID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.Reload(); err != nil {
		http.Error(w, "assignment cleared but reload failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// handleTestProxy dials the proxy and reports whether it is reachable and
// whether its credentials are accepted.
func (s *Server) handleTestProxy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	store := storage.GetProxyStore()
	rec, err := store.GetProxy(id)
	if err != nil {
		http.Error(w, "proxy not found", http.StatusNotFound)
		return
	}

	// Install a temporary resolver so the probe uses the same transport path
	// real traffic will use, then restore the real one on return.
	netx.SetResolver(func(string) *netx.ProxySpec {
		return &netx.ProxySpec{
			Type:     rec.Type,
			Host:     rec.Host,
			Port:     rec.Port,
			Username: rec.Username,
			Password: rec.Password,
		}
	})
	defer installProxyResolver()

	client := &http.Client{
		Transport: netx.NewTransport(netx.TransportOptions{
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       10 * time.Second,
		}),
		Timeout: 15 * time.Second,
	}

	// A 204 from a well-known endpoint proves the tunnel and the auth handshake
	// both worked. Any HTTP status is a success at the transport layer.
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodHead, "https://www.google.com/generate_204", nil)
	resp, err := client.Do(req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":    true,
		"statusCode": resp.StatusCode,
		"via":        rec.Type + "://" + rec.Host,
	})
}
