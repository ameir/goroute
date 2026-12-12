package opencode

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/netx"
	"github.com/ziuus/goroute/pkg/providers"
)

// expectedProviderBunCiphers mirrors the pinned list in pkg/netx tests, as
// literal wire values.
var expectedProviderBunCiphers = []uint16{
	0x1301, 0x1302, 0x1303,
	0xc02b, 0xc02f, 0xc02c, 0xc030, 0xcca9, 0xcca8,
	0xc009, 0xc013, 0xc00a, 0xc014,
	0x009c, 0x009d, 0x002f, 0x0035,
}

// TestTLSImpersonateSwitchParsing pins the per-provider header switch,
// including the default: with no header and no env value, impersonation is on.
func TestTLSImpersonateSwitchParsing(t *testing.T) {
	t.Setenv(TLSImpersonateEnv, "")

	cases := []struct {
		value string
		want  bool
	}{
		{"bun", true},
		{"BUN", true},
		{"1", true},
		{"true", true},
		{"on", true},
		{"off", false},
		{"0", false},
		{"false", false},
		{"stock", false},
		// No header at all and no env: impersonation is the default.
		{"", true},
	}
	for _, tc := range cases {
		headers := map[string]string{}
		if tc.value != "" {
			headers[TLSFingerprintHeader] = tc.value
		}
		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", headers)
		if prov.tlsImpersonate != tc.want {
			t.Errorf("header %q: tlsImpersonate = %v, want %v", tc.value, prov.tlsImpersonate, tc.want)
		}
		if (prov.freeClient != nil) != tc.want {
			t.Errorf("header %q: freeClient present = %v, want %v", tc.value, prov.freeClient != nil, tc.want)
		}
		// Reserved config-only: never retained for upstream sending.
		if v := headerValue(prov.headers, TLSFingerprintHeader); v != "" {
			t.Errorf("header %q: %s retained in provider headers (%q), want stripped", tc.value, TLSFingerprintHeader, v)
		}
	}
}

func TestTLSImpersonateEnvSwitch(t *testing.T) {
	t.Setenv(TLSImpersonateEnv, "")
	provDefault := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if !provDefault.tlsImpersonate || provDefault.freeClient == nil {
		t.Error("default (no env, no header) must enable the free-lane client")
	}

	t.Setenv(TLSImpersonateEnv, "1")
	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if !prov.tlsImpersonate || prov.freeClient == nil {
		t.Error("GOROUTE_OPENCODE_TLS_IMPERSONATE=1 did not enable the free-lane client at construction")
	}

	t.Setenv(TLSImpersonateEnv, "0")
	provOff := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if provOff.tlsImpersonate || provOff.freeClient != nil {
		t.Error("GOROUTE_OPENCODE_TLS_IMPERSONATE=0 must not enable impersonation")
	}
}

// TestInferenceClientSelection pins the routing matrix: only
// free-lane + anonymous on an opted-in provider may touch the uTLS
// client; authenticated and non-free calls always keep the stock client.
func TestInferenceClientSelection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TLSImpersonateEnv, "")

	on := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
		TLSFingerprintHeader: "bun",
	})
	cases := []struct {
		name     string
		freeLane bool
		anon     bool
		wantFree bool
	}{
		{"free+anon uses utls", true, true, true},
		{"free+authed uses stock", true, false, false},
		{"nonfree+anon uses stock", false, true, false},
		{"nonfree+authed uses stock", false, false, false},
	}
	for _, tc := range cases {
		got := on.inferenceClient(tc.freeLane, tc.anon)
		if tc.wantFree && got != on.freeClient {
			t.Errorf("%s: got stock client, want free-lane client", tc.name)
		}
		if !tc.wantFree && got != on.client {
			t.Errorf("%s: got free-lane client, want stock client", tc.name)
		}
	}

	off := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
		TLSFingerprintHeader: "off",
	})
	if off.tlsImpersonate || off.freeClient != nil {
		t.Fatal("explicit off header must suppress the free-lane client")
	}
	if got := off.inferenceClient(true, true); got != off.client {
		t.Error("switch off: free+anon must use the stock client")
	}
}

// captureTLSProviderServer is a local TLS server modelled on the netx
// capture server: it records ClientHellos (path-tagged via the handler
// recording request order) and serves the models catalog + a chat SSE
// stream. No upstream contact.
type helloRecord struct {
	ciphers []uint16
}

type providerHelloCapture struct {
	mu     sync.Mutex
	hellos []helloRecord
}

func (c *providerHelloCapture) record(h *tls.ClientHelloInfo) {
	rec := helloRecord{ciphers: append([]uint16(nil), h.CipherSuites...)}
	c.mu.Lock()
	c.hellos = append(c.hellos, rec)
	c.mu.Unlock()
}

func (c *providerHelloCapture) all() []helloRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]helloRecord(nil), c.hellos...)
}

