// Package auth provides username/password authentication for the GoRoute
// dashboard and management API, backed by bcrypt hashes and opaque session
// tokens persisted in SQLite.
//
// Design notes:
//   - Credentials live in the key_value table under namespace "auth", key
//     "users", as a JSON map of username -> record. A single row keeps the
//     write atomic and the record set small.
//   - Sessions live under namespace "auth_sessions", one row per session,
//     keyed by the SHA-256 of the bearer token so a database leak does not
//     hand out usable tokens.
//   - Nothing here is enabled until at least one user exists, which keeps
//     existing single-user local installs working unchanged.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ziuus/goroute/pkg/storage"
)

const (
	usersNamespace    = "auth"
	usersKey          = "users"
	sessionsNamespace = "auth_sessions"

	// SessionTTL is how long a login stays valid without re-authenticating.
	SessionTTL = 30 * 24 * time.Hour

	// MinPasswordLength is the shortest password accepted when setting one.
	MinPasswordLength = 8

	// bcryptCost is deliberately the library default (10): strong enough for
	// an interactive login, fast enough to stay under a second on small hosts.
	bcryptCost = bcrypt.DefaultCost
)

var (
	// ErrNoUsers is returned when authentication is attempted before any
	// account has been created.
	ErrNoUsers = errors.New("no accounts configured")

	// ErrInvalidCredentials covers both unknown user and wrong password so
	// callers cannot enumerate accounts.
	ErrInvalidCredentials = errors.New("invalid username or password")

	// ErrWeakPassword is returned when a password fails the length check.
	ErrWeakPassword = fmt.Errorf("password must be at least %d characters", MinPasswordLength)

	// ErrSessionNotFound is returned when a token does not map to a live session.
	ErrSessionNotFound = errors.New("session not found or expired")

	// ErrInvalidUsername is returned when a username fails ValidateUsername.
	ErrInvalidUsername = errors.New("username must be 1-64 characters, start with a letter or digit, and contain only letters, digits, '.', '_' or '-'")

	// ErrUsernameTaken is returned when a rename targets an existing account.
	ErrUsernameTaken = errors.New("username is already taken")

	// ErrNoCredentialChange is returned when neither username nor password changes.
	ErrNoCredentialChange = errors.New("no changes provided: enter a new username or a new password")
)

// UserRecord is the persisted form of one account.
type UserRecord struct {
	Username     string    `json:"username"`
	PasswordHash string    `json:"passwordHash"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Session is a live login.
type Session struct {
	Token     string    `json:"token"`
	Username  string    `json:"username"`
	CSRFToken string    `json:"csrfToken"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Store manages accounts and sessions.
type Store struct {
	db *storage.DBStore
	mu sync.Mutex
}

var (
	globalStore *Store
	storeOnce   sync.Once
)

// GetStore returns the process-wide auth store.
func GetStore() *Store {
	storeOnce.Do(func() {
		globalStore = &Store{db: storage.GetDB()}
	})
	return globalStore
}

// NewStore builds a store over an explicit database handle (used by tests).
func NewStore(db *storage.DBStore) *Store {
	return &Store{db: db}
}

func (s *Store) loadUsers() (map[string]UserRecord, error) {
	users := make(map[string]UserRecord)
	if s.db == nil {
		return users, nil
	}
	raw, err := s.db.GetKeyValue(usersNamespace, usersKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		// A missing row simply means no accounts yet.
		return users, nil
	}
	if err := json.Unmarshal([]byte(raw), &users); err != nil {
		return nil, fmt.Errorf("decode auth users: %w", err)
	}
	return users, nil
}

func (s *Store) saveUsers(users map[string]UserRecord) error {
	if s.db == nil {
		return errors.New("database not initialized")
	}
	blob, err := json.Marshal(users)
	if err != nil {
		return fmt.Errorf("encode auth users: %w", err)
	}
	return s.db.SetKeyValue(usersNamespace, usersKey, string(blob))
}

// HasUsers reports whether any account exists, i.e. whether login is required.
func (s *Store) HasUsers() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadUsers()
	if err != nil {
		return false
	}
	return len(users) > 0
}

