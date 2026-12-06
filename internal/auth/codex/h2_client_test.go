package codex

import (
	"bytes"
	"context"
	stdtls "crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestRoundTripCodexH2MatchesNativeAkamaiFingerprintAndHeaderOrder(t *testing.T) {
	t.Parallel()

	cert, pool := mustCreateTestCert(t, "chatgpt.com", false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	type capturedH2 struct {
		settings     string
		windowUpdate uint32
		pseudos      []string
		headers      []string
		userAgent    string
		hasGoUA      bool
		hasConnHdr   bool
	}
	capCh := make(chan capturedH2, 1)
	errCh := make(chan error, 1)
	srvDone := make(chan struct{})

	go func() {
		defer close(srvDone)
		c2, errAccept := ln.Accept()
		if errAccept != nil {
			errCh <- errAccept
			return
		}
		defer func() { _ = c2.Close() }()
		srv := stdtls.Server(c2, &stdtls.Config{
			Certificates: []stdtls.Certificate{cert},
			NextProtos:   []string{"h2"},
		})
		if err := srv.Handshake(); err != nil {
			errCh <- err
			return
		}
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(srv, preface); err != nil {
			errCh <- err
			return
		}
		fr := http2.NewFramer(srv, srv)
		_ = fr.WriteSettings()

		var got capturedH2
		dec := hpack.NewDecoder(4096, func(hf hpack.HeaderField) {
			if strings.HasPrefix(hf.Name, ":") {
				got.pseudos = append(got.pseudos, hf.Name)
			} else {
				got.headers = append(got.headers, hf.Name)
				if hf.Name == "user-agent" {
					got.userAgent = hf.Value
					if strings.Contains(hf.Value, "Go-http-client") {
						got.hasGoUA = true
					}
				}
				if hf.Name == "connection" {
					got.hasConnHdr = true
				}
			}
		})

		headersDone := false
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				if !headersDone {
					errCh <- err
				}
				return
			}
			switch ff := f.(type) {
			case *http2.SettingsFrame:
				if !ff.IsAck() {
					var parts []string
					_ = ff.ForeachSetting(func(s http2.Setting) error {
						parts = append(parts, fmt.Sprintf("%d:%d", s.ID, s.Val))
						return nil
					})
					got.settings = strings.Join(parts, ";")
					_ = fr.WriteSettingsAck()
				}
			case *http2.WindowUpdateFrame:
				if ff.StreamID == 0 {
					got.windowUpdate = ff.Increment
				}
			case *http2.HeadersFrame:
				_, _ = dec.Write(ff.HeaderBlockFragment())
				if ff.HeadersEnded() {
					_ = dec.Close()
					headersDone = true
					capCh <- got
				}
			case *http2.DataFrame:
				if ff.StreamEnded() {
					// Send 200 OK + JSON body after reading request body.
					var hbuf bytes.Buffer
					enc := hpack.NewEncoder(&hbuf)
					_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
					_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/json"})
					_ = fr.WriteHeaders(http2.HeadersFrameParam{
						StreamID:      1,
						BlockFragment: hbuf.Bytes(),
						EndHeaders:    true,
					})
					_ = fr.WriteData(1, true, []byte(`{"ok":true}`))
					return
				}
			}
		}
	}()

	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c1.Close() }()

	uconn, err := DialCodexRustlsTLS(context.Background(), c1, "chatgpt.com", []string{"h2", "http/1.1"}, pool)
	if err != nil {
		t.Fatalf("DialCodexRustlsTLS: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{"model":"gpt-5.4"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Codex-Beta-Features", "remote_compaction_v2")
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Originator", "codex-tui")
	req.Header.Set("User-Agent", "codex-tui/0.174.0 (Mac OS 27.3.0; arm64)")
	req.Header.Set("Accept-Encoding", "zstd,gzip")
	req.Header.Set("Connection", "Keep-Alive") // must be stripped on H2

	wantOrder := []string{
		"x-codex-beta-features",
		"authorization",
		"originator",
		"user-agent",
		"accept-encoding",
		"content-length",
	}

	resp, err := RoundTripCodexH2(req, uconn, c1, wantOrder)
	if err != nil {
		t.Fatalf("RoundTripCodexH2: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("unexpected response status=%d body=%q", resp.StatusCode, string(body))
	}

	select {
	case errSrv := <-errCh:
		t.Fatalf("server error: %v", errSrv)
	case got := <-capCh:
		if got.settings != "2:0;4:2097152;5:16384;6:16384" {
			t.Fatalf("H2 SETTINGS = %q, want 2:0;4:2097152;5:16384;6:16384", got.settings)
		}
		if got.windowUpdate != 5177345 {
			t.Fatalf("H2 conn WINDOW_UPDATE = %d, want 5177345", got.windowUpdate)
		}
		wantPseudos := ":method,:scheme,:authority,:path"
		if strings.Join(got.pseudos, ",") != wantPseudos {
			t.Fatalf("H2 pseudo-header order = %v, want %s", got.pseudos, wantPseudos)
		}
		if strings.Join(got.headers, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("H2 header order = %v, want %v", got.headers, wantOrder)
		}
		if got.hasGoUA {
			t.Fatal("H2 unexpectedly emitted Go-http-client UA")
		}
		if got.hasConnHdr {
			t.Fatal("H2 unexpectedly emitted Connection header")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for captured H2 frames")
	}
	<-srvDone
}

func TestRoundTripCodexH2LargeBidirectionalFlowControlAndPing(t *testing.T) {
	t.Parallel()

	cert, pool := mustCreateTestCert(t, "chatgpt.com", false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	largeReqBody := bytes.Repeat([]byte("A"), 256*1024)  // 256 KiB (> 64 KiB initial window)
	largeRespBody := bytes.Repeat([]byte("Z"), 3*1024*1024) // 3 MiB (> 2 MiB stream window)

	h2Srv := &http2.Server{}
	go func() {
		raw, errAccept := ln.Accept()
		if errAccept != nil {
			return
		}
		defer func() { _ = raw.Close() }()
		tlsSrv := stdtls.Server(raw, &stdtls.Config{
			Certificates: []stdtls.Certificate{cert},
			NextProtos:   []string{"h2"},
		})
		if errHS := tlsSrv.Handshake(); errHS != nil {
			return
		}
		h2Srv.ServeConn(tlsSrv, &http2.ServeConnOpts{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("User-Agent") != "" {
					http.Error(w, "unexpected UA: "+r.Header.Get("User-Agent"), http.StatusBadRequest)
					return
				}
				gotReq, errRead := io.ReadAll(r.Body)
				if errRead != nil || !bytes.Equal(gotReq, largeReqBody) {
					http.Error(w, "body mismatch", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(largeRespBody)
			}),
		})
	}()

	rawConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	uconn, err := DialCodexRustlsTLS(context.Background(), rawConn, "chatgpt.com", []string{"h2", "http/1.1"}, pool)
	if err != nil {
		_ = rawConn.Close()
		t.Fatalf("DialCodexRustlsTLS: %v", err)
	}

	// Intentionally leave User-Agent unset to verify Go-http-client/2.0 is NOT injected.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", bytes.NewReader(largeReqBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	resp, err := RoundTripCodexH2(req, uconn, rawConn, nil)
	if err != nil {
		t.Fatalf("RoundTripCodexH2: %v", err)
	}
	gotResp, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %q", resp.StatusCode, string(gotResp))
	}
	if !bytes.Equal(gotResp, largeRespBody) {
		t.Fatalf("response len = %d, want %d", len(gotResp), len(largeRespBody))
	}
}