func startProviderCaptureServer(t *testing.T) (baseURL string, cap *providerHelloCapture, lastAuth *string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}

	cap = &providerHelloCapture{}
	auth := ""
	lastAuth = &auth
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"hy4-flash-free","api":{"chat-completions":{}}}]}`))
		case "/chat/completions":
			*lastAuth = r.Header.Get("Authorization")
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"model\":\"hy4-flash-free\",\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	})

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			cap.record(h)
			return nil, nil
		},
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{Handler: handler, TLSConfig: tlsCfg}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return fmt.Sprintf("https://localhost:%d", port), cap, lastAuth
}

// trustLocalTLS points both of a provider's clients at transports that
// accept the capture server's self-signed cert: the stock client gets a
// plain insecure transport, the free client (when present) a fresh uTLS
// transport built with that config. Production construction is untouched;
// this only swaps test transports on the constructed provider.
func trustLocalTLS(p *Provider) {
	insecure := &tls.Config{InsecureSkipVerify: true}
	p.client.Transport = netx.NewTransport(netx.TransportOptions{TLSConfig: insecure})
	if p.freeClient != nil {
		p.freeClient.Transport = netx.NewUTLSTransport(netx.TransportOptions{TLSConfig: insecure})
	}
}

func freeChatRequest() *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
}

// TestFreeLaneUsesUTLSHelloWhenEnabled drives a real free-lane
// ChatCompletion over the local capture server and asserts the *chat*
// request's hello is the Bun list (the earlier /models fetch, which is
// not a free-lane inference call, keeps the stock hello).
func TestFreeLaneUsesUTLSHelloWhenEnabled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TLSImpersonateEnv, "")
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "", map[string]string{TLSFingerprintHeader: "bun"})
	trustLocalTLS(prov)
	prov.SetHarness("SYS", []interface{}{map[string]interface{}{"type": "function", "name": "edit"}})

	body, _, status, err := prov.ChatCompletion(context.Background(), freeChatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	raw, _ := io.ReadAll(body)
	body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, raw)
	}
	if !strings.Contains(string(raw), "Hello") {
		t.Fatalf("collapsed body = %q, want streamed content", raw)
	}
	if *lastAuth != "Bearer public" {
		t.Fatalf("Authorization = %q, want Bearer public on the free lane", *lastAuth)
	}

	hellos := cap.all()
	if len(hellos) == 0 {
		t.Fatal("capture server saw no ClientHello")
	}
	last := hellos[len(hellos)-1]
	if !reflect.DeepEqual(last.ciphers, expectedProviderBunCiphers) {
		t.Errorf("free-lane chat hello ciphers = %x, want Bun list %x", last.ciphers, expectedProviderBunCiphers)
	}
	// The catalog fetch precedes the chat call and uses the stock client.
	if len(hellos) >= 2 && reflect.DeepEqual(hellos[0].ciphers, expectedProviderBunCiphers) {
		t.Error("non-inference /models fetch unexpectedly used the Bun hello")
	}
}

// TestFreeLaneUsesUTLSHelloByDefault proves impersonation is the default:
// no header, no env value, anonymous free-lane chat still sends the Bun hello.
func TestFreeLaneUsesUTLSHelloByDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TLSImpersonateEnv, "")
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "", nil)
	if !prov.tlsImpersonate || prov.freeClient == nil {
		t.Fatal("default construction must build the free-lane uTLS client")
	}
	trustLocalTLS(prov)
	prov.SetHarness("SYS", []interface{}{map[string]interface{}{"type": "function", "name": "edit"}})

	body, _, status, err := prov.ChatCompletion(context.Background(), freeChatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if *lastAuth != "Bearer public" {
		t.Fatalf("Authorization = %q, want Bearer public", *lastAuth)
	}
	hellos := cap.all()
	if len(hellos) == 0 {
		t.Fatal("capture server saw no ClientHello")
	}
	last := hellos[len(hellos)-1]
	if !reflect.DeepEqual(last.ciphers, expectedProviderBunCiphers) {
		t.Errorf("default free-lane hello ciphers = %x, want Bun list %x", last.ciphers, expectedProviderBunCiphers)
	}
}

// TestFreeLaneUsesStockHelloWhenSwitchOff proves the escape hatch: with the
// switch explicitly off there is no free client, and the free-lane request
// reaches the server with Go's stock hello.
func TestFreeLaneUsesStockHelloWhenSwitchOff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TLSImpersonateEnv, "")
	baseURL, cap, _ := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "", map[string]string{
		TLSFingerprintHeader: "off",
	})
	if prov.freeClient != nil {
		t.Fatal("freeClient built despite explicit switch off")
	}
	trustLocalTLS(prov)
	prov.SetHarness("SYS", []interface{}{map[string]interface{}{"type": "function", "name": "edit"}})

	body, _, status, err := prov.ChatCompletion(context.Background(), freeChatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	last := cap.all()
	if len(last) == 0 {
		t.Fatal("capture server saw no ClientHello")
	}
	if reflect.DeepEqual(last[len(last)-1].ciphers, expectedProviderBunCiphers) {
		t.Error("switch-off free-lane request unexpectedly sent the Bun hello")
	}
}

// TestAuthenticatedFreeModelKeepsStockHello proves a keyed free-lane
// request stays on the stock transport even when the switch is on.
func TestAuthenticatedFreeModelKeepsStockHello(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TLSImpersonateEnv, "")
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "real-key-123", map[string]string{TLSFingerprintHeader: "bun"})
	trustLocalTLS(prov)
	prov.SetHarness("SYS", []interface{}{map[string]interface{}{"type": "function", "name": "edit"}})

	body, _, status, err := prov.ChatCompletion(context.Background(), freeChatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if *lastAuth != "Bearer real-key-123" {
		t.Fatalf("Authorization = %q, want the configured key", *lastAuth)
	}
	hellos := cap.all()
	if len(hellos) == 0 {
		t.Fatal("capture server saw no ClientHello")
	}
	if reflect.DeepEqual(hellos[len(hellos)-1].ciphers, expectedProviderBunCiphers) {
		t.Error("authenticated free-lane request unexpectedly used the Bun hello")
	}
}
