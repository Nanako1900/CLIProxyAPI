package codex

import (
	"context"
	stdtls "crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	utlstls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

const codexDialTimeout = 30 * time.Second

// IsCodexProtectedHost reports whether host is an OpenAI/ChatGPT endpoint that
// should receive the native Codex CLI rustls TLS fingerprint.
func IsCodexProtectedHost(host string) bool {
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
	switch normalized {
	case "chatgpt.com", "api.openai.com", "auth.openai.com":
		return true
	default:
		return false
	}
}

// CodexRustlsClientHelloSpec reproduces the native Codex CLI (reqwest + rustls
// + aws-lc-rs) ClientHello captured against chatgpt.com:
//   - JA4 (h2): t13d1011h2_61a7ad8aa9b6_0d308c48d2a3
//   - JA4 (h1): t13d1011h1_61a7ad8aa9b6_0d308c48d2a3
//
// Unlike Chrome presets, rustls emits no GREASE, no ALPS (17613), no ECH, and
// no Brotli certificate compression, and shuffles its 11 extensions on every
// handshake.
func CodexRustlsClientHelloSpec(alpn []string) *utlstls.ClientHelloSpec {
	alpnProtocols := []string{"h2", "http/1.1"}
	if len(alpn) > 0 {
		alpnProtocols = append([]string(nil), alpn...)
	}

	extensions := []utlstls.TLSExtension{
		&utlstls.SNIExtension{},
		&utlstls.StatusRequestExtension{},
		&utlstls.SupportedCurvesExtension{Curves: []utlstls.CurveID{
			utlstls.X25519MLKEM768,
			utlstls.X25519,
			utlstls.CurveP256,
			utlstls.CurveP384,
		}},
		&utlstls.SupportedPointsExtension{SupportedPoints: []byte{0}},
		&utlstls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utlstls.SignatureScheme{
			utlstls.ECDSAWithP384AndSHA384,
			utlstls.ECDSAWithP256AndSHA256,
			utlstls.ECDSAWithP521AndSHA512,
			utlstls.Ed25519,
			utlstls.PSSWithSHA512,
			utlstls.PSSWithSHA384,
			utlstls.PSSWithSHA256,
			utlstls.PKCS1WithSHA512,
			utlstls.PKCS1WithSHA384,
			utlstls.PKCS1WithSHA256,
			utlstls.SignatureScheme(0x0904), // ML-DSA-44 (rustls aws-lc-rs)
			utlstls.SignatureScheme(0x0905), // ML-DSA-65 (rustls aws-lc-rs)
			utlstls.SignatureScheme(0x0906), // ML-DSA-87 (rustls aws-lc-rs)
		}},
		&utlstls.ALPNExtension{AlpnProtocols: alpnProtocols},
		&utlstls.ExtendedMasterSecretExtension{},
		&utlstls.SessionTicketExtension{},
		&utlstls.SupportedVersionsExtension{Versions: []uint16{
			utlstls.VersionTLS13,
			utlstls.VersionTLS12,
		}},
		&utlstls.PSKKeyExchangeModesExtension{Modes: []uint8{utlstls.PskModeDHE}},
		&utlstls.KeyShareExtension{KeyShares: []utlstls.KeyShare{
			{Group: utlstls.X25519MLKEM768},
			{Group: utlstls.X25519},
		}},
	}

	return &utlstls.ClientHelloSpec{
		TLSVersMin:         utlstls.VersionTLS12,
		TLSVersMax:         utlstls.VersionTLS13,
		CompressionMethods: []uint8{0},
		CipherSuites: []uint16{
			utlstls.TLS_AES_256_GCM_SHA384,                        // 0x1302
			utlstls.TLS_AES_128_GCM_SHA256,                        // 0x1301
			utlstls.TLS_CHACHA20_POLY1305_SHA256,                  // 0x1303
			utlstls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,       // 0xc02c
			utlstls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,       // 0xc02b
			utlstls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, // 0xcca9
			utlstls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,         // 0xc030
			utlstls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,         // 0xc02f
			utlstls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,   // 0xcca8
			utlstls.FAKE_TLS_EMPTY_RENEGOTIATION_INFO_SCSV,        // 0x00ff
		},
		Extensions: utlstls.ShuffleChromeTLSExtensions(extensions),
	}
}

