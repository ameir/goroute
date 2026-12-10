package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ziuus/goroute/pkg/auth"
)

type VncSession struct {
	SessionID    string `json:"sessionId"`
	ConnectionID string `json:"connectionId"`
	ProviderID   string `json:"providerId"`
	URL          string `json:"url"`
	Status       string `json:"status"` // "running", "stopped", "harvested"
	StartedAt    string `json:"startedAt"`
	VNCPort      int    `json:"vncPort"`
}

type VncManager struct {
	mu       sync.Mutex
	sessions map[string]*VncSession
}

var globalVncMgr = &VncManager{
	sessions: make(map[string]*VncSession),
}

func (s *Server) registerAuthAndVncRoutes() {
	// Auth login/logout (username + password, bcrypt-backed)
	s.mux.Post("/api/auth/login", s.handleAuthLogin)
	s.mux.Post("/api/auth/logout", s.handleAuthLogout)
	s.mux.Get("/api/auth/session", s.handleAuthSession)
	s.mux.Post("/api/auth/password", s.handleAuthSetPassword)
	s.mux.Post("/api/auth/change-credentials", s.handleAuthChangeCredentials)
	s.mux.Delete("/api/auth/users/{username}", s.handleAuthDeleteUser)
	s.mux.Get("/api/auth/oidc/login", s.handleAuthOidcLogin)
	s.mux.Get("/api/auth/oidc/callback", s.handleAuthOidcCallback)

	// VNC Interactive Login Sessions
	s.mux.Get("/api/vnc-session", s.handleVncList)
	s.mux.Get("/api/vnc-session/{connectionId}", s.handleVncConnectionList)
	s.mux.Post("/api/vnc-session/{connectionId}/start", s.handleVncStart)
	s.mux.Post("/api/vnc-session/{connectionId}/{sessionId}/harvest", s.handleVncHarvest)
	s.mux.Post("/api/vnc-session/{connectionId}/{sessionId}/touch", s.handleVncTouch)
	s.mux.Delete("/api/vnc-session/{connectionId}/{sessionId}", s.handleVncStop)
}

// loginLimiter throttles failed password attempts per client address so a
// remote attacker cannot grind bcrypt-hashed passwords indefinitely.
var loginLimiter = struct {
	sync.Mutex
	fails map[string][]time.Time
}{fails: make(map[string][]time.Time)}

const (
	loginWindow   = time.Minute
	loginMaxFails = 10
)

// loginAllowed reports whether addr may attempt a login now.
func loginAllowed(addr string) bool {
	loginLimiter.Lock()
	defer loginLimiter.Unlock()
	now := time.Now()
	cutoff := now.Add(-loginWindow)
	recent := loginLimiter.fails[addr][:0]
	for _, t := range loginLimiter.fails[addr] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	loginLimiter.fails[addr] = recent
	return len(recent) < loginMaxFails
}

// recordLoginFailure notes a failed attempt for addr.
func recordLoginFailure(addr string) {
	loginLimiter.Lock()
	defer loginLimiter.Unlock()
	loginLimiter.fails[addr] = append(loginLimiter.fails[addr], time.Now())
}

