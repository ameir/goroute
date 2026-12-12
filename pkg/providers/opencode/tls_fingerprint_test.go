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

// TestTLSImpersonationUnconditional pins that there is no opt-in/opt-out
// surface left: the legacy env var and header values are ignored, the
// free-lane uTLS client is always built, and the legacy header is
// stripped so it never leaks upstream.
func TestTLSImpersonationUnconditional(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		headers map[string]string
	}{
		{"no env no header", "", nil},
		{"legacy env off", "0", nil},
		{"legacy env on", "1", nil},
		{"legacy header off", "", map[string]string{"x-goroute-tls-fingerprint": "off"}},
		{"legacy header on", "", map[string]string{"x-goroute-tls-fingerprint": "bun"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOROUTE_OPENCODE_TLS_IMPERSONATE", tc.env)
			prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", tc.headers)
			if prov.freeClient == nil {
				t.Error("free-lane uTLS client must always be built (unconditional impersonation)")
			}
			if v := headerValue(prov.headers, "x-goroute-tls-fingerprint"); v != "" {
				t.Errorf("legacy tls header retained in provider headers (%q), want stripped", v)
			}
		})
	}
}

// TestInferenceClientSelection pins the routing matrix: only
// free-lane + anonymous may touch the uTLS client; authenticated and
// non-free calls always keep the stock client. The legacy "off" header
// no longer changes anything.
func TestInferenceClientSelection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
		"x-goroute-tls-fingerprint": "off",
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
		got := prov.inferenceClient(tc.freeLane, tc.anon)
		if tc.wantFree && got != prov.freeClient {
			t.Errorf("%s: got stock client, want free-lane client", tc.name)
		}
		if !tc.wantFree && got != prov.client {
			t.Errorf("%s: got free-lane client, want stock client", tc.name)
		}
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

// TestFreeLaneUsesUTLSHello drives a real free-lane ChatCompletion
// over the local capture server and asserts the *chat* request's hello
// is the Bun list (the earlier /models fetch, which is not a free-lane
// inference call, keeps the stock hello).
func TestFreeLaneUsesUTLSHello(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "", nil)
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

// TestFreeLaneUsesUTLSHelloWithLegacySwitchOff proves the removed
// switches are inert: even with the legacy env var and header set to
// off, anonymous free-lane chat still sends the Bun hello.
func TestFreeLaneUsesUTLSHelloWithLegacySwitchOff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GOROUTE_OPENCODE_TLS_IMPERSONATE", "0")
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "", map[string]string{
		"x-goroute-tls-fingerprint": "off",
	})
	if prov.freeClient == nil {
		t.Fatal("construction must build the free-lane uTLS client unconditionally")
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

// TestAuthenticatedFreeModelKeepsStockHello proves a keyed free-lane
// request stays on the stock transport even though impersonation is
// unconditional for the anonymous lane.
func TestAuthenticatedFreeModelKeepsStockHello(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	baseURL, cap, lastAuth := startProviderCaptureServer(t)

	prov := NewProvider("opencode", baseURL, "real-key-123", nil)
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