// DialCodexRustlsTLS upgrades conn to TLS using CodexRustlsClientHelloSpec.
// No ClientSessionCache is attached so TLS session tickets are never shared
// across distinct Codex OAuth credentials. On error, the caller remains
// responsible for closing conn.
func DialCodexRustlsTLS(ctx context.Context, conn net.Conn, host string, alpn []string, roots *x509.CertPool) (*utlstls.UConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	uconn := utlstls.UClient(conn, &utlstls.Config{
		ServerName: host,
		RootCAs:    roots,
	}, utlstls.HelloCustom)
	if errPreset := uconn.ApplyPreset(CodexRustlsClientHelloSpec(alpn)); errPreset != nil {
		return nil, fmt.Errorf("codex rustls tls: apply ClientHello: %w", errPreset)
	}
	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.TLSHandshakeStart != nil {
		trace.TLSHandshakeStart()
	}
	errHandshake := uconn.HandshakeContext(ctx)
	if trace != nil && trace.TLSHandshakeDone != nil {
		state := uconn.ConnectionState()
		trace.TLSHandshakeDone(stdtls.ConnectionState{
			Version:            state.Version,
			HandshakeComplete:  state.HandshakeComplete,
			DidResume:          state.DidResume,
			CipherSuite:        state.CipherSuite,
			NegotiatedProtocol: state.NegotiatedProtocol,
			ServerName:         state.ServerName,
		}, errHandshake)
	}
	if errHandshake != nil {
		return nil, errHandshake
	}
	return uconn, nil
}

// NewCodexWebsocketDialFuncs returns proxy-aware TCP and TLS dial functions for
// gorilla/websocket.Dialer. Because gorilla/websocket wraps NetDialTLSContext as
// the proxy's own transport dialer when Dialer.Proxy is also set, callers MUST
// leave Dialer.Proxy nil and assign both returned functions to NetDialContext
// and NetDialTLSContext. Invalid proxy settings fail closed on both paths.
func NewCodexWebsocketDialFuncs(
	proxyURL string,
	roots *x509.CertPool,
) (
	tcpDial func(ctx context.Context, network, addr string) (net.Conn, error),
	tlsDial func(ctx context.Context, network, addr string) (net.Conn, error),
) {
	tcpDial = codexWebsocketTCPDialer(proxyURL)
	tlsDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, errDial := tcpDial(ctx, network, addr)
		if errDial != nil {
			return nil, errDial
		}
		host, _, errSplit := net.SplitHostPort(addr)
		if errSplit != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("codex websocket tls: split upstream address: %w", errSplit)
		}
		if IsCodexProtectedHost(host) {
			uconn, errTLS := DialCodexRustlsTLS(ctx, conn, host, []string{"http/1.1"}, roots)
			if errTLS != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("codex websocket tls: handshake upstream: %w", errTLS)
			}
			return wrapCodexWebsocketOrderedConn(uconn), nil
		}
		tlsConn := stdtls.Client(conn, &stdtls.Config{
			ServerName: host,
			RootCAs:    roots,
			MinVersion: stdtls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		})
		if errTLS := tlsConn.HandshakeContext(ctx); errTLS != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("codex websocket tls: handshake upstream: %w", errTLS)
		}
		return wrapCodexWebsocketOrderedConn(tlsConn), nil
	}
	return tcpDial, tlsDial
}

func codexWebsocketTCPDialer(proxyURL string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	baseDialer := &net.Dialer{
		Timeout:   codexDialTimeout,
		KeepAlive: codexDialTimeout,
	}
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			probeURL := &url.URL{Scheme: "https", Host: addr}
			pURL, errEnv := http.ProxyFromEnvironment(&http.Request{URL: probeURL})
			if errEnv != nil {
				return nil, fmt.Errorf("codex proxy env: %w", errEnv)
			}
			if pURL != nil {
				proxyDialer, mode, errBuild := proxyutil.BuildDialer(pURL.String())
				if errBuild != nil {
					return nil, fmt.Errorf("codex proxy env %q: %w", proxyutil.Redact(pURL.String()), errBuild)
				}
				if mode != proxyutil.ModeInherit && proxyDialer != nil {
					return dialWithProxyDialer(ctx, proxyDialer, network, addr)
				}
			}
			return baseDialer.DialContext(ctx, network, addr)
		}
	}

	proxyDialer, mode, errBuild := proxyutil.BuildDialer(trimmed)
	if errBuild != nil {
		log.Errorf("codex websocket: invalid proxy %q: %v", proxyutil.Redact(trimmed), errBuild)
		failErr := fmt.Errorf("codex websocket: invalid proxy %q: %w", proxyutil.Redact(trimmed), errBuild)
		return func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, failErr
		}
	}
	if mode == proxyutil.ModeDirect || proxyDialer == nil {
		return baseDialer.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialWithProxyDialer(ctx, proxyDialer, network, addr)
	}
}

