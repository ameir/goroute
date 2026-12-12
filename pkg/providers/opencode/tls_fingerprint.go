package opencode

import "net/http"

// TLS fingerprint impersonation for the OpenCode free lane.
//
// The free-tier gate keys on the TLS ClientHello (see pkg/netx/utls.go
// for the evidence and the exact Bun-shaped spec; only the cipher-list
// hash is compared, so the pinned spec is sufficient). Impersonation
// is therefore UNCONDITIONAL for the anonymous free lane: there is no
// environment variable, provider header, or other opt-in/opt-out
// switch. The uTLS client is built at provider construction and used
// only for free-lane requests (isFreeLaneModel) that are anonymous
// (Bearer public — isAnonymousKey). Every authenticated request
// (configured API key or local OAuth credential), every non-free-lane
// call (models, embeddings, credential refresh), and every other
// provider keeps the stock Go transport.
//
// If the uTLS handshake fails at runtime, the netx transport itself
// falls back to the stock transport for that connection (see
// utlsRoundTripper in pkg/netx/utls.go); no provider-level fallback is
// needed.

// inferenceClient returns the client for one inference call: the uTLS
// free-lane client only when this call is a free-lane, anonymous
// request; the stock client otherwise. freeClient is set once at
// construction and never mutated, so this is safe for concurrent use.
func (p *Provider) inferenceClient(freeLane, anonymous bool) *http.Client {
	if freeLane && anonymous && p.freeClient != nil {
		return p.freeClient
	}
	return p.client
}
