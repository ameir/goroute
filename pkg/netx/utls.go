package netx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/proxy"
)

// This file implements an opt-in TLS-impersonating transport used only for
// the OpenCode free lane (see pkg/providers/opencode). The free-tier gate at
// opencode.ai keys on the TLS ClientHello cipher list: 9router measured
// (2026-10-26, one process/IP, three transports) that Node's OpenSSL
// fingerprint is refused with 429 FreeUsageLimitError while Bun's BoringSSL
// fetch passes, and that the match is on the JA4 cipher-list hash
// (Bun: 5b57614c22b0...) -- reordering the same list still passes. The spec
// below therefore pins the exact cipher list that evidence names, in the
// given order, and otherwise uses a plain, deterministic BoringSSL/Chrome-
// shaped extension set (no GREASE: JA4 strips GREASE values, and omitting
// it keeps the hello byte-stable for tests).
//
// Identity scope, precisely: our hello is identical to Bun's in the
// dimension the gate measures -- the cipher suite values and order (hence
// the JA4 cipher hash), TLS 1.3+1.2, ALPN h2 then http/1.1, and SNI from
// the dial address. It is not claimed to be a byte-for-byte copy of a
// captured Bun ClientHello: session ids and key shares are fresh per
// dial, and the extension set beyond the cipher list is BoringSSL-shaped
// rather than captured from Bun (no live capture was made for this work).
//
// HTTP/2 wiring: net/http's Transport only attempts HTTP/2 over a custom
// DialTLSContext when the returned conn implements
// ConnectionState() tls.ConnectionState (crypto/tls) with
// NegotiatedProtocol == "h2". utls.UConn.ConnectionState returns the utls
// fork's own type, which does not satisfy that interface, so we wrap the
// UConn in tlsStateConn, which presents a converted crypto/tls
// ConnectionState. With ForceAttemptHTTP2 set, the standard transport then
// runs HTTP/2 when ALPN negotiates h2 and HTTP/1.1 otherwise -- one dialer
// serves both, no separate http2.Transport plumbing.

// errUTLSDial tags failures of the uTLS TCP+TLS dial itself (preset or
// handshake). The round-tripper uses it to decide whether to fall back to
// the stock transport. Plain TCP dial errors (unreachable host, SOCKS
// failure) are deliberately not tagged: the stock transport would fail the
// same way, and masking them as a fingerprint fallback would hide outages.
var errUTLSDial = errors.New("utls dial failed")

// bunCipherSuites is the verbatim cipher list named in the 9router
// evidence, in order. The three TLS 1.3 suites lead (BoringSSL order);
// the TLS 1.2 ECDHE block follows, then RSA key-exchange suites.
// utls constant names use CBC/SHA256 spellings for the *_SHA (SHA-1 MAC)
// suites, e.g. ECDHE-ECDSA-AES128-SHA is TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA
// (0xc009).
var bunCipherSuites = []uint16{
	utls.TLS_AES_128_GCM_SHA256,                        // TLS_AES_128_GCM_SHA256       0x1301
	utls.TLS_AES_256_GCM_SHA384,                        // TLS_AES_256_GCM_SHA384       0x1302
	utls.TLS_CHACHA20_POLY1305_SHA256,                  // TLS_CHACHA20_POLY1305_SHA256 0x1303
	utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,       // ECDHE-ECDSA-AES128-GCM-SHA256   0xc02b
	utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,         // ECDHE-RSA-AES128-GCM-SHA256     0xc02f
	utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,       // ECDHE-ECDSA-AES256-GCM-SHA384   0xc02c
	utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,         // ECDHE-RSA-AES256-GCM-SHA384     0xc030
	utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, // ECDHE-ECDSA-CHACHA20-POLY1305 0xcca9
	utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,   // ECDHE-RSA-CHACHA20-POLY1305   0xcca8
	utls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,          // ECDHE-ECDSA-AES128-SHA 0xc009
	utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,            // ECDHE-RSA-AES128-SHA   0xc013
	utls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,          // ECDHE-ECDSA-AES256-SHA 0xc00a
	utls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,            // ECDHE-RSA-AES256-SHA   0xc014
	utls.TLS_RSA_WITH_AES_128_GCM_SHA256,               // AES128-GCM-SHA256 0x009c
	utls.TLS_RSA_WITH_AES_256_GCM_SHA384,               // AES256-GCM-SHA384 0x009d
	utls.TLS_RSA_WITH_AES_128_CBC_SHA,                  // AES128-SHA        0x002f
	utls.TLS_RSA_WITH_AES_256_CBC_SHA,                  // AES256-SHA        0x0035
}