// ListUsernames returns the configured account names, without hashes.
func (s *Store) ListUsernames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadUsers()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(users))
	for name := range users {
		out = append(out, name)
	}
	return out
}

// SetPassword creates or updates an account. The password is bcrypt-hashed
// before it touches storage; the plaintext is never persisted.
//
// When the account already existed, every live session for it is revoked
// after a successful password set (mirroring ChangeCredentials/DeleteUser):
// the out-of-band CLI reset (`goroute auth passwd`) writes through this
// method, and leaving pre-reset sessions valid would defeat the reset.
// Creating a brand-new account (bootstrap/first-account) revokes nothing —
// no sessions can exist for it yet.
func (s *Store) SetPassword(username, password string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required")
	}
	if len(password) < MinPasswordLength {
		return ErrWeakPassword
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	s.mu.Lock()
	users, err := s.loadUsers()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	now := time.Now().UTC()
	rec, existed := users[username]
	rec.Username = username
	rec.PasswordHash = string(hash)
	rec.UpdatedAt = now
	if !existed {
		rec.CreatedAt = now
	}
	users[username] = rec

	err = s.saveUsers(users)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if existed {
		// Best-effort, mirroring DeleteUser/ChangeCredentials: the
		// password just changed, so sessions minted under the old
		// password must not survive it.
		_ = s.RevokeUserSessions(username)
	}
	return nil
}

// DeleteUser removes an account and invalidates its sessions.
func (s *Store) DeleteUser(username string) error {
	username = strings.TrimSpace(username)

	s.mu.Lock()
	users, err := s.loadUsers()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if _, ok := users[username]; !ok {
		s.mu.Unlock()
		return fmt.Errorf("account %q not found", username)
	}
	delete(users, username)
	err = s.saveUsers(users)
	s.mu.Unlock()
	if err != nil {
		return err
	}

	return s.RevokeUserSessions(username)
}

// ValidateUsername reports whether name is acceptable for a dashboard
// account: 1-64 characters, starting with a letter or digit, containing only
// letters, digits, '.', '_' or '-'. It is applied when a signed-in user
// renames their account (ChangeCredentials); SetPassword stays permissive for
// the CLI/bootstrap paths so an existing account is never stranded, and a
// rename to the unchanged (legacy) name is allowed without re-validation.
func ValidateUsername(name string) error {
	if len(name) < 1 || len(name) > 64 {
		return ErrInvalidUsername
	}
	for i, r := range name {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !isAlnum {
				return ErrInvalidUsername
			}
			continue
		}
		if !isAlnum && r != '.' && r != '_' && r != '-' {
			return ErrInvalidUsername
		}
	}
	return nil
}

