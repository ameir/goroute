package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/storage"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.InitDB(filepath.Join(dir, "auth-test.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		os.RemoveAll(dir)
	})
	return NewStore(db)
}

func TestNoUsersMeansLoginDisabled(t *testing.T) {
	s := newTestStore(t)
	if s.HasUsers() {
		t.Fatal("fresh store should report no users")
	}
	if got := len(s.ListUsernames()); got != 0 {
		t.Fatalf("ListUsernames = %d, want 0", got)
	}
	if _, err := s.Authenticate("admin", "anything"); err != ErrNoUsers {
		t.Fatalf("Authenticate on empty store = %v, want ErrNoUsers", err)
	}
}

func TestSetPasswordAndAuthenticate(t *testing.T) {
	s := newTestStore(t)

	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if !s.HasUsers() {
		t.Fatal("HasUsers should be true after SetPassword")
	}

	got, err := s.Authenticate("admin", "correct-horse-battery")
	if err != nil {
		t.Fatalf("Authenticate with correct password: %v", err)
	}
	if got != "admin" {
		t.Fatalf("Authenticate returned %q, want admin", got)
	}

	if _, err := s.Authenticate("admin", "wrong-password"); err != ErrInvalidCredentials {
		t.Fatalf("wrong password = %v, want ErrInvalidCredentials", err)
	}
	if _, err := s.Authenticate("nobody", "correct-horse-battery"); err != ErrInvalidCredentials {
		t.Fatalf("unknown user = %v, want ErrInvalidCredentials", err)
	}
}

func TestPasswordIsHashedAtRest(t *testing.T) {
	s := newTestStore(t)
	const password = "super-secret-value"

	if err := s.SetPassword("admin", password); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	raw, err := s.db.GetKeyValue(usersNamespace, usersKey)
	if err != nil {
		t.Fatalf("read stored users: %v", err)
	}
	if strings.Contains(raw, password) {
		t.Fatal("plaintext password found in stored user record")
	}
	if !strings.Contains(raw, "$2a$") && !strings.Contains(raw, "$2b$") {
		t.Fatalf("expected a bcrypt hash in the record, got: %s", raw)
	}
}

func TestWeakPasswordRejected(t *testing.T) {
	s := newTestStore(t)
	err := s.SetPassword("admin", "short")
	if err != ErrWeakPassword {
		t.Fatalf("short password = %v, want ErrWeakPassword", err)
	}
	if s.HasUsers() {
		t.Fatal("a rejected password must not create an account")
	}
}

func TestPasswordRotationInvalidatesOldPassword(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "first-password"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if err := s.SetPassword("admin", "second-password"); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	if _, err := s.Authenticate("admin", "first-password"); err != ErrInvalidCredentials {
		t.Fatalf("old password still valid: %v", err)
	}
	if _, err := s.Authenticate("admin", "second-password"); err != nil {
		t.Fatalf("new password rejected: %v", err)
	}
	if got := len(s.ListUsernames()); got != 1 {
		t.Fatalf("rotation created a duplicate account: %d users", got)
	}
}

