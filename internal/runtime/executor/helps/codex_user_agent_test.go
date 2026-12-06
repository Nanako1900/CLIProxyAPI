package helps

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"golang.org/x/net/http2"
)

func TestApplyCodexUALabHeadersAndWireOrder(t *testing.T) {
	const codexUA = "codex-tui/0.172.0 (Mac OS 27.3.0; arm64) Apple_Terminal/489.11 (codex-tui; 0.172.0)"
	wantOrder := []string{
		"x-codex-beta-features",
		"x-codex-window-id",
		"x-codex-turn-metadata",
		"x-client-request-id",
		"session-id",
		"thread-id",
		"accept",
		"content-type",
		"authorization",
		"originator",
		"user-agent",
		"accept-encoding",
		"host",
		"content-length",
	}

	cfg := &config.Config{
		CodexHeaderDefaults: config.CodexHeaderDefaults{
			UserAgent:      codexUA,
			Originator:     "codex-tui",
			BetaFeatures:   "remote_compaction_v2",
			AcceptEncoding: "zstd,gzip",
			ForceHTTP1:     true,
			HeaderOrder:    wantOrder,
		},
	}

	// Verify ApplyConfiguredUserAgent ignores legacy credential overrides and applies UALab headers.
	req, err := http.NewRequest(http.MethodPost, "http://api.example.invalid/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Codex-Window-Id", "win-1")
	req.Header.Set("X-Codex-Turn-Metadata", `{"turn_id":"t1"}`)
	req.Header.Set("X-Client-Request-Id", "req-1")
	req.Header.Set("Session-Id", "sess-1")
	req.Header.Set("Thread-Id", "thread-1")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Connection", "Keep-Alive")

	// Account without per-credential UA inherits the global UALab profile verbatim.
	existingAuth := &cliproxyauth.Auth{
		Provider: "codex",
	}
	ApplyConfiguredUserAgent(context.Background(), req.Header, cfg, existingAuth, "codex", nil)

	if got := req.Header.Get("User-Agent"); got != codexUA {
		t.Fatalf("User-Agent = %q, want %q", got, codexUA)
	}
	if got := req.Header.Get("Originator"); got != "codex-tui" {
		t.Fatalf("Originator = %q, want codex-tui", got)
	}
	if got := req.Header.Get("X-Codex-Beta-Features"); got != "remote_compaction_v2" {
		t.Fatalf("X-Codex-Beta-Features = %q, want remote_compaction_v2", got)
	}
	if got := req.Header.Get("Accept-Encoding"); got != "zstd,gzip" {
		t.Fatalf("Accept-Encoding = %q, want zstd,gzip", got)
	}
	if got := req.Header.Get("Connection"); got != "" {
		t.Fatalf("Connection = %q, want empty when omitted from HeaderOrder", got)
	}

	// Exercise wire-level HTTP/1.1 header order and exact lowercase header casing via net.Pipe.
	rawCh := make(chan string, 1)
	dialer := &codexPipeDialer{
		onServerConn: func(srv net.Conn) {
			defer func() { _ = srv.Close() }()
			br := bufio.NewReader(srv)
			var raw bytes.Buffer
			for {
				line, errLine := br.ReadString('\n')
				if errLine != nil {
					break
				}
				raw.WriteString(line)
				if line == "\r\n" {
					break
				}
			}
			_, _ = io.CopyN(io.Discard, br, int64(len(`{"model":"gpt-6.2-sol"}`)))
			rawCh <- raw.String()
			_, _ = srv.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"))
		},
	}

	tr := newCodexOrderedTransportForDialer(dialer, cfg.CodexHeaderDefaults.HeaderOrder, nil)
	client := &http.Client{Transport: tr}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do error = %v", err)
	}
	_ = resp.Body.Close()

	rawHeaders := <-rawCh
	lines := strings.Split(strings.TrimSuffix(rawHeaders, "\r\n\r\n"), "\r\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "POST /v1/responses HTTP/1.1") {
		t.Fatalf("unexpected request line: %q", rawHeaders)
	}
	gotOrder := make([]string, 0, len(lines)-1)
	for _, line := range lines[1:] {
		name, _, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("malformed wire header line %q", line)
		}
		gotOrder = append(gotOrder, name)
	}
	if strings.Join(gotOrder, " -> ") != strings.Join(wantOrder, " -> ") {
		t.Fatalf("wire header order mismatch:\ngot:  %s\nwant: %s\nraw:\n%s",
			strings.Join(gotOrder, " -> "), strings.Join(wantOrder, " -> "), rawHeaders)
	}
}