// BunClientHelloSpec returns a fresh explicit ClientHelloSpec reproducing
// the Bun/BoringSSL-shaped hello: the pinned cipher list above, TLS 1.3+1.2
// only, and a deterministic Chrome/BoringSSL-like extension set in the
// listed order. A fresh copy is returned per call because ApplyPreset
// mutates the spec's extensions during the handshake.
//
// Extension choices, and why:
//   - SNI: from the dial address (utls fills it from Config.ServerName).
//   - supported_groups: X25519, P-256, P-384, in that order.
//   - supported_points: uncompressed only (BoringSSL default).
//   - ALPN: h2 first, then http/1.1.
//   - status_request: OCSP stapling request, as Chrome/BoringSSL send.
//   - signature_algorithms: ECDSA P-256/P-384/P-521, Ed25519, RSA-PSS,
//     then RSA PKCS#1 v1.5 -- the usual BoringSSL ordering.
//   - extended_master_secret and session_ticket: empty extensions, as
//     BoringSSL sends them.
//   - supported_versions: TLS 1.3, then TLS 1.2.
//   - psk_key_exchange_modes: DHE mode only.
//   - key_share: a single X25519 share (BoringSSL sends one share;
//     HelloRetryRequest covers a P-256-only peer).
//
// No GREASE cipher/extension/version values: JA4 (the gate's fingerprint)
// excludes GREASE, 9router's list contains none, and random GREASE would
// make the hello nondeterministic to test.
func BunClientHelloSpec() *utls.ClientHelloSpec {
	ciphers := make([]uint16, len(bunCipherSuites))
	copy(ciphers, bunCipherSuites)
	return &utls.ClientHelloSpec{
		CipherSuites:       ciphers,
		CompressionMethods: []byte{0},
		TLSVersMin:         utls.VersionTLS12,
		TLSVersMax:         utls.VersionTLS13,
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
				utls.X25519,
				utls.CurveP256,
				utls.CurveP384,
			}},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&utls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				utls.ECDSAWithP256AndSHA256,
				utls.ECDSAWithP384AndSHA384,
				utls.ECDSAWithP521AndSHA512,
				utls.Ed25519,
				utls.PSSWithSHA256,
				utls.PSSWithSHA384,
				utls.PSSWithSHA512,
				utls.PKCS1WithSHA256,
				utls.PKCS1WithSHA384,
				utls.PKCS1WithSHA512,
				utls.PKCS1WithSHA1,
			}},
			&utls.ExtendedMasterSecretExtension{},
			&utls.SessionTicketExtension{},
			&utls.SupportedVersionsExtension{Versions: []uint16{
				utls.VersionTLS13,
				utls.VersionTLS12,
			}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{
				{Group: utls.X25519},
			}},
		},
	}
}

// tlsStateConn wraps a utls.UConn so that ConnectionState reports the
// crypto/tls type net/http requires to detect ALPN-negotiated HTTP/2 (see
// the file header). The conversion copies the exported fields net/http
// reads (NegotiatedProtocol above all). CurveID is left zero: utls does not
// export the negotiated group in its ConnectionState, and net/http does
// not use it. ExportKeyingMaterial on the converted state is unsupported;
// nothing in the HTTP stack calls it.
type tlsStateConn struct {
	*utls.UConn
}

func (c *tlsStateConn) ConnectionState() tls.ConnectionState {
	return utlsStateToTLS(c.UConn.ConnectionState())
}

// utlsStateToTLS converts a utls ConnectionState to the crypto/tls type
// net/http expects, copying the exported fields it reads.
func utlsStateToTLS(s utls.ConnectionState) tls.ConnectionState {
	return tls.ConnectionState{
		Version:                     s.Version,
		HandshakeComplete:           s.HandshakeComplete,
		DidResume:                   s.DidResume,
		CipherSuite:                 s.CipherSuite,
		NegotiatedProtocol:          s.NegotiatedProtocol,
		NegotiatedProtocolIsMutual:  s.NegotiatedProtocolIsMutual,
		ServerName:                  s.ServerName,
		PeerCertificates:            s.PeerCertificates,
		VerifiedChains:              s.VerifiedChains,
		SignedCertificateTimestamps: s.SignedCertificateTimestamps,
		OCSPResponse:                s.OCSPResponse,
		TLSUnique:                   s.TLSUnique,
		ECHAccepted:                 s.ECHAccepted,
	}
}