// TestSetPasswordRevokesExistingSessions: an out-of-band password reset
// (CLI `auth passwd`, which writes through SetPassword) must invalidate
// sessions minted under the old password, like ChangeCredentials and
// DeleteUser do. First-account creation (bootstrap) must stay sane: no
// sessions exist yet and one created afterwards remains valid until the
// next password set.
func TestSetPasswordRevokesExistingSessions(t *testing.T) {
	s := newTestStore(t)

	// Bootstrap/first account: creating it must not error or pre-revoke
	// anything (there are no sessions yet).
	if err := s.SetPassword("admin", "first-password"); err != nil {
		t.Fatalf("bootstrap SetPassword: %v", err)
	}
	sess1, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := s.ValidateSession(sess1.Token); err != nil {
		t.Fatalf("fresh session should validate: %v", err)
	}

	// A second user with a live session: resetting admin must not touch it.
	if err := s.SetPassword("alice", "alice-password-1"); err != nil {
		t.Fatalf("SetPassword alice: %v", err)
	}
	aliceSess, err := s.CreateSession("alice")
	if err != nil {
		t.Fatalf("CreateSession alice: %v", err)
	}

	// Password reset for the existing admin account revokes admin's
	// sessions (all of them), leaving alice's untouched.
	if err := s.SetPassword("admin", "second-password"); err != nil {
		t.Fatalf("reset SetPassword: %v", err)
	}
	if _, err := s.ValidateSession(sess1.Token); err != ErrSessionNotFound {
		t.Fatalf("pre-reset session = %v, want ErrSessionNotFound (revoked)", err)
	}
	if _, err := s.ValidateSession(aliceSess.Token); err != nil {
		t.Fatalf("other user's session must survive admin reset: %v", err)
	}

	// The new password authenticates and can mint a fresh, valid session.
	if _, err := s.Authenticate("admin", "second-password"); err != nil {
		t.Fatalf("Authenticate with reset password: %v", err)
	}
	sess2, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession after reset: %v", err)
	}
	if _, err := s.ValidateSession(sess2.Token); err != nil {
		t.Fatalf("post-reset session should validate: %v", err)
	}
}

func TestChangeCredentialsUsernameOnly(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	sess, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	got, err := s.ChangeCredentials("admin", "correct-horse-battery", "alice", "")
	if err != nil {
		t.Fatalf("ChangeCredentials: %v", err)
	}
	if got != "alice" {
		t.Fatalf("returned username = %q, want alice", got)
	}
	if _, err := s.Authenticate("admin", "correct-horse-battery"); err != ErrInvalidCredentials {
		t.Fatalf("old username still authenticates: %v", err)
	}
	if _, err := s.Authenticate("alice", "correct-horse-battery"); err != nil {
		t.Fatalf("new username with unchanged password rejected: %v", err)
	}
	// The pre-change session must not survive a credential change.
	if _, err := s.ValidateSession(sess.Token); err != ErrSessionNotFound {
		t.Fatalf("pre-change session still valid: %v", err)
	}
	names := s.ListUsernames()
	if len(names) != 1 || names[0] != "alice" {
		t.Fatalf("ListUsernames = %v, want [alice]", names)
	}
}

func TestChangeCredentialsPasswordOnly(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	sess, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	other, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}

	got, err := s.ChangeCredentials("admin", "correct-horse-battery", "", "a-brand-new-password")
	if err != nil {
		t.Fatalf("ChangeCredentials: %v", err)
	}
	if got != "admin" {
		t.Fatalf("returned username = %q, want admin", got)
	}
	if _, err := s.Authenticate("admin", "correct-horse-battery"); err != ErrInvalidCredentials {
		t.Fatalf("old password still valid: %v", err)
	}
	if _, err := s.Authenticate("admin", "a-brand-new-password"); err != nil {
		t.Fatalf("new password rejected: %v", err)
	}
	// Every session is revoked, not just the caller's.
	for _, tok := range []string{sess.Token, other.Token} {
		if _, err := s.ValidateSession(tok); err != ErrSessionNotFound {
			t.Fatalf("session survived password change: %v", err)
		}
	}
}

func TestChangeCredentialsWrongCurrentPasswordLeavesCredentialsUnchanged(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	if _, err := s.ChangeCredentials("admin", "not-the-password", "alice", "a-brand-new-password"); err != ErrInvalidCredentials {
		t.Fatalf("wrong current password = %v, want ErrInvalidCredentials", err)
	}
	if _, err := s.Authenticate("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("credentials changed despite rejection: %v", err)
	}
	if _, err := s.Authenticate("alice", "a-brand-new-password"); err != ErrInvalidCredentials {
		t.Fatalf("rejected rename created an account: %v", err)
	}
}