func dialWithProxyDialer(ctx context.Context, dialer proxy.Dialer, network, addr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if contextDialer, ok := dialer.(proxy.ContextDialer); ok {
		return contextDialer.DialContext(ctx, network, addr)
	}
	return dialer.Dial(network, addr)
}

func configureCodexOAuthTransport(transport *http.Transport) http.RoundTripper {
	if transport == nil {
		if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
			transport = def.Clone()
		} else if http.DefaultTransport != nil {
			// Respect custom RoundTripper mocks installed on http.DefaultTransport in tests.
			return http.DefaultTransport
		} else {
			transport = &http.Transport{}
		}
	}
	// Never share idle sockets across distinct Codex OAuth credentials or park
	// stale connections across NAT/proxy idle timeouts.
	transport.MaxIdleConnsPerHost = -1

	// Preserve existing DialTLSContext (e.g. HTTPS proxy tunneling from proxyutil)
	// and caller-supplied custom TLSClientConfig (e.g. httptest TLS servers).
	if transport.DialTLSContext == nil && !hasCustomTLSConfig(transport.TLSClientConfig) {
		baseDial := transport.DialContext
		if baseDial == nil {
			baseDial = (&net.Dialer{
				Timeout:   codexDialTimeout,
				KeepAlive: codexDialTimeout,
			}).DialContext
		}
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := baseDial(ctx, network, addr)
			if errDial != nil {
				return nil, errDial
			}
			host, _, errSplit := net.SplitHostPort(addr)
			if errSplit != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("codex oauth tls: split upstream address: %w", errSplit)
			}
			if IsCodexProtectedHost(host) {
				uconn, errTLS := DialCodexRustlsTLS(ctx, conn, host, []string{"http/1.1"}, nil)
				if errTLS != nil {
					_ = conn.Close()
					return nil, fmt.Errorf("codex oauth tls: handshake upstream: %w", errTLS)
				}
				return uconn, nil
			}
			tlsConn := stdtls.Client(conn, &stdtls.Config{
				ServerName: host,
				MinVersion: stdtls.VersionTLS12,
				NextProtos: []string{"http/1.1"},
			})
			if errTLS := tlsConn.HandshakeContext(ctx); errTLS != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("codex oauth tls: handshake upstream: %w", errTLS)
			}
			return tlsConn, nil
		}
	}
	return transport
}

func hasCustomTLSConfig(cfg *stdtls.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.RootCAs != nil ||
		cfg.InsecureSkipVerify ||
		cfg.ServerName != "" ||
		len(cfg.Certificates) > 0 ||
		cfg.VerifyPeerCertificate != nil ||
		cfg.VerifyConnection != nil
}

// codexOAuthRustlsRoundTripper executes Codex OAuth, SIWC, and Device-Auth
// HTTPS requests to protected OpenAI hosts through a connection-layer proxy
// dialer (http://, https://, socks5://, socks5h://, direct, or fail-closed env
// proxy), followed by native Codex rustls uTLS and wire-accurate HTTP/2 inside
// the tunnel. This prevents Go net/http.Transport from bypassing DialTLSContext
// and leaking bare Go crypto/tls behind HTTP/HTTPS proxies.
type codexOAuthRustlsRoundTripper struct {
	tcpDial  func(ctx context.Context, network, addr string) (net.Conn, error)
	roots    *x509.CertPool
	fallback http.RoundTripper
}

func newCodexOAuthRustlsRoundTripper(proxyURL string, fallback http.RoundTripper) *codexOAuthRustlsRoundTripper {
	return &codexOAuthRustlsRoundTripper{
		tcpDial:  codexWebsocketTCPDialer(proxyURL),
		fallback: fallback,
	}
}