func TestCodexUnconfiguredDoesNotInjectDefaultOrAuto(t *testing.T) {
	headers := http.Header{}
	ApplyCodexUALabHeaders(headers, &config.Config{})
	if got := headers.Get("User-Agent"); got != "" {
		t.Fatalf("expected empty User-Agent when unconfigured, got %q", got)
	}
	ApplyCodexUALabHeaders(headers, &config.Config{
		CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "auto"},
	})
	if got := headers.Get("User-Agent"); got != "" {
		t.Fatalf("expected auto User-Agent to be ignored for Codex, got %q", got)
	}
	if ResolveCodexUserAgent(&config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "auto"}}) != "" {
		t.Fatal("ResolveCodexUserAgent should return empty for auto")
	}
}

func TestDialCodexChatGPTHTTP1TLSNegotiatesHTTP11(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "chatgpt.com"},
		DNSNames:     []string{"chatgpt.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}

	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()

	alpnCh := make(chan []string, 1)
	go func() {
		srv := tls.Server(c2, &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				alpnCh <- append([]string(nil), hello.SupportedProtos...)
				return nil, io.EOF
			},
		})
		_ = srv.Handshake()
		_ = srv.Close()
	}()

	// dialCodexChatGPTHTTP1TLS validates cert against system roots, so handshake
	// will fail cert verification after sending ClientHello — which is enough to
	// inspect the exact ClientHello ALPN list advertised by our uTLS preset.
	_, _ = dialCodexChatGPTHTTP1TLS(context.Background(), c1, "chatgpt.com")
	select {
	case protos := <-alpnCh:
		if len(protos) != 1 || protos[0] != "http/1.1" {
			t.Fatalf("ClientHello ALPN = %v, want [http/1.1]", protos)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ClientHello ALPN")
	}
}

type codexPipeDialer struct {
	onServerConn func(net.Conn)
}

func (d *codexPipeDialer) Dial(_, _ string) (net.Conn, error) {
	return d.DialContext(context.Background(), "", "")
}

func (d *codexPipeDialer) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	go d.onServerConn(server)
	return client, nil
}

func TestAPICallTransportsFailClosedOnInvalidProxyAndIgnoreEnvProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan struct{}, 4)
	go func() {
		for {
			conn, errAccept := ln.Accept()
			if errAccept != nil {
				return
			}
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()

	// Verify strictAPICallDialerForProxy ignores process HTTP_PROXY/HTTPS_PROXY
	// when no proxy is configured, and fails closed when an invalid proxy is given.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	badProxy := "invalid-scheme://127.0.0.1:9999"
	cfg := &config.Config{
		CodexHeaderDefaults: config.CodexHeaderDefaults{
			UserAgent:   "codex-tui/0.172.0 (Mac OS 27.3.0; arm64) Apple_Terminal/489.11 (codex-tui; 0.172.0)",
			HeaderOrder: []string{"user-agent", "host"},
		},
		GeminiHeaderDefaults: config.GeminiHeaderDefaults{
			UserAgent:   "GeminiCLI/0.37.2",
			ForceHTTP1:  true,
			HeaderOrder: []string{"User-Agent", "Host"},
		},
	}

	transports := []struct {
		name string
		rt   http.RoundTripper
	}{
		{name: "codex", rt: NewCodexAPICallTransport(cfg, badProxy)},
		{name: "claude", rt: NewClaudeAPICallTransport(badProxy)},
		{name: "gemini", rt: NewGeminiAPICallTransport(cfg, badProxy)},
	}
	for _, tc := range transports {
		req, errReq := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/probe", nil)
		if errReq != nil {
			t.Fatalf("%s: new request: %v", tc.name, errReq)
		}
		resp, errDo := tc.rt.RoundTrip(req)
		if errDo == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: expected invalid proxy to fail closed, got nil error", tc.name)
		}
	}

	select {
	case <-accepted:
		t.Fatal("listener received direct TCP connection after invalid proxy configuration (IP leak)")
	default:
	}

	// Verify strictAPICallDialerForProxy("") connects directly to local listener
	// despite HTTP_PROXY/HTTPS_PROXY pointing to dead port 1.
	directDialer := strictAPICallDialerForProxy("")
	conn, errDirect := directDialer.Dial("tcp", ln.Addr().String())
	if errDirect != nil {
		t.Fatalf("expected direct dialer to ignore env proxy, got error: %v", errDirect)
	}
	_ = conn.Close()
}

