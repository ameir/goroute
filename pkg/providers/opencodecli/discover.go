package opencodecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LegacyDefaultURL is the stale v1 default port that older GoRoute configs
// carry for this provider. It is treated as "no URL configured" (auto mode),
// so existing configs migrate without any user edits.
const LegacyDefaultURL = "http://127.0.0.1:4096"

const startCooldown = 30 * time.Second

// Test seams. Production values talk to the real CLI, files, and service.
var (
	ocLookPath         = exec.LookPath
	ocRunStart         = defaultRunStart
	ocProbe            = defaultProbe
	ocHomeDir          = os.UserHomeDir
	ocGetenv           = os.Getenv
	ocNow              = time.Now
	ocStartReadyWait   = 30 * time.Second
	ocStartMu          sync.Mutex
	ocLastStartAttempt time.Time
)

// endpoint is a resolved local service address plus its basic-auth password.
type endpoint struct {
	url      string
	password string
}

// registrationInfo mirrors the OpenCode CLI's service registration file
// ($XDG_STATE_HOME/opencode/service.json), the authoritative discovery
// contract written by `opencode serve --service`.
type registrationInfo struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Password string `json:"password"`
}

// serviceConfig mirrors the user-facing service config
// ($XDG_CONFIG_HOME/opencode/service.json).
type serviceConfig struct {
	Disabled bool   `json:"disabled"`
	Password string `json:"password"`
	Port     int    `json:"port"`
	Hostname string `json:"hostname"`
}

func registrationPath() string {
	if x := strings.TrimSpace(ocGetenv("XDG_STATE_HOME")); x != "" {
		return filepath.Join(x, "opencode", "service.json")
	}
	home, err := ocHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "opencode", "service.json")
}

func serviceConfigPath() string {
	if x := strings.TrimSpace(ocGetenv("XDG_CONFIG_HOME")); x != "" {
		return filepath.Join(x, "opencode", "service.json")
	}
	home, err := ocHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "opencode", "service.json")
}

func readRegistration() (registrationInfo, bool) {
	var reg registrationInfo
	path := registrationPath()
	if path == "" {
		return reg, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return reg, false
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return reg, false
	}
	return reg, true
}

func readServiceConfig() serviceConfig {
	var cfg serviceConfig
	path := serviceConfigPath()
	if path == "" {
		return cfg
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

// envPassword honors the CLI's own env names (see packages/cli/src/env.ts).
func envPassword() string {
	if v := strings.TrimSpace(ocGetenv("OPENCODE_PASSWORD")); v != "" {
		return v
	}
	return strings.TrimSpace(ocGetenv("OPENCODE_SERVER_PASSWORD"))
}

// validServiceURL accepts only loopback http(s) URLs. Registration files are
// local and user-owned, but a tampered/non-loopback URL must never be dialed
// on faith (SSRF guard, same spirit as ValidateBaseURL elsewhere).
func validServiceURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseServiceURL(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "http"); i >= 0 {
			fields := strings.Fields(line[i:])
			if len(fields) > 0 {
				return strings.TrimRight(fields[0], "/")
			}
		}
	}
	return ""
}

