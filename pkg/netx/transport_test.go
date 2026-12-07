package netx

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSOCKS5 is a minimal SOCKS5 server that records the credentials it was
// offered and relays to the requested address. Enough to prove that a
// username/password handshake happens and that traffic goes through it.
type fakeSOCKS5 struct {
	ln       net.Listener
	mu       sync.Mutex
	user     string
	pass     string
	attempts int
	authOK   int
	authFail int
}

func newFakeSOCKS5(t *testing.T, user, pass string) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSOCKS5{ln: ln, user: user, pass: pass}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeSOCKS5) addr() string { return f.ln.Addr().String() }

func (f *fakeSOCKS5) port() int {
	_, portStr, _ := net.SplitHostPort(f.addr())
	var p int
	for _, c := range portStr {
		p = p*10 + int(c-'0')
	}
	return p
}

func (f *fakeSOCKS5) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeSOCKS5) handle(conn net.Conn) {
	defer conn.Close()

	// Greeting: version, nmethods, methods.
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}

	f.mu.Lock()
	f.attempts++
	f.mu.Unlock()

	// Require username/password auth (0x02) when credentials are configured.
	if f.user != "" {
		conn.Write([]byte{0x05, 0x02})

		// Auth: version, ulen, uname, plen, passwd.
		ver := make([]byte, 2)
		if _, err := io.ReadFull(conn, ver); err != nil {
			return
		}
		uname := make([]byte, int(ver[1]))
		if _, err := io.ReadFull(conn, uname); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(conn, pl); err != nil {
			return
		}
		passwd := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(conn, passwd); err != nil {
			return
		}

		if string(uname) != f.user || string(passwd) != f.pass {
			f.mu.Lock()
			f.authFail++
			f.mu.Unlock()
			conn.Write([]byte{0x01, 0x01})
			return
		}
		f.mu.Lock()
		f.authOK++
		f.mu.Unlock()
		conn.Write([]byte{0x01, 0x00})
	} else {
		conn.Write([]byte{0x05, 0x00})
	}

	// Request: version, cmd, rsv, atyp, addr, port.
	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	case 0x03:
		l := make([]byte, 1)
		io.ReadFull(conn, l)
		name := make([]byte, int(l[0]))
		io.ReadFull(conn, name)
		host = string(name)
	case 0x04:
		ip := make([]byte, 16)
		io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	}
	portBuf := make([]byte, 2)
	io.ReadFull(conn, portBuf)
	port := binary.BigEndian.Uint16(portBuf)

	upstream, err := net.DialTimeout("tcp", net.JoinHostPort(host, itoa(int(port))), 5*time.Second)
	if err != nil {
		conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()

	conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})

	done := make(chan struct{}, 2)
	go func() { io.Copy(upstream, conn); done <- struct{}{} }()
	go func() { io.Copy(conn, upstream); done <- struct{}{} }()
	<-done
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func (f *fakeSOCKS5) stats() (attempts, ok, fail int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts, f.authOK, f.authFail
}

// TestSOCKS5WithAuthRoutesTraffic proves the whole path: a transport built by
// NewTransport with an authenticated SOCKS5 spec reaches an HTTP server through
// the proxy, and the proxy saw the right credentials.
func TestSOCKS5WithAuthRoutesTraffic(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("through-the-proxy"))
	}))
	defer origin.Close()

	socks := newFakeSOCKS5(t, "alice", "s3cret")
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "socks5", Host: "127.0.0.1", Port: socks.port(), Username: "alice", Password: "s3cret"}
	})
	t.Cleanup(func() { SetResolver(nil) })

	client := &http.Client{
		Transport: NewTransport(TransportOptions{ProviderID: "openai", IdleConnTimeout: 5 * time.Second}),
		Timeout:   10 * time.Second,
	}

	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("request through socks5 failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "through-the-proxy" {
		t.Fatalf("body = %q", body)
	}

	attempts, ok, fail := socks.stats()
	if attempts == 0 {
		t.Fatal("proxy was never contacted")
	}
	if ok == 0 {
		t.Fatal("proxy never saw a successful auth handshake")
	}
	if fail != 0 {
		t.Fatalf("proxy saw %d failed auth attempts", fail)
	}
}

// TestSOCKS5WrongPasswordFails proves bad credentials are rejected rather than
// silently bypassed.
func TestSOCKS5WrongPasswordFails(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer origin.Close()

	socks := newFakeSOCKS5(t, "alice", "correct")
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "socks5", Host: "127.0.0.1", Port: socks.port(), Username: "alice", Password: "wrong"}
	})
	t.Cleanup(func() { SetResolver(nil) })

	client := &http.Client{
		Transport: NewTransport(TransportOptions{ProviderID: "openai"}),
		Timeout:   5 * time.Second,
	}
	if _, err := client.Get(origin.URL); err == nil {
		t.Fatal("request succeeded with wrong proxy credentials")
	}

	_, _, fail := socks.stats()
	if fail == 0 {
		t.Fatal("proxy never recorded a failed auth attempt")
	}
}