// ChangeCredentials renames the account and/or rotates its password after
// verifying the current password. Empty newUsername keeps the current name and
// empty newPassword keeps the current password; at least one must change.
// The new password must satisfy MinPasswordLength and is bcrypt-hashed like
// SetPassword. All validation and hashing happen before the single users-row
// write, so a failed change leaves the stored credentials untouched. On
// success every session for the old username is revoked (including the
// caller's), so the user must sign in again with the new credentials; the
// returned username is the effective name after the change.
func (s *Store) ChangeCredentials(currentUsername, currentPassword, newUsername, newPassword string) (string, error) {
	currentUsername = strings.TrimSpace(currentUsername)
	target := strings.TrimSpace(newUsername)
	if target == "" {
		target = currentUsername
	}

	s.mu.Lock()
	users, err := s.loadUsers()
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	rec, ok := users[currentUsername]
	if !ok {
		s.mu.Unlock()
		return "", ErrInvalidCredentials
	}
	if err := bcrypt.CompareHashAndPassword([]byte(rec.PasswordHash), []byte(currentPassword)); err != nil {
		s.mu.Unlock()
		return "", ErrInvalidCredentials
	}

	if target != currentUsername {
		if err := ValidateUsername(target); err != nil {
			s.mu.Unlock()
			return "", err
		}
		if _, exists := users[target]; exists {
			s.mu.Unlock()
			return "", ErrUsernameTaken
		}
	}
	if newPassword != "" && len(newPassword) < MinPasswordLength {
		s.mu.Unlock()
		return "", ErrWeakPassword
	}
	if target == currentUsername && newPassword == "" {
		s.mu.Unlock()
		return "", ErrNoCredentialChange
	}

	hash := rec.PasswordHash
	if newPassword != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcryptCost)
		if err != nil {
			s.mu.Unlock()
			return "", fmt.Errorf("hash password: %w", err)
		}
		hash = string(h)
	}

	rec.Username = target
	rec.PasswordHash = hash
	rec.UpdatedAt = time.Now().UTC()
	if target != currentUsername {
		delete(users, currentUsername)
	}
	users[target] = rec

	if err := s.saveUsers(users); err != nil {
		s.mu.Unlock()
		return "", err
	}
	s.mu.Unlock()

	// Best-effort, mirroring DeleteUser: sessions were minted under the old
	// name, so revoke them all. The caller must sign in again.
	_ = s.RevokeUserSessions(currentUsername)
	return target, nil
}

// Authenticate verifies a username/password pair and returns the account name.
// Unknown users and bad passwords return the same error on purpose.
func (s *Store) Authenticate(username, password string) (string, error) {
	username = strings.TrimSpace(username)

	s.mu.Lock()
	users, err := s.loadUsers()
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	s.mu.Unlock()

	if len(users) == 0 {
		return "", ErrNoUsers
	}

	rec, ok := users[username]
	if !ok {
		// Burn comparable time so a missing account is not distinguishable
		// from a wrong password by response timing.
		_ = bcrypt.CompareHashAndPassword(
			[]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"),
			[]byte(password),
		)
		return "", ErrInvalidCredentials
	}

	if err := bcrypt.CompareHashAndPassword([]byte(rec.PasswordHash), []byte(password)); err != nil {
		return "", ErrInvalidCredentials
	}
	return rec.Username, nil
}

func randomToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession mints a new session for an already-authenticated user.
func (s *Store) CreateSession(username string) (*Session, error) {
	token, err := randomToken(32)
	if err != nil {
		return nil, fmt.Errorf("generate session token: %w", err)
	}
	csrf, err := randomToken(24)
	if err != nil {
		return nil, fmt.Errorf("generate csrf token: %w", err)
	}

	now := time.Now().UTC()
	sess := &Session{
		Token:     token,
		Username:  username,
		CSRFToken: csrf,
		CreatedAt: now,
		ExpiresAt: now.Add(SessionTTL),
	}

	blob, err := json.Marshal(sess)
	if err != nil {
		return nil, err
	}
	if s.db == nil {
		return nil, errors.New("database not initialized")
	}
	if err := s.db.SetKeyValue(sessionsNamespace, hashToken(token), string(blob)); err != nil {
		return nil, err
	}
	return sess, nil
}

// ValidateSession resolves a bearer token to its session, rejecting expired ones.
func (s *Store) ValidateSession(token string) (*Session, error) {
	token = strings.TrimSpace(token)
	if token == "" || s.db == nil {
		return nil, ErrSessionNotFound
	}

	raw, err := s.db.GetKeyValue(sessionsNamespace, hashToken(token))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, ErrSessionNotFound
	}

	var sess Session
	if err := json.Unmarshal([]byte(raw), &sess); err != nil {
		return nil, ErrSessionNotFound
	}
	if time.Now().UTC().After(sess.ExpiresAt) {
		_ = s.db.DeleteKeyValue(sessionsNamespace, hashToken(token))
		return nil, ErrSessionNotFound
	}
	// The stored record is authoritative for identity, but the token itself
	// comes from the caller; confirm they match without leaking timing.
	if subtle.ConstantTimeCompare([]byte(sess.Token), []byte(token)) != 1 {
		return nil, ErrSessionNotFound
	}
	return &sess, nil
}

