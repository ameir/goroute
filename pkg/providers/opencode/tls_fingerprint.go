package opencode

import (
	"net/http"
	"os"
	"strings"
)

// TLS fingerprint impersonation for the OpenCode free lane.
//
// The free-tier gate keys on the TLS ClientHello (see pkg/netx/utls.go for
// the evidence and the exact Bun-shaped spec). This file is only the
// provider-side switch and client selection; the transport itself lives in
// pkg/netx and everything here defaults to off.
//
// Opt-in, evaluated once at provider construction (like the proxy
// assignment in netx.NewTransport and the harness loading), either of:
//
//   - provider config header:  x-goroute-tls-fingerprint: bun
//     ("1" and "true" are also accepted; any other value means off). The
//     header is reserved config-only, like x-goroute-harness-* — it is
//     stripped at construction and never sent upstream.
//   - environment:             GOROUTE_OPENCODE_TLS_IMPERSONATE=1
//     ("true" also accepted)
//
// When enabled, free-lane requests (isFreeLaneModel) that are anonymous
// (Bearer public — isAnonymousKey) go through the uTLS transport. Every
// authenticated request (configured API key or local OAuth credential)
// keeps the stock Go transport, as do all non-free-lane calls (models,
// embeddings, credential refresh) and every other provider. When the
// switch is off, no free-lane client exists and the selection below
// always returns the original stock client, so behaviour is unchanged.
const (
	// TLSFingerprintHeader is the reserved provider-config header that
	// opts a provider into TLS fingerprint impersonation.
	TLSFingerprintHeader = "x-goroute-tls-fingerprint"

	// TLSImpersonateEnv is the environment variable that opts every
	// constructed OpenCode provider into TLS fingerprint impersonation.
	TLSImpersonateEnv = "GOROUTE_OPENCODE_TLS_IMPERSONATE"
)

// tlsImpersonateValue reports whether a switch value ("bun", "1", "true")
// enables impersonation.
func tlsImpersonateValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "bun", "1", "true":
		return true
	}
	return false
}

// tlsImpersonateEnabled resolves the construction-time opt-in from the
// provider's config headers and the environment.
func tlsImpersonateEnabled(headers map[string]string) bool {
	if tlsImpersonateValue(headerValue(headers, TLSFingerprintHeader)) {
		return true
	}
	return tlsImpersonateValue(os.Getenv(TLSImpersonateEnv))
}

// inferenceClient returns the client for one inference call: the uTLS
// free-lane client only when this call is a free-lane, anonymous request
// on a provider that opted in; the stock client otherwise. tlsImpersonate
// and freeClient are set once at construction and never mutated, so this
// is safe for concurrent use.
func (p *Provider) inferenceClient(freeLane, anonymous bool) *http.Client {
	if freeLane && anonymous && p.tlsImpersonate && p.freeClient != nil {
		return p.freeClient
	}
	return p.client
}
