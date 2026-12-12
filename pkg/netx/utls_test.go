package netx

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// expectedBunCiphers is the pinned cipher list from the 9router evidence,
// as literal wire values, independent of the utls constants used in
// utls.go so a wrong constant mapping cannot pass silently.
var expectedBunCiphers = []uint16{
	0x1301, 0x1302, 0x1303,
	0xc02b, 0xc02f, 0xc02c, 0xc030, 0xcca9, 0xcca8,
	0xc009, 0xc013, 0xc00a, 0xc014,
	0x009c, 0x009d, 0x002f, 0x0035,
}

// ja4CipherHash is a JA4-shaped fingerprint of just the cipher list: the
// suites sorted ascending, hex-rendered, comma-joined, SHA-256 hashed,
// first 12 hex chars (the width of JA4's truncated hash fields). JA4
// sorts before hashing, so this identifies the suite set exactly the way
// the free-tier gate is reported to.
func ja4CipherHash(ciphers []uint16) string {
	sorted := append([]uint16(nil), ciphers...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	parts := make([]string, len(sorted))
	for i, c := range sorted {
		parts[i] = fmt.Sprintf("%04x", c)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, ",")))
	return hex.EncodeToString(sum[:])[:12]
}

type capturedHello struct {
	serverName      string
	cipherSuites    []uint16
	supportedProtos []string
	supportedCurves []uint16
	sigSchemes      []uint16
	supportedVers   []uint16
}

// helloCapture records every ClientHello a test TLS server sees.
type helloCapture struct {
	mu     sync.Mutex
	hellos []capturedHello
}

func (c *helloCapture) record(h *tls.ClientHelloInfo) {
	rec := capturedHello{serverName: h.ServerName}
	rec.cipherSuites = append(rec.cipherSuites, h.CipherSuites...)
	rec.supportedProtos = append(rec.supportedProtos, h.SupportedProtos...)
	for _, curve := range h.SupportedCurves {
		rec.supportedCurves = append(rec.supportedCurves, uint16(curve))
	}
	for _, ss := range h.SignatureSchemes {
		rec.sigSchemes = append(rec.sigSchemes, uint16(ss))
	}
	rec.supportedVers = append(rec.supportedVers, h.SupportedVersions...)
	c.mu.Lock()
	c.hellos = append(c.hellos, rec)
	c.mu.Unlock()
}

func (c *helloCapture) latest(t *testing.T) capturedHello {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.hellos) == 0 {
		t.Fatal("capture server saw no ClientHello")
	}
	return c.hellos[len(c.hellos)-1]
}

func (c *helloCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.hellos)
}

func mustTestCert(t *testing.T) tls.Certificate {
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
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startCaptureTLSServer serves handler over a local TLS listener that
// records every ClientHello. http2=false disables HTTP/2 server-side
// (ALPN then negotiates http/1.1 only). The returned URL host is
// "localhost" so the client's SNI is the dialed hostname.
func startCaptureTLSServer(t *testing.T, hc *helloCapture, http2Enabled bool, handler http.Handler) string {
	t.Helper()
	cert := mustTestCert(t)
	nextProtos := []string{"http/1.1"}
	if http2Enabled {
		nextProtos = []string{"h2", "http/1.1"}
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   nextProtos,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			hc.record(h)
			return nil, nil
		},
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	srv := &http.Server{Handler: handler, TLSConfig: tlsCfg}
	if !http2Enabled {
		// An explicit empty TLSNextProto map disables HTTP/2 in net/http.
		srv.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return fmt.Sprintf("localhost:%d", port)
}

func insecureTLSConfig() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true}
}

func okHandler(protoMajor *int, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if mu != nil {
			mu.Lock()
			*protoMajor = r.ProtoMajor
			mu.Unlock()
		}
		w.Write([]byte("ok"))
	}
}