// clearLoginFailures resets the counter after a successful login.
func clearLoginFailures(addr string) {
	loginLimiter.Lock()
	defer loginLimiter.Unlock()
	delete(loginLimiter.fails, addr)
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	addr := r.RemoteAddr
	if !loginAllowed(addr) {
		writeAuthError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
		return
	}

	store := auth.GetStore()
	username, err := store.Authenticate(body.Username, body.Password)
	if err != nil {
		recordLoginFailure(addr)
		switch {
		case errors.Is(err, auth.ErrNoUsers):
			writeAuthError(w, http.StatusConflict, "no accounts configured; set a password with 'goroute auth passwd'")
		case errors.Is(err, auth.ErrInvalidCredentials):
			writeAuthError(w, http.StatusUnauthorized, "invalid username or password")
		default:
			writeAuthError(w, http.StatusInternalServerError, "login failed")
		}
		return
	}
	clearLoginFailures(addr)

	sess, err := store.CreateSession(username)
	if err != nil {
		writeAuthError(w, http.StatusInternalServerError, "could not create session")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sess.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.SessionTTL.Seconds()),
	})
	persistSessionToken(sess.Token)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":   true,
		"username":  sess.Username,
		"token":     sess.Token,
		"csrfToken": sess.CSRFToken,
		"expiresAt": sess.ExpiresAt.Format(time.RFC3339),
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	store := auth.GetStore()
	if token, _ := presentedToken(r); token != "" {
		_ = store.RevokeSession(token)
	}
	clearPersistedSessionToken()

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// handleAuthSession reports the caller's login state without requiring one.
func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	store := auth.GetStore()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if !store.HasUsers() {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated":  true,
			"loginRequired":  false,
			"reason":         "no accounts configured",
			"loopbackBypass": s.loopbackBypassEnabled(),
		})
		return
	}

	token, _ := presentedToken(r)
	sess, err := store.ValidateSession(token)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated":  false,
			"loginRequired":  true,
			"loopbackBypass": s.loopbackBypassEnabled(),
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"authenticated":  true,
		"loginRequired":  true,
		"username":       sess.Username,
		"csrfToken":      sess.CSRFToken,
		"expiresAt":      sess.ExpiresAt.Format(time.RFC3339),
		"loopbackBypass": s.loopbackBypassEnabled(),
	})
}

