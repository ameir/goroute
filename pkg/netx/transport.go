// Package netx builds outbound HTTP transports, including proxied ones.
//
// It exists because every provider constructor used to hand-roll its own
// &http.Transport{}, which made a global proxy setting impossible to apply
// without editing each provider. Providers now ask this package for a
// transport and get proxy support for free.
package netx

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// ProxySpec is a resolved proxy endpoint, ready to dial.
type ProxySpec struct {
	// Type is "socks5", "socks5h", "http", or "https".
	Type     string
	Host     string
	Port     int
	Username string
	Password string
}

// Addr returns the host:port dial target.
func (p ProxySpec) Addr() string {
	return net.JoinHostPort(p.Host, fmt.Sprintf("%d", p.Port))
}

// String renders the proxy for logs with the password masked.
func (p ProxySpec) String() string {
	auth := ""
	if p.Username != "" {
		auth = p.Username + ":***@"
	}
	return fmt.Sprintf("%s://%s%s", p.Type, auth, p.Addr())
}

// Resolver returns the proxy to use for a provider, or nil for a direct
// connection. It is installed by the proxy package so this package stays free
// of storage and config dependencies.
type Resolver func(providerID string) *ProxySpec

var (
	resolverMu sync.RWMutex
	resolver   Resolver
)

// SetResolver installs the process-wide proxy resolver. Passing nil clears it,
// which restores direct connections everywhere.
func SetResolver(r Resolver) {
	resolverMu.Lock()
	defer resolverMu.Unlock()
	resolver = r
}

// Resolve returns the proxy configured for a provider, if any.
func Resolve(providerID string) *ProxySpec {
	resolverMu.RLock()
	r := resolver
	resolverMu.RUnlock()
	if r == nil {
		return nil
	}
	return r(providerID)
}

// TransportOptions describes the transport a provider wants.
type TransportOptions struct {
	// ProviderID selects the proxy assignment. Empty means "no per-provider
	// lookup", which still honors a global assignment.
	ProviderID string

	// ResponseHeaderTimeout and IdleConnTimeout are the provider's own
	// timeouts. Zero leaves the Go default.
	ResponseHeaderTimeout time.Duration
	IdleConnTimeout       time.Duration
	MaxIdleConnsPerHost   int

	// DisableKeepAlives and ForceHTTP2 are passed through.
	DisableKeepAlives bool
	ForceHTTP2        bool

	// TLSConfig is used for direct and HTTP-proxy connections.
	TLSConfig *tls.Config
}

// NewTransport builds an *http.Transport, routed through the provider's proxy
// when one is assigned.
//
// A SOCKS5 proxy is installed as the transport's DialContext, so DNS resolution
// happens at the proxy (socks5h semantics) and the upstream hostname never
// leaks to the local resolver. An HTTP proxy is installed as Proxy, which keeps
// Go's own CONNECT handling and TLS.
func NewTransport(opts TransportOptions) *http.Transport {
	t := &http.Transport{
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		IdleConnTimeout:       opts.IdleConnTimeout,
		MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
		DisableKeepAlives:     opts.DisableKeepAlives,
		ForceAttemptHTTP2:     opts.ForceHTTP2,
		TLSClientConfig:       opts.TLSConfig,
	}

	spec := Resolve(opts.ProviderID)
	if spec == nil {
		return t
	}

	switch strings.ToLower(spec.Type) {
	case "socks5", "socks5h", "":
		dialer, err := newSOCKS5Dialer(spec)
		if err != nil {
			// A misconfigured proxy must not silently fall back to a direct
			// connection: that would leak traffic the operator meant to route.
			// Fail closed by making every dial fail with a clear error.
			t.DialContext = failingDialer(fmt.Errorf("socks5 proxy %s: %w", spec.String(), err))
			return t
		}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if cd, ok := dialer.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			return dialer.Dial(network, addr)
		}
	case "http", "https":
		u := &url.URL{Scheme: "http", Host: spec.Addr()}
		if spec.Type == "https" {
			u.Scheme = "https"
		}
		if spec.Username != "" {
			u.User = url.UserPassword(spec.Username, spec.Password)
		}
		t.Proxy = http.ProxyURL(u)
	default:
		t.DialContext = failingDialer(fmt.Errorf("unsupported proxy type %q", spec.Type))
	}

	return t
}

// newSOCKS5Dialer builds an authenticated SOCKS5 dialer.
func newSOCKS5Dialer(spec *ProxySpec) (proxy.Dialer, error) {
	if spec.Host == "" || spec.Port <= 0 {
		return nil, fmt.Errorf("incomplete proxy address")
	}

	var auth *proxy.Auth
	if spec.Username != "" {
		auth = &proxy.Auth{
			User:     spec.Username,
			Password: spec.Password,
		}
	}

	// Forward is nil: the proxy performs name resolution, which is what we
	// want for a remote egress hop.
	return proxy.SOCKS5("tcp", spec.Addr(), auth, nil)
}

// failingDialer returns a DialContext that always fails with err, so a broken
// proxy configuration surfaces as a clear connection error instead of
// silently going direct.
func failingDialer(err error) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, err
	}
}

// ProxyAuthHeader returns the Proxy-Authorization value for an HTTP proxy.
// Exposed for callers that manage CONNECT themselves.
func ProxyAuthHeader(spec *ProxySpec) string {
	if spec == nil || spec.Username == "" {
		return ""
	}
	raw := spec.Username + ":" + spec.Password
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(raw))
}