// utlsDialer establishes one uTLS connection: plain TCP (direct or through
// the provider's SOCKS5 proxy) followed by the Bun-shaped handshake.
type utlsDialer struct {
	tcpDial          func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfig        *tls.Config // base config to derive the utls.Config from; may be nil
	handshakeTimeout time.Duration
	forceErr         error // test hook: simulate a handshake failure
}

func (d *utlsDialer) dialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.forceErr != nil {
		return nil, fmt.Errorf("%w: %w", errUTLSDial, d.forceErr)
	}
	raw, err := d.tcpDial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		host = addr
	}
	uconn := utls.UClient(raw, d.utlsConfig(host), utls.HelloCustom)
	if err := uconn.ApplyPreset(BunClientHelloSpec()); err != nil {
		raw.Close()
		return nil, fmt.Errorf("%w: applying Bun ClientHello spec: %w", errUTLSDial, err)
	}
	if d.handshakeTimeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			raw.SetDeadline(time.Now().Add(d.handshakeTimeout))
			defer raw.SetDeadline(time.Time{})
		}
	}
	if err := uconn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("%w: %w", errUTLSDial, err)
	}
	return &tlsStateConn{UConn: uconn}, nil
}

// utlsConfig derives the utls.Config for one dial from the (optional) base
// crypto/tls config: verification roots/flags and client certificates are
// honored; ServerName falls back to the dial host; ALPN comes from the
// spec's ALPNExtension. Min/MaxVersion pin TLS 1.2-1.3; the spec governs
// the cipher list actually offered.
func (d *utlsDialer) utlsConfig(host string) *utls.Config {
	cfg := &utls.Config{
		ServerName:    host,
		NextProtos:    []string{"h2", "http/1.1"},
		MinVersion:    utls.VersionTLS12,
		MaxVersion:    utls.VersionTLS13,
		Renegotiation: utls.RenegotiateNever,
	}
	if b := d.tlsConfig; b != nil {
		if b.ServerName != "" {
			cfg.ServerName = b.ServerName
		}
		cfg.InsecureSkipVerify = b.InsecureSkipVerify
		cfg.RootCAs = b.RootCAs
		for _, cert := range b.Certificates {
			uc := utls.Certificate{
				Certificate:                 cert.Certificate,
				PrivateKey:                  cert.PrivateKey,
				OCSPStaple:                  cert.OCSPStaple,
				SignedCertificateTimestamps: cert.SignedCertificateTimestamps,
			}
			for _, ss := range cert.SupportedSignatureAlgorithms {
				uc.SupportedSignatureAlgorithms = append(uc.SupportedSignatureAlgorithms, utls.SignatureScheme(ss))
			}
			cfg.Certificates = append(cfg.Certificates, uc)
		}
		if b.GetClientCertificate != nil {
			get := b.GetClientCertificate
			cfg.GetClientCertificate = func(cri *utls.CertificateRequestInfo) (*utls.Certificate, error) {
				tcri := &tls.CertificateRequestInfo{
					AcceptableCAs: cri.AcceptableCAs,
					Version:       cri.Version,
				}
				for _, ss := range cri.SignatureSchemes {
					tcri.SignatureSchemes = append(tcri.SignatureSchemes, tls.SignatureScheme(ss))
				}
				cert, err := get(tcri)
				if err != nil || cert == nil {
					return nil, err
				}
				uc := &utls.Certificate{Certificate: cert.Certificate, PrivateKey: cert.PrivateKey, OCSPStaple: cert.OCSPStaple, SignedCertificateTimestamps: cert.SignedCertificateTimestamps}
				for _, ss := range cert.SupportedSignatureAlgorithms {
					uc.SupportedSignatureAlgorithms = append(uc.SupportedSignatureAlgorithms, utls.SignatureScheme(ss))
				}
				return uc, nil
			}
		}
		cfg.VerifyPeerCertificate = b.VerifyPeerCertificate
		if b.VerifyConnection != nil {
			verify := b.VerifyConnection
			cfg.VerifyConnection = func(cs utls.ConnectionState) error {
				return verify(utlsStateToTLS(cs))
			}
		}
		cfg.Time = b.Time
		cfg.ClientSessionCache = nil // no cross-dial resumption
	}
	return cfg
}

