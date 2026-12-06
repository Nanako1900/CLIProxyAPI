package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// compressionFrameRecorder observes the first WebSocket frame after HTTP hijacking.
type compressionFrameRecorder struct {
	net.Conn
	firstByte chan byte
	once      sync.Once
}

func (c *compressionFrameRecorder) Read(data []byte) (int, error) {
	n, errRead := c.Conn.Read(data)
	if n > 0 {
		c.once.Do(func() { c.firstByte <- data[0] })
	}
	return n, errRead
}

type compressionHijackRecorder struct {
	http.ResponseWriter
	firstByte chan byte
}

func (w *compressionHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, errHijack := w.ResponseWriter.(http.Hijacker).Hijack()
	if errHijack != nil {
		return nil, nil, errHijack
	}
	recorder := &compressionFrameRecorder{Conn: conn, firstByte: w.firstByte}
	return recorder, bufio.NewReadWriter(bufio.NewReader(recorder), buffered.Writer), nil
}

func TestWebsocketCompressionRoundTrip(t *testing.T) {
	enabled, disabled := true, false
	for _, provider := range []string{"codex", "xai"} {
		for _, tc := range []struct {
			name string
			cfg  *config.Config
			want bool
		}{
			{name: "nil_config", want: true},
			{name: "default", cfg: &config.Config{}, want: true},
			{name: "enabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &enabled}}, want: true},
			{name: "disabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &disabled}}},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				firstByte := make(chan byte, 1)
				serverErr := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upgrader := websocket.Upgrader{EnableCompression: true, ReadBufferSize: 1024}
					conn, errUpgrade := upgrader.Upgrade(&compressionHijackRecorder{ResponseWriter: w, firstByte: firstByte}, r, nil)
					if errUpgrade != nil {
						serverErr <- errUpgrade
						return
					}
					defer func() {
						if errClose := conn.Close(); errClose != nil {
							log.Errorf("close compression test server websocket: %v", errClose)
						}
					}()
					messageType, payload, errReadMessage := conn.ReadMessage()
					if errReadMessage != nil {
						serverErr <- errReadMessage
						return
					}
					serverErr <- conn.WriteMessage(messageType, payload)
				}))
				defer server.Close()
				wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
				auth := &cliproxyauth.Auth{ProxyURL: "direct"}
				var conn *websocket.Conn
				var closer *websocketConnectionCloser
				var response *http.Response
				var errDial error
				if provider == "codex" {
					conn, closer, response, errDial = NewCodexWebsocketsExecutor(tc.cfg).dialCodexWebsocket(context.Background(), auth, wsURL, nil)
				} else {
					conn, closer, response, errDial = NewXAIWebsocketsExecutor(tc.cfg).dialXAIWebsocket(context.Background(), auth, wsURL, nil)
				}
				if errDial != nil {
					t.Fatal(errDial)
				}
				defer func() {
					if errClose := closer.Close(); errClose != nil {
						log.Errorf("close compression test client websocket: %v", errClose)
					}
				}()
				if !strings.Contains(response.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
					t.Fatal("compression was not negotiated")
				}
				payload := make([]byte, 96*1024)
				random := rand.New(rand.NewSource(6905))
				for i := range payload {
					payload[i] = byte(' ' + random.Intn(95))
				}
				if errWriteMessage := conn.WriteMessage(websocket.TextMessage, payload); errWriteMessage != nil {
					t.Fatal(errWriteMessage)
				}
				_, echoed, errReadMessage := conn.ReadMessage()
				if errReadMessage != nil {
					t.Fatal(errReadMessage)
				}
				if !bytes.Equal(echoed, payload) {
					t.Fatal("large payload echo differs")
				}
				if errServer := <-serverErr; errServer != nil {
					t.Fatal(errServer)
				}
				if got := (<-firstByte)&0x40 != 0; got != tc.want {
					t.Fatalf("frame RSV1 = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestProxyAwareWebsocketDialerInvalidProxyFailsClosed(t *testing.T) {
	t.Parallel()

	var upstreamHit atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit.Store(true)
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	dialer := newProxyAwareWebsocketDialer(
		context.Background(),
		&config.Config{},
		&cliproxyauth.Auth{ProxyURL: "invalid-scheme://127.0.0.1:9999"},
	)
	conn, resp, err := dialer.DialContext(context.Background(), wsURL, nil)
	if err == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		_ = conn.Close()
		t.Fatal("expected websocket dial with invalid proxy to fail closed, got nil error")
	}
	if upstreamHit.Load() {
		t.Fatal("websocket server was contacted directly after invalid proxy configuration (IP leak)")
	}
}

func TestCodexWebsocketDialerFailClosedAndRustlsThroughHTTPConnectProxy(t *testing.T) {
	t.Parallel()

	// 1. Invalid proxy must fail closed on both ws:// and wss:// without contacting upstream.
	var upstreamHit atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit.Store(true)
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()

	badDialer := newCodexWebsocketDialer(
		context.Background(),
		&config.Config{},
		&cliproxyauth.Auth{ProxyURL: "invalid-scheme://127.0.0.1:9999"},
	)
	if badDialer.Proxy != nil {
		t.Fatal("newCodexWebsocketDialer must keep Proxy nil when NetDialTLSContext is set")
	}
	for _, target := range []string{
		"ws" + strings.TrimPrefix(server.URL, "http"),
		"wss" + strings.TrimPrefix(server.URL, "http"),
	} {
		conn, resp, err := badDialer.DialContext(context.Background(), target, nil)
		if err == nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			_ = conn.Close()
			t.Fatalf("expected invalid proxy dial to %s to fail closed", target)
		}
	}
	if upstreamHit.Load() {
		t.Fatal("upstream server contacted directly after invalid proxy (IP leak)")
	}

	// 2. HTTP CONNECT proxy tunneling to wss://chatgpt.com uses rustls with ALPN [http/1.1].
	priv, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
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
	der, err := x509.CreateCertificate(cryptorand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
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

	alpnCh := make(chan []string, 1)
	sniCh := make(chan string, 1)
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen connect proxy: %v", err)
	}
	defer func() { _ = proxyLn.Close() }()

	go func() {
		raw, errAccept := proxyLn.Accept()
		if errAccept != nil {
			return
		}
		defer func() { _ = raw.Close() }()
		br := bufio.NewReader(raw)
		reqLine, errReq := http.ReadRequest(br)
		if errReq != nil || reqLine.Method != http.MethodConnect {
			return
		}
		_, _ = raw.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

		tlsSrv := tls.Server(raw, &tls.Config{
			Certificates: []tls.Certificate{serverCert},
			NextProtos:   []string{"h2", "http/1.1"},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sniCh <- hello.ServerName
				alpnCh <- append([]string(nil), hello.SupportedProtos...)
				return nil, nil
			},
		})
		if errHS := tlsSrv.Handshake(); errHS != nil {
			return
		}
		// Respond with minimal WebSocket upgrade acceptance? Enough to read the HTTP upgrade request.
		upgradeReq, errUpgrade := http.ReadRequest(bufio.NewReader(tlsSrv))
		if errUpgrade == nil && upgradeReq != nil {
			_, _ = tlsSrv.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		}
	}()

	tcpDial, tlsDial := codexauth.NewCodexWebsocketDialFuncs("http://"+proxyLn.Addr().String(), roots)
	d := &websocket.Dialer{
		Proxy:             nil,
		NetDialContext:    tcpDial,
		NetDialTLSContext: tlsDial,
	}
	_, resp, errDial := d.DialContext(context.Background(), "wss://chatgpt.com/backend-api/codex/responses", nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if errDial == nil {
		t.Fatal("expected HTTP 400 response error from mock proxy target")
	}
	if resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected mock target to complete TLS and return 400, got resp=%v err=%v", resp, errDial)
	}
	if gotSNI := <-sniCh; gotSNI != "chatgpt.com" {
		t.Fatalf("SNI = %q, want chatgpt.com", gotSNI)
	}
	if gotALPN := <-alpnCh; strings.Join(gotALPN, ",") != "http/1.1" {
		t.Fatalf("WS ALPN = %v, want [http/1.1]", gotALPN)
	}
}