// RevokeSession deletes one session.
func (s *Store) RevokeSession(token string) error {
	if s.db == nil || strings.TrimSpace(token) == "" {
		return nil
	}
	return s.db.DeleteKeyValue(sessionsNamespace, hashToken(token))
}

// RevokeUserSessions drops every session belonging to a user.
func (s *Store) RevokeUserSessions(username string) error {
	if s.db == nil {
		return nil
	}
	keys, err := s.db.ListKeyValueKeys(sessionsNamespace)
	if err != nil {
		return err
	}
	for _, k := range keys {
		raw, err := s.db.GetKeyValue(sessionsNamespace, k)
		if err != nil {
			continue
		}
		var sess Session
		if err := json.Unmarshal([]byte(raw), &sess); err != nil {
			continue
		}
		if sess.Username == username {
			_ = s.db.DeleteKeyValue(sessionsNamespace, k)
		}
	}
	return nil
}

// ValidateCSRF checks a presented CSRF token against the session's token.
func (s *Store) ValidateCSRF(sess *Session, presented string) bool {
	if sess == nil || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.CSRFToken), []byte(presented)) == 1
}

// DefaultBootstrapUser is the account created on first startup.
const DefaultBootstrapUser = "root"

// BootstrapCredentialsPath is where first-run credentials are written so the
// operator can find them without digging through the database.
const BootstrapCredentialsPath = "/tmp/goroute.txt"

// BootstrapResult describes what first-run bootstrap did.
type BootstrapResult struct {
	Created  bool   `json:"created"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	Path     string `json:"path,omitempty"`
}

// generatePassword returns a URL-safe random password of the requested length.
func generatePassword(length int) (string, error) {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	if length <= 0 {
		length = 24
	}
	buf := make([]byte, length)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf), nil
}

// BootstrapDefaultUser creates the default account on first startup when no
// account exists yet, and writes the credentials to a file the operator can
// read. It is a no-op once any account exists, so a rotated password is never
// overwritten by a later restart.
//
// The password is generated, never a fixed default: a hardcoded credential on
// a listening port is the same as no authentication at all.
func (s *Store) BootstrapDefaultUser() (BootstrapResult, error) {
	if s.HasUsers() {
		return BootstrapResult{Created: false, Username: DefaultBootstrapUser}, nil
	}

	password, err := generatePassword(24)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("generate bootstrap password: %w", err)
	}

	if err := s.SetPassword(DefaultBootstrapUser, password); err != nil {
		return BootstrapResult{}, fmt.Errorf("create bootstrap account: %w", err)
	}

	res := BootstrapResult{
		Created:  true,
		Username: DefaultBootstrapUser,
		Password: password,
		Path:     BootstrapCredentialsPath,
	}

	// 0600: the file holds a live credential.
	body := fmt.Sprintf(
		"GoRoute dashboard credentials\n"+
			"=============================\n"+
			"URL:      http://127.0.0.1:8128/\n"+
			"Username: %s\n"+
			"Password: %s\n\n"+
			"Generated on first startup. Change it with:\n"+
			"  goroute auth passwd %s\n"+
			"This file is safe to delete once you have the password.\n",
		res.Username, res.Password, res.Username,
	)
	if err := os.WriteFile(BootstrapCredentialsPath, []byte(body), 0600); err != nil {
		// The account exists either way; surface the write failure so the
		// operator knows to reset the password manually.
		return res, fmt.Errorf("write %s: %w", BootstrapCredentialsPath, err)
	}

	return res, nil
}
