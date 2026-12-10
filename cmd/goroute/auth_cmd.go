package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ziuus/goroute/pkg/auth"
	"github.com/ziuus/goroute/pkg/storage"
)

// attachDashboardSession adds the stored dashboard session token to a request
// so CLI calls keep working when the gateway enforces login.
func attachDashboardSession(req *http.Request) {
	if req == nil {
		return
	}
	if token := readDashboardSessionToken(); token != "" {
		req.Header.Set("X-Session-Token", token)
	}
}

// gatewayGet issues a GET against the local gateway with the session token.
func gatewayGet(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	attachDashboardSession(req)
	return (&http.Client{Timeout: 15 * time.Second}).Do(req)
}

// gatewayPostJSON posts a JSON body to the local gateway with the session token.
func gatewayPostJSON(url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	attachDashboardSession(req)
	return (&http.Client{Timeout: 15 * time.Second}).Do(req)
}

// httpResult is a minimal response holder for CLI calls that need the body.
type httpResult struct {
	StatusCode int
	Body       string
}

// httpPostJSON posts a JSON body and returns the status and raw response text.
func httpPostJSON(url string, body []byte) (*httpResult, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &httpResult{StatusCode: resp.StatusCode, Body: string(raw)}, nil
}

// dashboardSessionPath is where a successful dashboard login stores its token
// so CLI subcommands can authenticate against a login-protected gateway.
func dashboardSessionPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".goroute", "dashboard.session")
}

// readDashboardSessionToken returns the stored session token, or "" if absent.
func readDashboardSessionToken() string {
	raw, err := os.ReadFile(dashboardSessionPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// NewAuthPasswdCmd implements `goroute auth passwd [username]`.
//
// It writes the account directly to the local SQLite store, so it works
// whether or not the daemon is running. Password entry is hidden on a TTY and
// falls back to a single stdin line when piped (for automation).
func NewAuthPasswdCmd() *cobra.Command {
	var passwordFlag string
	var deleteFlag bool

	cmd := &cobra.Command{
		Use:   "passwd [username]",
		Short: "Set or rotate the dashboard login password",
		Long: `Set or rotate the username/password used to sign in to the GoRoute dashboard.

Once at least one account exists, the dashboard and management API require a
login. Inference endpoints (/v1/*) keep using virtual API keys instead.

Examples:
  goroute auth passwd                      # set password for "admin"
  goroute auth passwd alice                # set password for "alice"
  goroute auth passwd alice --delete       # remove the account
  GOROUTE_PASSWORD=... goroute auth passwd # non-interactive`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			username := "admin"
			if len(args) > 0 {
				username = strings.TrimSpace(args[0])
			}

			// Auth accounts live in the default SQLite DB (goroute.db, or
			// $GOROUTE_DB_PATH), which is what the running gateway reads via
			// storage.GetDB(). InitDB("") selects exactly that; the vault.json
			// path from defaultPaths is the encrypted-secrets JSON file and
			// must not be used here.
			if _, err := storage.InitDB(""); err != nil {
				return fmt.Errorf("open local database: %w", err)
			}
			store := auth.GetStore()

			if deleteFlag {
				if err := store.DeleteUser(username); err != nil {
					return err
				}
				fmt.Printf("✅ Removed account %q.\n", username)
				if len(store.ListUsernames()) == 0 {
					fmt.Println("   No accounts remain — dashboard login is now disabled.")
				}
				return nil
			}

			password := passwordFlag
			if password == "" {
				password = os.Getenv("GOROUTE_PASSWORD")
			}
			if password == "" {
				if term.IsTerminal(int(os.Stdin.Fd())) {
					fmt.Printf("New password for %q: ", username)
					first, err := term.ReadPassword(int(os.Stdin.Fd()))
					fmt.Println()
					if err != nil {
						return fmt.Errorf("read password: %w", err)
					}
					fmt.Print("Confirm password: ")
					second, err := term.ReadPassword(int(os.Stdin.Fd()))
					fmt.Println()
					if err != nil {
						return fmt.Errorf("read password: %w", err)
					}
					if string(first) != string(second) {
						return fmt.Errorf("passwords do not match")
					}
					password = string(first)
				} else {
					line, err := bufio.NewReader(os.Stdin).ReadString('\n')
					if err != nil && line == "" {
						return fmt.Errorf("read password from stdin: %w", err)
					}
					password = strings.TrimRight(line, "\r\n")
				}
			}

			if err := store.SetPassword(username, password); err != nil {
				return err
			}

			fmt.Printf("✅ Password set for %q.\n", username)
			fmt.Println("   Dashboard login is now required. Sign in at http://127.0.0.1:8128/")
			return nil
		},
	}

	cmd.Flags().StringVar(&passwordFlag, "password", "", "Password to set (omit to be prompted)")
	cmd.Flags().BoolVar(&deleteFlag, "delete", false, "Delete the account instead of setting a password")
	return cmd
}

// NewAuthWhoamiCmd implements `goroute auth whoami`.
func NewAuthWhoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show the dashboard accounts and current login state",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Same default DB as `auth passwd` and the gateway (see there).
			if _, err := storage.InitDB(""); err != nil {
				return fmt.Errorf("open local database: %w", err)
			}
			store := auth.GetStore()

			names := store.ListUsernames()
			if len(names) == 0 {
				fmt.Println("No dashboard accounts configured — login is disabled.")
				fmt.Println("Create one with: goroute auth passwd")
				return nil
			}

			fmt.Printf("Dashboard accounts (%d):\n", len(names))
			for _, n := range names {
				fmt.Printf("  - %s\n", n)
			}

			token := readDashboardSessionToken()
			if token == "" {
				fmt.Println("\nNo stored CLI session. Sign in through the dashboard to create one.")
				return nil
			}
			sess, err := store.ValidateSession(token)
			if err != nil {
				fmt.Println("\nStored CLI session is expired or invalid.")
				return nil
			}
			fmt.Printf("\nCLI session active as %q (expires %s).\n",
				sess.Username, sess.ExpiresAt.Format("2006-01-02 15:04 MST"))
			return nil
		},
	}
}

