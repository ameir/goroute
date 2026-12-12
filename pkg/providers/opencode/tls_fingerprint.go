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
// pkg/netx.
//
// ENABLED BY DEFAULT. Without the Bun-shaped hello the free lane cannot
// pass the upstream gate at all, so impersonation is the sane default for
// the anonymous free lane. It can be turned off per provider or globally:
//
//   - provider config header:  x-goroute-tls-fingerprint: off
//     ("0", "false" and "stock" also disable; "bun", "1" and "true" enable).
//     The header is reserved config-only, like x-goroute-harness-* — it is
//     stripped at construction and never sent upstream.
//   - environment:             GOROUTE_OPENCODE_TLS_IMPERSONATE=0
//     ("false" and "stock" also accepted)
//
// Resolution order: an explicit header value wins; otherwise an explicit
// environment value; otherwise impersonation is on. Evaluated once at
// provider construction, like the proxy assignment in netx.NewTransport.
//
// When enabled, free-lane requests (isFreeLaneModel) that are anonymous
// (Bearer public — isAnonymousKey) go through the uTLS transport. Every
// authenticated request (configured API key or local OAuth credential)
// keeps the stock Go transport, as do all non-free-lane calls (models,
// embeddings, credential refresh) and every other provider. When the
// switch is explicitly off, no free-lane client exists and the selection
// below always returns the original stock client.
const (
	// TLSFingerprintHeader is the reserved provider-config header that
	// opts a provider into TLS fingerprint impersonation.
	TLSFingerprintHeader = "x-goroute-tls-fingerprint"

	// TLSImpersonateEnv is the environment variable that opts every
	// constructed OpenCode provider into TLS fingerprint impersonation.
	TLSImpersonateEnv = "GOROUTE_OPENCODE_TLS_IMPERSONATE"
)

// tlsImpersonateValue reports whether an explicit switch value enables or
// disables impersonation. It returns (enabled, explicit): explicit is false
// when the value is empty or unrecognised, so the caller can fall through to
// the next source instead of silently changing the default.
func tlsImpersonateValue(v string) (enabled, explicit bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "bun", "1", "true", "on", "yes":
		return true, true
	case "0", "false", "off", "no", "stock", "go", "none":
		return false, true
	}
	return false, false
}

// tlsImpersonateEnabled resolves whether TLS fingerprint impersonation is on
// for this provider. Impersonation is the default; an explicit provider
// header or GOROUTE_OPENCODE_TLS_IMPERSONATE value overrides it, header first.
func tlsImpersonateEnabled(headers map[string]string) bool {
	if enabled, explicit := tlsImpersonateValue(headerValue(headers, TLSFingerprintHeader)); explicit {
		return enabled
	}
	if enabled, explicit := tlsImpersonateValue(os.Getenv(TLSImpersonateEnv)); explicit {
		return enabled
	}
	return true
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