// utlsRoundTripper is the net/http RoundTripper returned by
// NewUTLSTransport: the uTLS primary transport, with a one-shot fallback
// to the stock transport when the uTLS handshake itself fails.
type utlsRoundTripper struct {
	primary  http.RoundTripper
	fallback http.RoundTripper
	dialer   *utlsDialer
	logOnce  sync.Once
	logf     func(format string, args ...interface{})
}

func (r *utlsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.primary.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if !errors.Is(err, errUTLSDial) {
		return nil, err
	}
	if req.Context().Err() != nil {
		// The caller gave up; a retry through the stock transport would
		// only burn a second dial on a dead context.
		return nil, err
	}
	r.logOnce.Do(func() {
		r.logf("[netx] utls handshake failed (%v); falling back to the standard transport", err)
	})
	return r.fallback.RoundTrip(replayRequest(req))
}

// replayRequest clones req with a rewound body when the caller supplied
// GetBody (http.NewRequest does for bytes/strings readers, which is how
// the OpenCode provider builds its bodies). A uTLS dial failure happens
// before any body bytes are written, so when GetBody is absent the
// original body is still unread and safe to reuse as-is.
func replayRequest(req *http.Request) *http.Request {
	if req.GetBody == nil {
		return req
	}
	body, err := req.GetBody()
	if err != nil {
		return req
	}
	clone := req.Clone(req.Context())
	clone.Body = body
	return clone
}

// CloseIdleConnections closes idle connections on both transports.
func (r *utlsRoundTripper) CloseIdleConnections() {
	closeIdle(r.primary)
	closeIdle(r.fallback)
}

func closeIdle(rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// NewUTLSTransport builds the opt-in uTLS RoundTripper for one provider.
//
// Proxy handling (the resolved per-provider proxy, if any):
//   - SOCKS5/SOCKS5H: composed. The plain TCP dial goes through the SOCKS5
//     dialer exactly as in NewTransport, and the uTLS handshake runs over
//     that tunnel, so DNS still resolves at the proxy and SNI still names
//     the target host.
//   - HTTP/HTTPS proxy: refused. net/http's CONNECT handling is built
//     around its own TLS dialer and cannot be composed with a custom
//     DialTLSContext without reimplementing CONNECT. The stock transport
//     is returned instead, with one log line at construction.
//   - Unsupported type: the stock transport is returned, preserving
//     NewTransport's fail-closed dialer.
//
// If the uTLS handshake fails at runtime, requests fall back to the stock
// transport (one log line per transport instance) rather than failing.
func NewUTLSTransport(opts TransportOptions) http.RoundTripper {
	spec := Resolve(opts.ProviderID)

	var tcpDial func(ctx context.Context, network, addr string) (net.Conn, error)

	switch {
	case spec == nil:
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tcpDial = d.DialContext
	default:
		switch strings.ToLower(spec.Type) {
		case "socks5", "socks5h", "":
			dialer, err := newSOCKS5Dialer(spec)
			if err != nil {
				// Same fail-closed behaviour as NewTransport: a broken
				// SOCKS config must not silently go direct.
				return NewTransport(opts)
			}
			tcpDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if cd, ok := dialer.(proxy.ContextDialer); ok {
					return cd.DialContext(ctx, network, addr)
				}
				return dialer.Dial(network, addr)
			}
		case "http", "https":
			log.Printf("[netx] TLS impersonation (utls) is not composed with http proxy %s for provider %q; using the standard transport", spec.String(), opts.ProviderID)
			return NewTransport(opts)
		default:
			return NewTransport(opts)
		}
	}

	dialer := &utlsDialer{
		tcpDial:          tcpDial,
		tlsConfig:        opts.TLSConfig,
		handshakeTimeout: 10 * time.Second,
	}

	primary := &http.Transport{
		// Proxy stays nil: the resolved proxy (when composable) is
		// applied inside the dialers above, matching NewTransport's
		// SOCKS-via-DialContext shape.
		DialContext:           tcpDial,
		DialTLSContext:        dialer.dialTLSContext,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		IdleConnTimeout:       opts.IdleConnTimeout,
		MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
		DisableKeepAlives:     opts.DisableKeepAlives,
		TLSHandshakeTimeout:   dialer.handshakeTimeout,
		// TLSClientConfig intentionally nil: DialTLSContext performs
		// the handshake itself and derives its config from
		// opts.TLSConfig; net/http ignores TLSClientConfig for a
		// custom TLS dialer anyway.
	}

	return &utlsRoundTripper{
		primary:  primary,
		fallback: NewTransport(opts),
		dialer:   dialer,
		logf:     log.Printf,
	}
}