func (t *codexOAuthRustlsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("codex oauth: nil request or URL")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") || !IsCodexProtectedHost(req.URL.Hostname()) {
		if t.fallback != nil {
			return t.fallback.RoundTrip(req)
		}
		return http.DefaultTransport.RoundTrip(req)
	}

	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	hostname := req.URL.Hostname()
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	addr := net.JoinHostPort(hostname, port)

	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.GetConn != nil {
		trace.GetConn(addr)
	}
	rawConn, errDial := t.tcpDial(ctx, "tcp", addr)
	if errDial != nil {
		return nil, fmt.Errorf("codex oauth tls: dial upstream: %w", errDial)
	}

	uconn, errTLS := DialCodexRustlsTLS(ctx, rawConn, hostname, []string{"h2", "http/1.1"}, t.roots)
	if errTLS != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("codex oauth tls: handshake upstream: %w", errTLS)
	}
	if trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: uconn, Reused: false})
	}

	switch proto := uconn.ConnectionState().NegotiatedProtocol; proto {
	case "h2":
		return RoundTripCodexH2(req, uconn, rawConn, nil)
	case "", "http/1.1":
		tr := &http.Transport{
			MaxIdleConnsPerHost: -1,
			ForceAttemptHTTP2:   false,
			DisableCompression:  true,
			TLSNextProto:        make(map[string]func(string, *stdtls.Conn) http.RoundTripper),
			DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
				return uconn, nil
			},
		}
		resp, errRT := tr.RoundTrip(req)
		tr.CloseIdleConnections()
		if errRT != nil {
			closeCodexConns(uconn, rawConn)
			return nil, errRT
		}
		if resp == nil {
			closeCodexConns(uconn, rawConn)
			return nil, errors.New("codex oauth: upstream returned empty response")
		}
		if resp.Body == nil {
			resp.Body = http.NoBody
		}
		resp.Body = &codexCloseConnBody{
			ReadCloser: resp.Body,
			tlsConn:    uconn,
			rawConn:    rawConn,
		}
		return resp, nil
	default:
		closeCodexConns(uconn, rawConn)
		return nil, fmt.Errorf("codex oauth: unsupported negotiated protocol %q", proto)
	}
}

type codexCloseConnBody struct {
	io.ReadCloser
	tlsConn net.Conn
	rawConn net.Conn
}

func (b *codexCloseConnBody) Close() error {
	errBody := b.ReadCloser.Close()
	closeCodexConns(b.tlsConn, b.rawConn)
	return errBody
}

// NewCodexOAuthHTTPClient returns an isolated HTTP client that uses native
// Codex rustls uTLS + wire-accurate HTTP/2 across all proxy modes (including
// HTTP/HTTPS/SOCKS5/direct/env) and fails closed on invalid proxy settings.
func NewCodexOAuthHTTPClient(cfg *config.Config, proxyURL string) (*http.Client, error) {
	effectiveProxy := strings.TrimSpace(proxyURL)
	if effectiveProxy == "" && cfg != nil {
		effectiveProxy = strings.TrimSpace(cfg.ProxyURL)
	}
	if effectiveProxy != "" {
		if _, errParse := proxyutil.Parse(effectiveProxy); errParse != nil {
			return nil, fmt.Errorf("codex oauth: invalid proxy %q: %w", proxyutil.Redact(effectiveProxy), errParse)
		}
	}
	var fallback http.RoundTripper
	if effectiveProxy != "" {
		tr, _, errBuild := proxyutil.BuildHTTPTransport(effectiveProxy)
		if errBuild != nil {
			return nil, fmt.Errorf("codex oauth: invalid proxy %q: %w", proxyutil.Redact(effectiveProxy), errBuild)
		}
		fallback = configureCodexOAuthTransport(tr)
	} else {
		fallback = configureCodexOAuthTransport(nil)
	}
	return &http.Client{
		Transport: newCodexOAuthRustlsRoundTripper(effectiveProxy, fallback),
	}, nil
}

// codexWebsocketHeaderOrder orders HTTP/1.1 WebSocket Upgrade headers to match
// native Rust tokio-tungstenite (RFC 6455 upgrade block first, then lowercase
// Codex headers) instead of Go net/http's Host -> User-Agent -> ASCII sort.
var codexWebsocketHeaderOrder = []string{
	"Host",
	"Connection",
	"Upgrade",
	"Sec-WebSocket-Version",
	"Sec-WebSocket-Key",
	"Sec-WebSocket-Extensions",
	"Sec-WebSocket-Protocol",
	"openai-beta",
	"openai-alpha",
	"chatgpt-account-id",
	"authorization",
	"originator",
	"user-agent",
	"session-id",
	"session_id",
	"thread-id",
	"x-session-id",
	"x-codex-window-id",
	"x-codex-beta-features",
	"x-codex-turn-state",
	"x-codex-turn-metadata",
	"x-codex-routing-hint",
	"x-client-request-id",
	"x-responsesapi-include-timing-metrics",
	"x-openai-internal-codex-responses-lite",
}

func wrapCodexWebsocketOrderedConn(conn net.Conn) net.Conn {
	return httpwire.NewSingleRequestOrderedConn(conn, func(_, _ string) []string {
		return codexWebsocketHeaderOrder
	})
}