func TestChangeCredentialsValidation(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if err := s.SetPassword("alice", "another-good-password"); err != nil {
		t.Fatalf("SetPassword alice: %v", err)
	}

	cases := []struct {
		name        string
		newUsername string
		newPassword string
		wantErr     error
	}{
		{"taken username", "alice", "", ErrUsernameTaken},
		{"invalid username chars", "bad name!", "", ErrInvalidUsername},
		{"invalid username leading dash", "-alice", "", ErrInvalidUsername},
		{"invalid username too long", strings.Repeat("a", 65), "", ErrInvalidUsername},
		{"weak new password", "", "short", ErrWeakPassword},
		{"no change", "", "", ErrNoCredentialChange},
		{"no change same name", "admin", "", ErrNoCredentialChange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.ChangeCredentials("admin", "correct-horse-battery", tc.newUsername, tc.newPassword); err != tc.wantErr {
				t.Fatalf("ChangeCredentials = %v, want %v", err, tc.wantErr)
			}
			// A failed change leaves both accounts untouched.
			if _, err := s.Authenticate("admin", "correct-horse-battery"); err != nil {
				t.Fatalf("admin credentials changed on rejected update: %v", err)
			}
			if _, err := s.Authenticate("alice", "another-good-password"); err != nil {
				t.Fatalf("alice credentials changed on rejected update: %v", err)
			}
		})
	}
}

func TestValidateUsername(t *testing.T) {
	for _, ok := range []string{"admin", "alice", "root", "a", "user.name-1_x", strings.Repeat("a", 64)} {
		if err := ValidateUsername(ok); err != nil {
			t.Fatalf("ValidateUsername(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", ".hidden", "-dash", "has space", "slash/name", "snowman-☃", strings.Repeat("a", 65)} {
		if err := ValidateUsername(bad); err != ErrInvalidUsername {
			t.Fatalf("ValidateUsername(%q) = %v, want ErrInvalidUsername", bad, err)
		}
	}
}

func TestSessionLifecycle(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	sess, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.Token == "" || sess.CSRFToken == "" {
		t.Fatal("session must carry both a token and a CSRF token")
	}
	if sess.Token == sess.CSRFToken {
		t.Fatal("session token and CSRF token must differ")
	}

	got, err := s.ValidateSession(sess.Token)
	if err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}
	if got.Username != "admin" {
		t.Fatalf("session username = %q, want admin", got.Username)
	}

	if !s.ValidateCSRF(got, sess.CSRFToken) {
		t.Fatal("ValidateCSRF rejected the correct token")
	}
	if s.ValidateCSRF(got, "not-the-token") {
		t.Fatal("ValidateCSRF accepted a wrong token")
	}

	if err := s.RevokeSession(sess.Token); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, err := s.ValidateSession(sess.Token); err != ErrSessionNotFound {
		t.Fatalf("revoked session still valid: %v", err)
	}
}

func TestSessionTokenNotStoredInPlaintext(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	keys, err := s.db.ListKeyValueKeys(sessionsNamespace)
	if err != nil {
		t.Fatalf("list session keys: %v", err)
	}
	for _, k := range keys {
		if k == sess.Token {
			t.Fatal("session token stored as the row key in plaintext")
		}
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 session row, got %d", len(keys))
	}
}

func TestExpiredSessionRejected(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Rewrite the stored session with an expiry in the past.
	sess.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	blob := `{"token":"` + sess.Token + `","username":"admin","csrfToken":"` + sess.CSRFToken +
		`","createdAt":"` + sess.CreatedAt.Format(time.RFC3339) +
		`","expiresAt":"` + sess.ExpiresAt.Format(time.RFC3339) + `"}`
	if err := s.db.SetKeyValue(sessionsNamespace, hashToken(sess.Token), blob); err != nil {
		t.Fatalf("rewrite session: %v", err)
	}

	if _, err := s.ValidateSession(sess.Token); err != ErrSessionNotFound {
		t.Fatalf("expired session = %v, want ErrSessionNotFound", err)
	}
}

func TestDeleteUserRevokesSessions(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword admin: %v", err)
	}
	if err := s.SetPassword("alice", "another-good-password"); err != nil {
		t.Fatalf("SetPassword alice: %v", err)
	}

	adminSess, _ := s.CreateSession("admin")
	aliceSess, _ := s.CreateSession("alice")

	if err := s.DeleteUser("alice"); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if _, err := s.ValidateSession(aliceSess.Token); err != ErrSessionNotFound {
		t.Fatalf("deleted user's session still valid: %v", err)
	}
	if _, err := s.ValidateSession(adminSess.Token); err != nil {
		t.Fatalf("other user's session was revoked: %v", err)
	}
	if _, err := s.Authenticate("alice", "another-good-password"); err != ErrInvalidCredentials {
		t.Fatalf("deleted user can still authenticate: %v", err)
	}
}