func TestResolveClaudeEffectiveUserAgent(t *testing.T) {
	t.Parallel()

	// 1. Fixed config UA wins over default baseline.
	fixedCfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: "claude-cli/2.1.331 (external, sdk-cli)",
		},
	}
	if got := ResolveClaudeEffectiveUserAgent(fixedCfg, nil); got != "claude-cli/2.1.331 (external, sdk-cli)" {
		t.Fatalf("fixed UA = %q, want claude-cli/2.1.331 (external, sdk-cli)", got)
	}

	// 2. Credential static UA override wins over global fixed config UA.
	authWithOverride := &cliproxyauth.Auth{
		Provider: "claude",
		Attributes: map[string]string{
			"header:User-Agent": "claude-cli/2.1.999 (external, cli)",
		},
	}
	if got := ResolveClaudeEffectiveUserAgent(fixedCfg, authWithOverride); got != "claude-cli/2.1.999 (external, cli)" {
		t.Fatalf("credential override UA = %q, want claude-cli/2.1.999 (external, cli)", got)
	}

	// 3. "auto" never returns literal "auto"; resolves to an actual Claude CLI UA.
	autoCfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: "auto",
		},
	}
	gotAuto := ResolveClaudeEffectiveUserAgent(autoCfg, nil)
	if gotAuto == "" || strings.EqualFold(gotAuto, "auto") {
		t.Fatalf("auto UA = %q, want resolved Claude CLI UA", gotAuto)
	}
}

func TestResolveClaudeBillingVersionFollowsPerAccountOverride(t *testing.T) {
	t.Parallel()

	globalCfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: "claude-cli/2.1.319 (external, cli)",
		},
	}

	// Existing account without per-account override keeps global cc_version.
	if got := ResolveClaudeBillingVersion(globalCfg, &cliproxyauth.Auth{Provider: "claude"}); got != "2.1.319" {
		t.Fatalf("existing account billing version = %q, want 2.1.319", got)
	}

	// New account with per-account UA override aligns cc_version to 2.1.331 without touching global config.
	newAccount := &cliproxyauth.Auth{
		Provider: "claude",
		Attributes: map[string]string{
			"header:User-Agent": "claude-cli/2.1.331 (external, sdk-cli)",
		},
	}
	if got := ResolveClaudeBillingVersion(globalCfg, newAccount); got != "2.1.331" {
		t.Fatalf("new account billing version = %q, want 2.1.331", got)
	}

	// "auto" or template variables on credential fall back safely to global version.
	for _, raw := range []string{"auto", "$X-Client-UA", "$CPA-SESSION-ID"} {
		auth := &cliproxyauth.Auth{
			Provider:   "claude",
			Attributes: map[string]string{"header:User-Agent": raw},
		}
		if got := ResolveClaudeBillingVersion(globalCfg, auth); got != "2.1.319" {
			t.Fatalf("fallback for %q = %q, want 2.1.319", raw, got)
		}
	}
}