// handleAuthSetPassword has two disjoint modes:
//
//   - Bootstrap: when no account exists yet it creates the first account and
//     is allowed from loopback only. There is no password to prove yet, and
//     /api/auth/change-credentials cannot serve this case (it needs a
//     session), so this loopback-only creation path is kept.
//   - Rotation: when accounts exist the caller must be authenticated (the
//     route is not auth-exempt, and this handler re-resolves the session so a
//     loopback-bypass pass-through without a token is still refused), the
//     target username must be the caller's own account, and the current
//     password is required and verified via auth.ChangeCredentials, which
//     also revokes every session for the account. A signed-in user therefore
//     cannot set another account's password: previously this handler accepted
//     any body.Username from any authenticated caller with no current-password
//     check, so one signed-in account could take over every other account.
//
// The legacy body field "password" carries the new password ("newPassword"
// and an optional "confirmPassword" are accepted as aliases matching
// /api/auth/change-credentials). The local CLI (`goroute auth passwd`) does
// not use this endpoint; it writes the store directly as the out-of-band
// lockout recovery and legitimately needs no current password.
func (s *Server) handleAuthSetPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username        string `json:"username"`
		Password        string `json:"password"`
		NewPassword     string `json:"newPassword"`
		ConfirmPassword string `json:"confirmPassword"`
		CurrentPassword string `json:"currentPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	store := auth.GetStore()

	// Bootstrap mode: no accounts yet, loopback only.
	if !store.HasUsers() {
		if !isLoopbackRequest(r) {
			writeAuthError(w, http.StatusForbidden, "first account must be created from the local machine")
			return
		}
		newPassword := body.Password
		if newPassword == "" {
			newPassword = body.NewPassword
		}
		if strings.TrimSpace(body.Username) == "" {
			writeAuthError(w, http.StatusBadRequest, "username is required")
			return
		}
		if err := store.SetPassword(body.Username, newPassword); err != nil {
			if errors.Is(err, auth.ErrWeakPassword) {
				writeAuthError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeAuthError(w, http.StatusInternalServerError, "could not set password")
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":  true,
			"username": strings.TrimSpace(body.Username),
		})
		return
	}

	// Rotation mode: caller's own account only, current password required.
	token, _ := presentedToken(r)
	sess, err := store.ValidateSession(token)
	if err != nil {
		writeAuthError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	target := strings.TrimSpace(body.Username)
	if target == "" {
		target = sess.Username
	}
	if target != sess.Username {
		// Generic credentials error: do not confirm whether the named
		// account exists.
		writeAuthError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	newPassword := body.Password
	if newPassword == "" {
		newPassword = body.NewPassword
	}
	if body.CurrentPassword == "" {
		writeAuthError(w, http.StatusBadRequest, "current password is required")
		return
	}
	if body.ConfirmPassword != "" && body.ConfirmPassword != newPassword {
		writeAuthError(w, http.StatusBadRequest, "new password and confirmation do not match")
		return
	}
	if newPassword == "" {
		writeAuthError(w, http.StatusBadRequest, "new password is required")
		return
	}

	addr := r.RemoteAddr
	if !loginAllowed(addr) {
		writeAuthError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
		return
	}

	username, err := store.ChangeCredentials(sess.Username, body.CurrentPassword, "", newPassword)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			recordLoginFailure(addr)
			writeAuthError(w, http.StatusUnauthorized, "current password is incorrect")
		case errors.Is(err, auth.ErrUsernameTaken):
			writeAuthError(w, http.StatusUnauthorized, "invalid username or password")
		case errors.Is(err, auth.ErrWeakPassword), errors.Is(err, auth.ErrInvalidUsername), errors.Is(err, auth.ErrNoCredentialChange):
			writeAuthError(w, http.StatusBadRequest, err.Error())
		default:
			writeAuthError(w, http.StatusInternalServerError, "could not update credentials")
		}
		return
	}
	clearLoginFailures(addr)

	// Sessions were revoked by the store; drop the cookie and any persisted
	// CLI token so no stale credential lingers.
	clearPersistedSessionToken()
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":        true,
		"username":       username,
		"sessionRevoked": true,
	})
}

// handleAuthChangeCredentials lets the signed-in user change their own
// username and/or password. It is deliberately not auth-exempt: the
// middleware requires a session (and CSRF on cookie-authenticated mutations)
// exactly like the other management endpoints, and this handler additionally
// resolves the session itself so a loopback-bypass pass-through without a
// token is still refused. The current password is required for any change.
// On success all of the user's sessions are revoked (see
// auth.ChangeCredentials), so the session cookie is cleared and the client
// must sign in again with the new credentials. No password, hash, or token is
// ever logged or returned.
func (s *Server) handleAuthChangeCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewUsername     string `json:"newUsername"`
		NewPassword     string `json:"newPassword"`
		ConfirmPassword string `json:"confirmPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	store := auth.GetStore()
	token, _ := presentedToken(r)
	sess, err := store.ValidateSession(token)
	if err != nil {
		writeAuthError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	if body.CurrentPassword == "" {
		writeAuthError(w, http.StatusBadRequest, "current password is required")
		return
	}
	if body.NewPassword != "" && body.ConfirmPassword != body.NewPassword {
		writeAuthError(w, http.StatusBadRequest, "new password and confirmation do not match")
		return
	}
	if strings.TrimSpace(body.NewUsername) == "" && body.NewPassword == "" {
		writeAuthError(w, http.StatusBadRequest, "enter a new username or a new password")
		return
	}

	// Reuse the login throttle for current-password attempts so a stolen
	// session is not an unthrottled password oracle (loginAllowed/
	// recordLoginFailure, keyed by client address exactly like login).
	addr := r.RemoteAddr
	if !loginAllowed(addr) {
		writeAuthError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
		return
	}

	username, err := store.ChangeCredentials(sess.Username, body.CurrentPassword, body.NewUsername, body.NewPassword)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			recordLoginFailure(addr)
			writeAuthError(w, http.StatusUnauthorized, "current password is incorrect")
		case errors.Is(err, auth.ErrUsernameTaken):
			// Generic credentials error (login's anti-enumeration stance):
			// do not confirm that the requested name exists.
			writeAuthError(w, http.StatusUnauthorized, "invalid username or password")
		case errors.Is(err, auth.ErrWeakPassword), errors.Is(err, auth.ErrInvalidUsername), errors.Is(err, auth.ErrNoCredentialChange):
			writeAuthError(w, http.StatusBadRequest, err.Error())
		default:
			writeAuthError(w, http.StatusInternalServerError, "could not update credentials")
		}
		return
	}
	clearLoginFailures(addr)

	// Sessions were revoked by the store; drop the cookie and any persisted
	// CLI token so no stale credential lingers.
	clearPersistedSessionToken()
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":        true,
		"username":       username,
		"sessionRevoked": true,
	})
}