// NewAuthLoginCmd implements `goroute auth login` for the dashboard itself.
// It authenticates against a running gateway and stores the session token.
func NewAuthDashboardLoginCmd() *cobra.Command {
	var passwordFlag string
	var usernameFlag string

	cmd := &cobra.Command{
		Use:   "signin",
		Short: "Sign in to a running gateway and store the session token for the CLI",
		RunE: func(cmd *cobra.Command, args []string) error {
			if usernameFlag == "" {
				usernameFlag = "admin"
			}
			password := passwordFlag
			if password == "" {
				password = os.Getenv("GOROUTE_PASSWORD")
			}
			if password == "" {
				if !term.IsTerminal(int(os.Stdin.Fd())) {
					return fmt.Errorf("password required: use --password or GOROUTE_PASSWORD")
				}
				fmt.Printf("Password for %q: ", usernameFlag)
				raw, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Println()
				if err != nil {
					return fmt.Errorf("read password: %w", err)
				}
				password = string(raw)
			}

			body, _ := json.Marshal(map[string]string{
				"username": usernameFlag,
				"password": password,
			})
			resp, err := httpPostJSON("http://127.0.0.1:8128/api/auth/login", body)
			if err != nil {
				return fmt.Errorf("gateway not reachable: %w", err)
			}
			if resp.StatusCode != 200 {
				return fmt.Errorf("login rejected (HTTP %d): %s", resp.StatusCode, resp.Body)
			}

			var parsed struct {
				Token    string `json:"token"`
				Username string `json:"username"`
			}
			if err := json.Unmarshal([]byte(resp.Body), &parsed); err != nil {
				return fmt.Errorf("decode login response: %w", err)
			}
			if parsed.Token == "" {
				return fmt.Errorf("login response contained no session token")
			}

			path := dashboardSessionPath()
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(parsed.Token), 0600); err != nil {
				return err
			}

			fmt.Printf("✅ Signed in as %q. Session stored at %s\n", parsed.Username, path)
			return nil
		},
	}

	cmd.Flags().StringVar(&usernameFlag, "username", "admin", "Dashboard username")
	cmd.Flags().StringVar(&passwordFlag, "password", "", "Password (omit to be prompted)")
	return cmd
}

// splitCSV splits a comma-separated flag value into trimmed, non-empty parts.
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