func TestCodexPerAccountUALabOverridePreservesGlobalAccounts(t *testing.T) {
	t.Parallel()

	const globalUA = "codex-tui/0.160.0 (Mac OS 26.0.0; arm64) Apple_Terminal/480 (codex-tui; 0.160.0)"
	const newAccountUA = "codex-tui/0.172.0 (Mac OS 27.3.0; arm64) Apple_Terminal/489.11 (codex-tui; 0.172.0)"

	cfg := &config.Config{
		CodexHeaderDefaults: config.CodexHeaderDefaults{
			UserAgent:      globalUA,
			Originator:     "codex_tui_old",
			BetaFeatures:   "old_beta",
			AcceptEncoding: "gzip",
		},
	}

	oldAuth := &cliproxyauth.Auth{Provider: "codex"}
	newAuth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"header:User-Agent":            newAccountUA,
			"header:Originator":            "codex_tui_new",
			"header:X-Codex-Beta-Features": "js_repl,apps",
			"header:Accept-Encoding":       "zstd,gzip",
		},
	}
	autoAuth := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{"header:User-Agent": "auto"},
	}

	if got := CodexCredentialUserAgent(oldAuth); got != "" {
		t.Fatalf("CodexCredentialUserAgent(oldAuth) = %q, want empty", got)
	}
	if got := CodexCredentialUserAgent(autoAuth); got != "" {
		t.Fatalf("CodexCredentialUserAgent(autoAuth) = %q, want empty", got)
	}
	if got := CodexCredentialUserAgent(newAuth); got != newAccountUA {
		t.Fatalf("CodexCredentialUserAgent(newAuth) = %q, want %q", got, newAccountUA)
	}

	// Old account keeps global UA & identity headers untouched.
	oldHeaders := http.Header{}
	ApplyConfiguredUserAgent(context.Background(), oldHeaders, cfg, oldAuth, "codex", nil)
	if oldHeaders.Get("User-Agent") != globalUA || oldHeaders.Get("Originator") != "codex_tui_old" ||
		oldHeaders.Get("X-Codex-Beta-Features") != "old_beta" || oldHeaders.Get("Accept-Encoding") != "gzip" {
		t.Fatalf("old account headers mutated: %+v", oldHeaders)
	}

	// New account gets its own per-account UALab headers on both HTTP and WebSocket.
	newHeaders := http.Header{}
	ApplyConfiguredUserAgent(context.Background(), newHeaders, cfg, newAuth, "codex", nil)
	if newHeaders.Get("User-Agent") != newAccountUA || newHeaders.Get("Originator") != "codex_tui_new" ||
		newHeaders.Get("X-Codex-Beta-Features") != "js_repl,apps" || newHeaders.Get("Accept-Encoding") != "zstd,gzip" {
		t.Fatalf("new account HTTP headers mismatch: %+v", newHeaders)
	}

	wsHeaders := http.Header{}
	ApplyCodexUALabWebsocketHeadersForAuth(wsHeaders, cfg, newAuth)
	if wsHeaders.Get("User-Agent") != newAccountUA || wsHeaders.Get("Originator") != "codex_tui_new" ||
		wsHeaders.Get("X-Codex-Beta-Features") != "js_repl,apps" {
		t.Fatalf("new account WS headers mismatch: %+v", wsHeaders)
	}
	if wsHeaders.Get("Accept-Encoding") != "" {
		t.Fatalf("WS headers must not mutate Accept-Encoding, got %q", wsHeaders.Get("Accept-Encoding"))
	}

	// ResolveCodexUserAgentForAuth returns per-account UA for OAuth refresh and global for old/auto.
	if got := ResolveCodexUserAgentForAuth(cfg, oldAuth); got != globalUA {
		t.Fatalf("ResolveCodexUserAgentForAuth(old) = %q, want %q", got, globalUA)
	}
	if got := ResolveCodexUserAgentForAuth(cfg, autoAuth); got != globalUA {
		t.Fatalf("ResolveCodexUserAgentForAuth(auto) = %q, want %q", got, globalUA)
	}
	if got := ResolveCodexUserAgentForAuth(cfg, newAuth); got != newAccountUA {
		t.Fatalf("ResolveCodexUserAgentForAuth(new) = %q, want %q", got, newAccountUA)
	}
}

func TestCodexProtectedExtraHeadersAreFiltered(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		CodexHeaderDefaults: config.CodexHeaderDefaults{
			UserAgent:  "codex-tui/0.174.0 (Mac OS 27.3.0; arm64)",
			Originator: "codex-tui",
			ExtraHeaders: map[string]string{
				"x-codex-exclude":               "tools,instructions",
				"x-codex-exclude-stream-fields": "sequence_number,reasoning.added.encrypted_content",
				"x-codex-turn-state":            "stale-state",
				"x-codex-routing-hint":          "model=wrong",
				"chatgpt-account-id":            "leaked-account",
				"x-custom-safe":                 "ok",
			},
		},
	}

	httpHeaders := http.Header{}
	ApplyCodexUALabHeaders(httpHeaders, cfg)
	wsHeaders := http.Header{}
	ApplyCodexUALabWebsocketHeaders(wsHeaders, cfg)

	for _, blocked := range []string{
		"X-Codex-Exclude",
		"X-Codex-Exclude-Stream-Fields",
		"X-Codex-Turn-State",
		"X-Codex-Routing-Hint",
		"Chatgpt-Account-Id",
	} {
		if got := httpHeaders.Get(blocked); got != "" {
			t.Fatalf("HTTP headers unexpectedly received blocked ExtraHeader %s=%q", blocked, got)
		}
		if got := wsHeaders.Get(blocked); got != "" {
			t.Fatalf("WS headers unexpectedly received blocked ExtraHeader %s=%q", blocked, got)
		}
	}
	if got := httpHeaders.Get("X-Custom-Safe"); got != "ok" {
		t.Fatalf("safe ExtraHeader missing from HTTP headers: got %q", got)
	}
	if got := wsHeaders.Get("X-Custom-Safe"); got != "ok" {
		t.Fatalf("safe ExtraHeader missing from WS headers: got %q", got)
	}
}