// TestNoProxyIsDirect proves that with no resolver installed, the transport
// dials directly.
func TestNoProxyIsDirect(t *testing.T) {
	SetResolver(nil)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("direct"))
	}))
	defer origin.Close()

	client := &http.Client{Transport: NewTransport(TransportOptions{}), Timeout: 5 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("direct request failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "direct" {
		t.Fatalf("body = %q", body)
	}
}

// TestUnreachableProxyFailsClosed proves a broken proxy config does not fall
// back to a direct connection, which would leak traffic the operator meant to
// route.
func TestUnreachableProxyFailsClosed(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("leaked"))
	}))
	defer origin.Close()

	// Reserve a port, then close it so nothing is listening.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := ln.Addr().String()
	ln.Close()
	_, portStr, _ := net.SplitHostPort(deadAddr)
	deadPort := 0
	for _, c := range portStr {
		deadPort = deadPort*10 + int(c-'0')
	}

	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "socks5", Host: "127.0.0.1", Port: deadPort}
	})
	t.Cleanup(func() { SetResolver(nil) })

	client := &http.Client{Transport: NewTransport(TransportOptions{}), Timeout: 3 * time.Second}
	resp, err := client.Get(origin.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("request succeeded despite an unreachable proxy; traffic leaked direct")
	}
}

// TestUnsupportedProxyTypeFailsClosed proves an unknown type does not silently
// go direct.
func TestUnsupportedProxyTypeFailsClosed(t *testing.T) {
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "carrier-pigeon", Host: "127.0.0.1", Port: 1080}
	})
	t.Cleanup(func() { SetResolver(nil) })

	tr := NewTransport(TransportOptions{})
	if tr.DialContext == nil {
		t.Fatal("unsupported proxy type left a direct dialer installed")
	}
	_, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:9")
	if err == nil || !strings.Contains(err.Error(), "unsupported proxy type") {
		t.Fatalf("expected unsupported-type error, got %v", err)
	}
}

// TestHTTPProxyIsConfigured proves an http proxy spec installs Proxy rather
// than a SOCKS dialer.
func TestHTTPProxyIsConfigured(t *testing.T) {
	SetResolver(func(string) *ProxySpec {
		return &ProxySpec{Type: "http", Host: "proxy.internal", Port: 3128, Username: "u", Password: "p"}
	})
	t.Cleanup(func() { SetResolver(nil) })

	tr := NewTransport(TransportOptions{})
	if tr.Proxy == nil {
		t.Fatal("http proxy spec did not install a Proxy function")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
	u, err := tr.Proxy(req)
	if err != nil {
		t.Fatalf("Proxy(): %v", err)
	}
	if u.Host != "proxy.internal:3128" {
		t.Fatalf("proxy host = %q", u.Host)
	}
	if u.User == nil || u.User.Username() != "u" {
		t.Fatalf("proxy credentials missing: %v", u.User)
	}
	if tr.DialContext != nil {
		t.Fatal("http proxy should not install a SOCKS dialer")
	}
}

// TestPerProviderResolution proves the resolver receives the provider ID, which
// is what lets a per-provider assignment override the global one.
func TestPerProviderResolution(t *testing.T) {
	var seen []string
	SetResolver(func(id string) *ProxySpec {
		seen = append(seen, id)
		return nil
	})
	t.Cleanup(func() { SetResolver(nil) })

	NewTransport(TransportOptions{ProviderID: "openai"})
	NewTransport(TransportOptions{ProviderID: "kiro"})

	if len(seen) != 2 || seen[0] != "openai" || seen[1] != "kiro" {
		t.Fatalf("resolver saw %v, want [openai kiro]", seen)
	}
}

// TestProxySpecStringMasksPassword proves a log line cannot leak the password.
func TestProxySpecStringMasksPassword(t *testing.T) {
	spec := ProxySpec{Type: "socks5", Host: "10.0.0.1", Port: 1080, Username: "bob", Password: "hunter2"}
	got := spec.String()
	if strings.Contains(got, "hunter2") {
		t.Fatalf("String() leaked the password: %s", got)
	}
	if !strings.Contains(got, "bob:***@") {
		t.Fatalf("String() = %s, want masked credentials", got)
	}
}

// TestProxyAuthHeader proves the Basic header is built correctly for HTTP
// proxies.
func TestProxyAuthHeader(t *testing.T) {
	if got := ProxyAuthHeader(nil); got != "" {
		t.Fatalf("nil spec header = %q", got)
	}
	if got := ProxyAuthHeader(&ProxySpec{Host: "h", Port: 1}); got != "" {
		t.Fatalf("no-credential header = %q", got)
	}
	got := ProxyAuthHeader(&ProxySpec{Username: "u", Password: "p"})
	if !strings.HasPrefix(got, "Basic ") {
		t.Fatalf("header = %q", got)
	}
}