// handleAuthDeleteUser removes an account. The last remaining account cannot
// be deleted, since that would silently disable login enforcement.
func (s *Server) handleAuthDeleteUser(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	if username == "" {
		writeAuthError(w, http.StatusBadRequest, "username is required")
		return
	}

	store := auth.GetStore()
	if len(store.ListUsernames()) <= 1 {
		writeAuthError(w, http.StatusConflict, "cannot delete the last account")
		return
	}

	if err := store.DeleteUser(username); err != nil {
		// Generic message: do not echo the requested name back as a
		// not-found confirmation.
		writeAuthError(w, http.StatusNotFound, "account not found")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func (s *Server) handleAuthOidcLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": "OIDC is not configured. Use password login or configure OIDC in ~/.goroute/config.yaml.",
	})
}

func (s *Server) handleAuthOidcCallback(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
}

func (s *Server) handleVncList(w http.ResponseWriter, r *http.Request) {
	globalVncMgr.mu.Lock()
	var sessions []*VncSession
	for _, sess := range globalVncMgr.sessions {
		sessions = append(sessions, sess)
	}
	globalVncMgr.mu.Unlock()

	providers := []map[string]interface{}{
		{"id": "claude", "name": "Anthropic Claude Web", "url": "https://claude.ai/login", "kind": "interactive_login"},
		{"id": "openai", "name": "OpenAI ChatGPT", "url": "https://chatgpt.com/auth/login", "kind": "interactive_login"},
		{"id": "gemini", "name": "Google Gemini", "url": "https://gemini.google.com", "kind": "interactive_login"},
		{"id": "cursor", "name": "Cursor IDE", "url": "https://cursor.com/login", "kind": "interactive_login"},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"sessions":  sessions,
		"providers": providers,
	})
}

func (s *Server) handleVncConnectionList(w http.ResponseWriter, r *http.Request) {
	connID := chi.URLParam(r, "connectionId")
	globalVncMgr.mu.Lock()
	var sessions []*VncSession
	for _, sess := range globalVncMgr.sessions {
		if sess.ConnectionID == connID {
			sessions = append(sessions, sess)
		}
	}
	globalVncMgr.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"connectionId": connID,
		"sessions":     sessions,
	})
}

func (s *Server) handleVncStart(w http.ResponseWriter, r *http.Request) {
	connID := chi.URLParam(r, "connectionId")
	sessID := "vnc_" + strings.ReplaceAll(connID, "-", "_") + "_" + strconvFormat(time.Now().Unix())

	sess := &VncSession{
		SessionID:    sessID,
		ConnectionID: connID,
		ProviderID:   connID,
		URL:          "http://127.0.0.1:6080/vnc.html",
		Status:       "running",
		StartedAt:    time.Now().UTC().Format(time.RFC3339),
		VNCPort:      6080,
	}

	globalVncMgr.mu.Lock()
	globalVncMgr.sessions[sessID] = sess
	globalVncMgr.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(sess)
}

func (s *Server) handleVncHarvest(w http.ResponseWriter, r *http.Request) {
	sessID := chi.URLParam(r, "sessionId")
	globalVncMgr.mu.Lock()
	sess, exists := globalVncMgr.sessions[sessID]
	if exists {
		sess.Status = "harvested"
	}
	globalVncMgr.mu.Unlock()

	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":   true,
		"sessionId": sessID,
		"harvested": true,
	})
}

func (s *Server) handleVncTouch(w http.ResponseWriter, r *http.Request) {
	sessID := chi.URLParam(r, "sessionId")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":   true,
		"sessionId": sessID,
	})
}

func (s *Server) handleVncStop(w http.ResponseWriter, r *http.Request) {
	sessID := chi.URLParam(r, "sessionId")
	globalVncMgr.mu.Lock()
	delete(globalVncMgr.sessions, sessID)
	globalVncMgr.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Session stopped",
	})
}

func strconvFormat(v int64) string {
	return time.Unix(v, 0).Format("150405")
}