func TestNormalizeCodexWireHeaderOrderPlacesOAuthHeadersBeforeHost(t *testing.T) {
	t.Parallel()

	baseOrder := []string{"originator", "user-agent", "accept-encoding", "host", "content-length"}
	rawCh := make(chan string, 1)
	dialer := &codexPipeDialer{
		onServerConn: func(srv net.Conn) {
			defer func() { _ = srv.Close() }()
			br := bufio.NewReader(srv)
			var raw bytes.Buffer
			for {
				line, errLine := br.ReadString('\n')
				if errLine != nil {
					break
				}
				raw.WriteString(line)
				if line == "\r\n" {
					break
				}
			}
			_, _ = io.CopyN(io.Discard, br, 2)
			rawCh <- raw.String()
			_, _ = srv.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"))
		},
	}

	tr := newCodexOrderedTransportForDialer(dialer, baseOrder, nil)
	if tr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want -1", tr.MaxIdleConnsPerHost)
	}
	req, err := http.NewRequest(http.MethodPost, "http://api.example.invalid/v1/responses", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Originator", "codex-tui")
	req.Header.Set("User-Agent", "codex-tui/0.174.0")
	req.Header.Set("Accept-Encoding", "zstd,gzip")
	req.Header.Set("Chatgpt-Account-Id", "acc-123")
	req.Header.Set("X-Codex-Routing-Hint", "model=gpt-5.4")
	req.Header.Set("Content-Encoding", "zstd")

	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatalf("Do error: %v", err)
	}
	_ = resp.Body.Close()

	rawHeaders := <-rawCh
	lines := strings.Split(strings.TrimSuffix(rawHeaders, "\r\n\r\n"), "\r\n")
	var names []string
	for _, line := range lines[1:] {
		name, _, _ := strings.Cut(line, ":")
		names = append(names, name)
	}
	indexOf := func(target string) int {
		for i, n := range names {
			if n == target {
				return i
			}
		}
		return -1
	}
	hostIdx := indexOf("host")
	clIdx := indexOf("content-length")
	if hostIdx < 0 || clIdx < 0 {
		t.Fatalf("missing host/content-length in %v", names)
	}
	for _, wantLower := range []string{"chatgpt-account-id", "x-codex-routing-hint", "content-encoding"} {
		idx := indexOf(wantLower)
		if idx < 0 {
			t.Fatalf("expected lowercase header %q in %v", wantLower, names)
		}
		if idx >= hostIdx || idx >= clIdx {
			t.Fatalf("header %q (idx=%d) must appear before host (%d) and content-length (%d): %v", wantLower, idx, hostIdx, clIdx, names)
		}
	}
}