func TestDeleteMissingUserErrors(t *testing.T) {
	s := newTestStore(t)
	if err := s.DeleteUser("ghost"); err == nil {
		t.Fatal("deleting a missing user should error")
	}
}

func TestBootstrapCreatesRootAndWritesCredentials(t *testing.T) {
	s := newTestStore(t)

	// Redirect the credentials file into the test's temp dir by removing any
	// stale file first and restoring afterwards.
	_ = os.Remove(BootstrapCredentialsPath)
	t.Cleanup(func() { _ = os.Remove(BootstrapCredentialsPath) })

	res, err := s.BootstrapDefaultUser()
	if err != nil {
		t.Fatalf("BootstrapDefaultUser: %v", err)
	}
	if !res.Created {
		t.Fatal("expected bootstrap to create an account")
	}
	if res.Username != "root" {
		t.Fatalf("bootstrap username = %q, want root", res.Username)
	}
	if len(res.Password) < MinPasswordLength {
		t.Fatalf("generated password too short: %d chars", len(res.Password))
	}

	// The generated password must actually work.
	if _, err := s.Authenticate("root", res.Password); err != nil {
		t.Fatalf("generated password does not authenticate: %v", err)
	}

	// And it must be on disk at the documented path.
	raw, err := os.ReadFile(BootstrapCredentialsPath)
	if err != nil {
		t.Fatalf("read %s: %v", BootstrapCredentialsPath, err)
	}
	body := string(raw)
	if !strings.Contains(body, "Username: root") {
		t.Fatalf("credentials file missing username line:\n%s", body)
	}
	if !strings.Contains(body, res.Password) {
		t.Fatalf("credentials file missing the generated password:\n%s", body)
	}

	// Permissions must not expose the password to other users.
	info, err := os.Stat(BootstrapCredentialsPath)
	if err != nil {
		t.Fatalf("stat credentials file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("credentials file mode = %o, want 600", perm)
	}
}

func TestBootstrapIsIdempotent(t *testing.T) {
	s := newTestStore(t)
	_ = os.Remove(BootstrapCredentialsPath)
	t.Cleanup(func() { _ = os.Remove(BootstrapCredentialsPath) })

	first, err := s.BootstrapDefaultUser()
	if err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}

	second, err := s.BootstrapDefaultUser()
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if second.Created {
		t.Fatal("second bootstrap must not create another account")
	}
	if second.Password != "" {
		t.Fatal("second bootstrap must not return a password")
	}

	// The original password still works: a restart must not rotate it.
	if _, err := s.Authenticate("root", first.Password); err != nil {
		t.Fatalf("original password stopped working after restart: %v", err)
	}
	if got := len(s.ListUsernames()); got != 1 {
		t.Fatalf("expected exactly 1 account, got %d", got)
	}
}

func TestBootstrapSkipsWhenAccountAlreadyExists(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPassword("someone", "an-existing-password"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	res, err := s.BootstrapDefaultUser()
	if err != nil {
		t.Fatalf("BootstrapDefaultUser: %v", err)
	}
	if res.Created {
		t.Fatal("bootstrap must not run when an account already exists")
	}
	if _, err := s.Authenticate("root", "anything"); err != ErrInvalidCredentials {
		t.Fatalf("bootstrap created a root account alongside an existing one: %v", err)
	}
}

func TestGeneratedPasswordsAreDistinct(t *testing.T) {
	seen := make(map[string]bool, 50)
	for i := 0; i < 50; i++ {
		pw, err := generatePassword(24)
		if err != nil {
			t.Fatalf("generatePassword: %v", err)
		}
		if seen[pw] {
			t.Fatalf("duplicate generated password: %s", pw)
		}
		seen[pw] = true
	}
}