// TestUTLSHelloMatchesBunShape proves the uTLS transport's ClientHello is
// the pinned Bun list (exact order), offers h2+http/1.1 ALPN, TLS 1.3 and
// 1.2, the expected groups, and SNI from the dial address -- and that
// HTTP/2 actually runs over the uTLS connection when ALPN picks h2.
func TestUTLSHelloMatchesBunShape(t *testing.T) {
	hc := &helloCapture{}
	var protoMajor int
	var mu sync.Mutex
	addr := startCaptureTLSServer(t, hc, true, okHandler(&protoMajor, &mu))

	client := &http.Client{
		Transport: NewUTLSTransport(TransportOptions{TLSConfig: insecureTLSConfig()}),
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("uTLS request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	hello := hc.latest(t)
	if !reflect.DeepEqual(hello.cipherSuites, expectedBunCiphers) {
		t.Errorf("cipher suites = %x, want exact Bun order %x", hello.cipherSuites, expectedBunCiphers)
	}
	if !reflect.DeepEqual(hello.supportedProtos, []string{"h2", "http/1.1"}) {
		t.Errorf("ALPN offers = %v, want [h2 http/1.1]", hello.supportedProtos)
	}
	if hello.serverName != "localhost" {
		t.Errorf("SNI = %q, want dialed host localhost", hello.serverName)
	}
	if !containsU16(hello.supportedVers, 0x0304) || !containsU16(hello.supportedVers, 0x0303) {
		t.Errorf("supported_versions = %x, want TLS 1.3 (0304) and TLS 1.2 (0303)", hello.supportedVers)
	}
	wantCurves := []uint16{0x001d, 0x0017, 0x0018} // X25519, P-256, P-384
	if !reflect.DeepEqual(hello.supportedCurves, wantCurves) {
		t.Errorf("supported_groups = %v, want %v", hello.supportedCurves, wantCurves)
	}

	mu.Lock()
	gotProto := protoMajor
	mu.Unlock()
	if gotProto != 2 {
		t.Errorf("server saw HTTP/%d, want HTTP/2 over the uTLS conn", gotProto)
	}

	// JA4-shaped cipher hash: matches the pinned list, and is stable
	// across a fresh transport/dial.
	wantHash := ja4CipherHash(expectedBunCiphers)
	if got := ja4CipherHash(hello.cipherSuites); got != wantHash {
		t.Errorf("JA4 cipher hash = %s, want %s", got, wantHash)
	}
	client2 := &http.Client{
		Transport: NewUTLSTransport(TransportOptions{TLSConfig: insecureTLSConfig()}),
		Timeout:   10 * time.Second,
	}
	resp2, err := client2.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("second uTLS request failed: %v", err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if got := ja4CipherHash(hc.latest(t).cipherSuites); got != wantHash {
		t.Errorf("second-dial JA4 cipher hash = %s, want stable %s", got, wantHash)
	}
}

// TestUTLSHTTP1WhenServerRefusesH2 proves the same dialer speaks HTTP/1.1
// when the server negotiates only http/1.1.
func TestUTLSHTTP1WhenServerRefusesH2(t *testing.T) {
	hc := &helloCapture{}
	var protoMajor int
	var mu sync.Mutex
	addr := startCaptureTLSServer(t, hc, false, okHandler(&protoMajor, &mu))

	client := &http.Client{
		Transport: NewUTLSTransport(TransportOptions{TLSConfig: insecureTLSConfig()}),
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("uTLS HTTP/1.1 request failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	mu.Lock()
	gotProto := protoMajor
	mu.Unlock()
	if gotProto != 1 {
		t.Errorf("server saw HTTP/%d, want HTTP/1.1", gotProto)
	}
	if hello := hc.latest(t); !reflect.DeepEqual(hello.cipherSuites, expectedBunCiphers) {
		t.Errorf("cipher suites = %x, want Bun list", hello.cipherSuites)
	}
}

// TestStockHelloDiffersFromBun proves the stock Go transport's hello is
// observably different, so the uTLS assertions above cannot pass by
// accident through the stock path. This is also the "switch off" proof at
// the transport level: NewTransport is what the provider uses when the
// impersonation switch is off.
func TestStockHelloDiffersFromBun(t *testing.T) {
	hc := &helloCapture{}
	addr := startCaptureTLSServer(t, hc, true, okHandler(nil, nil))

	client := &http.Client{
		Transport: NewTransport(TransportOptions{TLSConfig: insecureTLSConfig()}),
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("stock request failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	hello := hc.latest(t)
	if reflect.DeepEqual(hello.cipherSuites, expectedBunCiphers) {
		t.Error("stock Go hello unexpectedly matches the Bun cipher list")
	}
	if ja4CipherHash(hello.cipherSuites) == ja4CipherHash(expectedBunCiphers) {
		t.Errorf("stock JA4 cipher hash collides with Bun hash: %x", hello.cipherSuites)
	}
}

// TestUTLSFallbackOnHandshakeFailure proves that when the uTLS dial
// fails, the request still succeeds via the stock transport, the body is
// intact, and the fallback log line fires exactly once.
func TestUTLSFallbackOnHandshakeFailure(t *testing.T) {
	hc := &helloCapture{}
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Write(b)
	})
	addr := startCaptureTLSServer(t, hc, false, echo)

	rt, ok := NewUTLSTransport(TransportOptions{TLSConfig: insecureTLSConfig()}).(*utlsRoundTripper)
	if !ok {
		t.Fatal("NewUTLSTransport did not return a *utlsRoundTripper (proxy nil expected)")
	}
	rt.dialer.forceErr = errors.New("simulated handshake failure")
	var logLines int
	var logMu sync.Mutex
	rt.logf = func(format string, args ...interface{}) {
		logMu.Lock()
		logLines++
		logMu.Unlock()
	}

	client := &http.Client{Transport: rt, Timeout: 10 * time.Second}
	for i := 0; i < 2; i++ {
		resp, err := client.Post("https://"+addr+"/echo", "application/json", bytes.NewReader([]byte(`{"ping":true}`)))
		if err != nil {
			t.Fatalf("request %d via fallback failed: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != `{"ping":true}` {
			t.Fatalf("request %d body = %q, want echoed payload intact", i, body)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, resp.StatusCode)
		}
	}

	logMu.Lock()
	defer logMu.Unlock()
	if logLines != 1 {
		t.Errorf("fallback log lines = %d, want exactly 1", logLines)
	}
	// The fallback is the stock transport: its hello reached the server.
	if hello := hc.latest(t); reflect.DeepEqual(hello.cipherSuites, expectedBunCiphers) {
		t.Error("fallback hello unexpectedly matches the Bun list; stock transport was not used")
	}
}

// TestUTLSSOCKS5ProxyComposes proves a SOCKS5-assigned provider still
// routes through the proxy, with the uTLS handshake (Bun list, target
// SNI) running over the SOCKS tunnel.
func TestUTLSSOCKS5ProxyComposes(t *testing.T) {
	hc := &helloCapture{}
	addr := startCaptureTLSServer(t, hc, true, okHandler(nil, nil))

	socks := newFakeSOCKS5(t, "", "")
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "socks5", Host: "127.0.0.1", Port: socks.port()}
	})
	t.Cleanup(func() { SetResolver(nil) })

	client := &http.Client{
		Transport: NewUTLSTransport(TransportOptions{ProviderID: "opencode", TLSConfig: insecureTLSConfig()}),
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("uTLS-over-SOCKS5 request failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if attempts, _, _ := socks.stats(); attempts == 0 {
		t.Fatal("SOCKS5 proxy was never contacted")
	}
	hello := hc.latest(t)
	if !reflect.DeepEqual(hello.cipherSuites, expectedBunCiphers) {
		t.Errorf("cipher suites through proxy = %x, want Bun list", hello.cipherSuites)
	}
	if hello.serverName != "localhost" {
		t.Errorf("SNI through proxy = %q, want localhost", hello.serverName)
	}
}

// TestUTLSRefusedWithHTTPProxy proves the documented refusal: with an
// HTTP proxy assigned, NewUTLSTransport returns the stock transport
// (HTTP CONNECT handled by net/http) instead of a uTLS round-tripper.
func TestUTLSRefusedWithHTTPProxy(t *testing.T) {
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "http", Host: "proxy.internal", Port: 3128}
	})
	t.Cleanup(func() { SetResolver(nil) })

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	rt := NewUTLSTransport(TransportOptions{ProviderID: "opencode"})
	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("HTTP-proxy case returned %T, want the stock *http.Transport", rt)
	}
	if tr.Proxy == nil {
		t.Fatal("stock transport lost its HTTP proxy installation")
	}
	if !strings.Contains(buf.String(), "not composed with http proxy") {
		t.Errorf("expected one refusal log line, got %q", buf.String())
	}
}