// defaultProbe mirrors the CLI client's service probe: GET /api/info with the
// registration password; ready only when the answering pid matches.
func defaultProbe(ctx context.Context, rawURL, password string, expectPID int) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(rawURL, "/")+"/api/info", nil)
	if err != nil {
		return false
	}
	if password != "" {
		req.SetBasicAuth("opencode", password)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var info struct {
		PID     int    `json:"pid"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return false
	}
	if expectPID > 0 && info.PID != expectPID {
		return false
	}
	return true
}

// defaultRunStart runs `opencode service start`, which is the CLI's own
// Service.ensure(): it spawns `serve --service` only when no healthy service
// is registered, mints/persists the password, and prints the service URL.
// The start is detached from request cancellation so a client disconnect
// cannot strand a half-started service.
func defaultRunStart(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "service", "start")
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return parseServiceURL(string(out)), nil
}

// refreshAvailability snapshots CLI availability and config state for
// IsHealthy. It never starts anything; starting happens lazily on demand.
func (p *Provider) refreshAvailability() {
	_, lookErr := ocLookPath("opencode")
	cfg := readServiceConfig()
	regSeen := false
	if path := registrationPath(); path != "" {
		if _, err := os.Stat(path); err == nil {
			regSeen = true
		}
	}
	p.mu.Lock()
	p.cliOK = lookErr == nil
	p.disabled = cfg.Disabled
	p.regSeen = regSeen
	p.mu.Unlock()
}

func (p *Provider) endpoint(ctx context.Context) (string, string, error) {
	if p.explicitURL != "" {
		pw := p.explicitKey
		if pw == "" {
			pw = autoPasswordFor(p.explicitURL)
		}
		return p.explicitURL, pw, nil
	}
	p.refreshAvailability()
	ep, err := resolveLocalEndpoint(ctx)
	if err != nil {
		return "", "", err
	}
	p.mu.Lock()
	p.regSeen = true
	p.mu.Unlock()
	return ep.url, ep.password, nil
}

// runningEndpoint resolves ONLY an already-running service endpoint,
// for cleanup work (session delete, interrupt). It never starts
// anything: in auto mode it makes the single registration probe
// (probeRegistration) and otherwise reports false, in which case the
// caller skips silently -- a session on a service that is not running
// is already gone with it. Contrast endpoint()/resolveLocalEndpoint
// above, the normal request path (session create, prompt, poll,
// event subscription), which DOES auto-start the service via
// `opencode service start` when needed. An explicit URL is already a
// pinned, known endpoint, so it is returned as-is (no probe, no
// start possible on that path either).
func (p *Provider) runningEndpoint(ctx context.Context) (url, password string, ok bool) {
	if p.explicitURL != "" {
		pw := p.explicitKey
		if pw == "" {
			pw = autoPasswordFor(p.explicitURL)
		}
		return p.explicitURL, pw, true
	}
	ep, found := probeRegistration(ctx)
	if !found {
		return "", "", false
	}
	return ep.url, ep.password, true
}

// autoPasswordFor resolves a password for an explicitly configured URL:
// matching registration first (authoritative for the running service), then
// the CLI env names, then the service config file.
func autoPasswordFor(rawURL string) string {
	if reg, ok := readRegistration(); ok && reg.Password != "" &&
		strings.TrimSuffix(strings.TrimSpace(reg.URL), "/") == strings.TrimSuffix(strings.TrimSpace(rawURL), "/") {
		return reg.Password
	}
	if pw := envPassword(); pw != "" {
		return pw
	}
	return readServiceConfig().Password
}

func probeRegistration(ctx context.Context) (endpoint, bool) {
	reg, ok := readRegistration()
	if !ok || !validServiceURL(reg.URL) {
		return endpoint{}, false
	}
	if !ocProbe(ctx, reg.URL, reg.Password, reg.PID) {
		return endpoint{}, false
	}
	return endpoint{url: strings.TrimSuffix(reg.URL, "/"), password: reg.Password}, true
}

// resolveLocalEndpoint discovers the local OpenCode service and, when the CLI
// is installed but nothing is running, starts it. An explicit
// `disabled: true` in service.json is respected: that is the CLI client's own
// "do not use the managed service" signal.
func resolveLocalEndpoint(ctx context.Context) (endpoint, error) {
	if ep, ok := probeRegistration(ctx); ok {
		return ep, nil
	}

	if readServiceConfig().Disabled {
		return endpoint{}, fmt.Errorf("local opencode service is disabled in %s (disabled: true); run `opencode service set disabled false` to enable GoRoute auto-start", serviceConfigPath())
	}

	if _, err := ocLookPath("opencode"); err != nil {
		return endpoint{}, fmt.Errorf("opencode CLI not found in PATH and no running local service discovered; install the OpenCode CLI or start `opencode serve` manually")
	}

	// Serialize starts across concurrent requests and throttle retries so a
	// broken install cannot spawn `service start` in a tight loop.
	ocStartMu.Lock()
	defer ocStartMu.Unlock()

	if ep, ok := probeRegistration(ctx); ok {
		return ep, nil
	}
	if readServiceConfig().Disabled {
		return endpoint{}, fmt.Errorf("local opencode service is disabled in %s (disabled: true); run `opencode service set disabled false` to enable GoRoute auto-start", serviceConfigPath())
	}
	if !ocLastStartAttempt.IsZero() && ocNow().Sub(ocLastStartAttempt) < startCooldown {
		return endpoint{}, fmt.Errorf("opencode service start was recently attempted and is not ready yet; retry shortly (see `opencode service status`)")
	}
	ocLastStartAttempt = ocNow()

	startedURL, err := ocRunStart(ctx)
	if err != nil {
		return endpoint{}, fmt.Errorf("starting local opencode service: %w", err)
	}

	// `service start` normally returns only once ready, but tolerate a brief
	// registration lag.
	deadline := ocNow().Add(ocStartReadyWait)
	for {
		if ep, ok := probeRegistration(ctx); ok {
			return ep, nil
		}
		if !ocNow().Before(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Fallback: trust the URL printed by `service start` if it probes healthy
	// with the env/config password (e.g. registration read raced a rewrite).
	if startedURL != "" && validServiceURL(startedURL) {
		pw := envPassword()
		if pw == "" {
			pw = readServiceConfig().Password
		}
		if ocProbe(ctx, startedURL, pw, 0) {
			return endpoint{url: strings.TrimSuffix(startedURL, "/"), password: pw}, nil
		}
		return endpoint{}, fmt.Errorf("opencode service started at %s but did not become ready; check `opencode service status`", startedURL)
	}
	return endpoint{}, fmt.Errorf("opencode service start did not report a usable URL; check `opencode service status`")
}