func TestReconcileCodexTurnMetadataHeaders(t *testing.T) {
	t.Parallel()

	// 1a. Desktop client rewritten to codex-tui with desktop metadata -> strip both metadata & attestation.
	h1 := http.Header{
		"Originator":            {"codex-tui"},
		"User-Agent":            {"codex-tui/0.174.0"},
		"X-Codex-Turn-Metadata": {`{"turn_id":"t1","client_type":"desktop_app"}`},
		"X-Oai-Attestation":     {"att-1"},
	}
	clientDesktop := http.Header{
		"Originator": {"Codex Desktop"},
		"User-Agent": {"Codex Desktop/1.0"},
	}
	ReconcileCodexTurnMetadataHeaders(h1, clientDesktop)
	if h1.Get("X-Codex-Turn-Metadata") != "" || h1.Get("X-Oai-Attestation") != "" {
		t.Fatalf("expected mismatched Desktop metadata/attestation to be stripped, got %+v", h1)
	}

	// 1b. Desktop client rewritten to codex-tui with generic turn_id metadata -> strip attestation, preserve turn_id.
	h1b := http.Header{
		"Originator":            {"codex-tui"},
		"User-Agent":            {"codex-tui/0.174.0"},
		"X-Codex-Turn-Metadata": {`{"turn_id":"t1"}`},
		"X-Oai-Attestation":     {"att-1"},
	}
	ReconcileCodexTurnMetadataHeaders(h1b, clientDesktop)
	if h1b.Get("X-Oai-Attestation") != "" {
		t.Fatalf("expected cross-family attestation to be stripped, got %+v", h1b)
	}
	if h1b.Get("X-Codex-Turn-Metadata") != `{"turn_id":"t1"}` {
		t.Fatalf("expected generic turn_id metadata preserved, got %q", h1b.Get("X-Codex-Turn-Metadata"))
	}

	// 2. codex-tui client rewritten to codex_exec -> strip mismatched turn metadata.
	h2 := http.Header{
		"Originator":            {"codex_exec"},
		"User-Agent":            {"codex_exec/0.172.0"},
		"X-Codex-Turn-Metadata": {`{"turn_id":"t2"}`},
	}
	clientTUI := http.Header{
		"Originator": {"codex-tui"},
		"User-Agent": {"codex-tui/0.174.0"},
	}
	ReconcileCodexTurnMetadataHeaders(h2, clientTUI)
	if h2.Get("X-Codex-Turn-Metadata") != "" {
		t.Fatalf("expected codex-tui->codex_exec turn metadata to be stripped, got %+v", h2)
	}

	// 3. Matching codex-tui -> codex-tui preserves turn metadata.
	h3 := http.Header{
		"Originator":            {"codex-tui"},
		"User-Agent":            {"codex-tui/0.174.0"},
		"X-Codex-Turn-Metadata": {`{"turn_id":"t3","sandbox":"workspace-write"}`},
	}
	ReconcileCodexTurnMetadataHeaders(h3, clientTUI)
	if h3.Get("X-Codex-Turn-Metadata") == "" {
		t.Fatal("expected matching codex-tui turn metadata to be preserved")
	}

	// 4. Desktop payload marker inside metadata with nil clientHeaders -> stripped for codex-tui.
	h4 := http.Header{
		"Originator":            {"codex-tui"},
		"X-Codex-Turn-Metadata": {`{"client_type":"desktop_app"}`},
	}
	ReconcileCodexTurnMetadataHeaders(h4, nil)
	if h4.Get("X-Codex-Turn-Metadata") != "" {
		t.Fatalf("expected desktop_app metadata marker to be stripped for codex-tui, got %+v", h4)
	}
}

func TestCodexRustlsRoundTripperNegotiatesH2AndIsolatesConnections(t *testing.T) {
	t.Parallel()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "chatgpt.com"},
		DNSNames:              []string{"chatgpt.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	parsedCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsedCert)
	serverCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}

	var dialCount atomic.Int32
	alpnCh := make(chan []string, 2)
	protoCh := make(chan string, 2)
	h2Server := &http2.Server{}

	dialer := &codexPipeDialer{
		onServerConn: func(raw net.Conn) {
			dialCount.Add(1)
			defer func() { _ = raw.Close() }()
			srv := tls.Server(raw, &tls.Config{
				Certificates: []tls.Certificate{serverCert},
				NextProtos:   []string{"h2", "http/1.1"},
				GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					alpnCh <- append([]string(nil), hello.SupportedProtos...)
					return nil, nil
				},
			})
			if errHS := srv.Handshake(); errHS != nil {
				return
			}
			h2Server.ServeConn(srv, &http2.ServeConnOpts{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					protoCh <- r.Proto
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				}),
			})
		},
	}

	rt := &codexRustlsRoundTripper{
		dialer: dialer,
		roots:  roots,
	}
	client := &http.Client{Transport: rt}

	for i, acct := range []string{"acct-A", "acct-B"} {
		req, errReq := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
		if errReq != nil {
			t.Fatalf("req %d: %v", i, errReq)
		}
		req.Header.Set("Chatgpt-Account-Id", acct)
		resp, errDo := client.Do(req)
		if errDo != nil {
			t.Fatalf("req %d (%s) Do failed: %v", i, acct, errDo)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		gotALPN := <-alpnCh
		if strings.Join(gotALPN, ",") != "h2,http/1.1" {
			t.Fatalf("req %d ALPN = %v, want [h2 http/1.1]", i, gotALPN)
		}
		gotProto := <-protoCh
		if gotProto != "HTTP/2.0" {
			t.Fatalf("req %d proto = %q, want HTTP/2.0", i, gotProto)
		}
	}

	if got := dialCount.Load(); got != 2 {
		t.Fatalf("dial count = %d, want 2 isolated connections (no cross-account keep-alive reuse)", got)
	}
}