// TestBunClientHelloSpecShape pins the spec itself: cipher order, version
// bounds, and extension order/types, so an accidental spec edit fails
// here rather than silently changing the fingerprint. It also proves
// each call returns an independent copy.
func TestBunClientHelloSpecShape(t *testing.T) {
	spec := BunClientHelloSpec()
	if !reflect.DeepEqual(spec.CipherSuites, expectedBunCiphers) {
		t.Errorf("spec ciphers = %x, want %x", spec.CipherSuites, expectedBunCiphers)
	}
	if spec.TLSVersMin != 0x0303 || spec.TLSVersMax != 0x0304 {
		t.Errorf("TLS vers = (%x,%x), want TLS1.2..TLS1.3", spec.TLSVersMin, spec.TLSVersMax)
	}
	wantExts := []string{
		"*tls.SNIExtension",
		"*tls.SupportedCurvesExtension",
		"*tls.SupportedPointsExtension",
		"*tls.ALPNExtension",
		"*tls.StatusRequestExtension",
		"*tls.SignatureAlgorithmsExtension",
		"*tls.ExtendedMasterSecretExtension",
		"*tls.SessionTicketExtension",
		"*tls.SupportedVersionsExtension",
		"*tls.PSKKeyExchangeModesExtension",
		"*tls.KeyShareExtension",
	}
	var gotExts []string
	for _, e := range spec.Extensions {
		gotExts = append(gotExts, fmt.Sprintf("%T", e))
	}
	if !reflect.DeepEqual(gotExts, wantExts) {
		t.Errorf("extension order = %v, want %v", gotExts, wantExts)
	}

	spec.CipherSuites[0] = 0xffff
	if again := BunClientHelloSpec(); again.CipherSuites[0] != expectedBunCiphers[0] {
		t.Error("BunClientHelloSpec does not return an independent copy")
	}
}

func containsU16(s []uint16, v uint16) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
