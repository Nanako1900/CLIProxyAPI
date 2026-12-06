package codex

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	stdtls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestIsCodexProtectedHost(t *testing.T) {
	t.Parallel()

	for _, host := range []string{
		"chatgpt.com",
		"CHATGPT.COM",
		"chatgpt.com.",
		" api.openai.com ",
		"auth.openai.com",
	} {
		if !IsCodexProtectedHost(host) {
			t.Fatalf("IsCodexProtectedHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{
		"",
		"127.0.0.1",
		"localhost",
		"example.com",
		"evil-chatgpt.com",
		"sub.chatgpt.com",
	} {
		if IsCodexProtectedHost(host) {
			t.Fatalf("IsCodexProtectedHost(%q) = true, want false", host)
		}
	}
}

func TestCodexRustlsClientHelloMatchesNativeJA4(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		alpn    []string
		wantJA4 string
	}{
		{
			name:    "default_h2",
			alpn:    nil,
			wantJA4: "t13d1011h2_61a7ad8aa9b6_0d308c48d2a3",
		},
		{
			name:    "http1_websocket",
			alpn:    []string{"http/1.1"},
			wantJA4: "t13d1011h1_61a7ad8aa9b6_0d308c48d2a3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawHello := captureCodexClientHello(t, "chatgpt.com", tc.alpn)
			gotJA4, gotALPN, extIDs, hasGREASE := parseClientHelloJA4(t, rawHello)
			if gotJA4 != tc.wantJA4 {
				t.Fatalf("JA4 = %q, want %q", gotJA4, tc.wantJA4)
			}
			if hasGREASE {
				t.Fatal("rustls ClientHello unexpectedly contained GREASE value")
			}
			for _, id := range extIDs {
				if id == 17613 || id == 17513 || id == 0xfe0d || id == 27 {
					t.Fatalf("rustls ClientHello unexpectedly contained Chrome-only extension %d", id)
				}
			}
			wantALPN := tc.alpn
			if len(wantALPN) == 0 {
				wantALPN = []string{"h2", "http/1.1"}
			}
			if strings.Join(gotALPN, ",") != strings.Join(wantALPN, ",") {
				t.Fatalf("ALPN = %v, want %v", gotALPN, wantALPN)
			}
		})
	}
}

func TestDialCodexRustlsTLSHandshakesTLS13AndTLS12(t *testing.T) {
	t.Parallel()

	ecdsaCert, ecdsaPool := mustCreateTestCert(t, "chatgpt.com", false)
	rsaCert, rsaPool := mustCreateTestCert(t, "auth.openai.com", true)

	cases := []struct {
		name        string
		host        string
		cert        stdtls.Certificate
		roots       *x509.CertPool
		maxVersion  uint16
		serverALPN  []string
		clientALPN  []string
		wantProto   string
		wantVersion uint16
	}{
		{
			name:        "tls13_ecdsa_h2",
			host:        "chatgpt.com",
			cert:        ecdsaCert,
			roots:       ecdsaPool,
			maxVersion:  stdtls.VersionTLS13,
			serverALPN:  []string{"h2", "http/1.1"},
			clientALPN:  []string{"h2", "http/1.1"},
			wantProto:   "h2",
			wantVersion: stdtls.VersionTLS13,
		},
		{
			name:        "tls13_rsa_http1",
			host:        "auth.openai.com",
			cert:        rsaCert,
			roots:       rsaPool,
			maxVersion:  stdtls.VersionTLS13,
			serverALPN:  []string{"h2", "http/1.1"},
			clientALPN:  []string{"http/1.1"},
			wantProto:   "http/1.1",
			wantVersion: stdtls.VersionTLS13,
		},
		{
			name:        "tls12_ecdsa_http1",
			host:        "chatgpt.com",
			cert:        ecdsaCert,
			roots:       ecdsaPool,
			maxVersion:  stdtls.VersionTLS12,
			serverALPN:  []string{"http/1.1"},
			clientALPN:  []string{"h2", "http/1.1"},
			wantProto:   "http/1.1",
			wantVersion: stdtls.VersionTLS12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close(); _ = c2.Close() }()

			srvErr := make(chan error, 1)
			go func() {
				srv := stdtls.Server(c2, &stdtls.Config{
					Certificates: []stdtls.Certificate{tc.cert},
					MinVersion:   stdtls.VersionTLS12,
					MaxVersion:   tc.maxVersion,
					NextProtos:   tc.serverALPN,
				})
				err := srv.Handshake()
				if err == nil {
					_, _ = srv.Write([]byte("ok"))
				}
				srvErr <- err
				_ = c2.Close()
			}()

			uconn, err := DialCodexRustlsTLS(context.Background(), c1, tc.host, tc.clientALPN, tc.roots)
			if err != nil {
				t.Fatalf("DialCodexRustlsTLS failed: %v", err)
			}
			defer func() {
				_ = c1.Close()
				_ = uconn.Close()
			}()

			buf := make([]byte, 2)
			if _, errRead := io.ReadFull(uconn, buf); errRead != nil {
				t.Fatalf("read after handshake: %v", errRead)
			}
			if string(buf) != "ok" {
				t.Fatalf("payload = %q, want ok", string(buf))
			}
			if errServer := <-srvErr; errServer != nil {
				t.Fatalf("server handshake error: %v", errServer)
			}

			state := uconn.ConnectionState()
			if state.Version != tc.wantVersion {
				t.Fatalf("TLS version = 0x%04x, want 0x%04x", state.Version, tc.wantVersion)
			}
			if state.NegotiatedProtocol != tc.wantProto {
				t.Fatalf("negotiated ALPN = %q, want %q", state.NegotiatedProtocol, tc.wantProto)
			}
		})
	}
}

func TestNewCodexAuthConfiguresIsolatedOAuthTransport(t *testing.T) {
	t.Parallel()

	auth := NewCodexAuth(nil)
	tr, ok := auth.httpClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", auth.httpClient.Transport)
	}
	if tr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want -1 for isolated per-request OAuth connections", tr.MaxIdleConnsPerHost)
	}
	if tr.DialTLSContext == nil {
		t.Fatal("expected DialTLSContext to be configured for Codex rustls OAuth handshake")
	}
}

func captureCodexClientHello(t *testing.T, host string, alpn []string) []byte {
	t.Helper()

	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()

	rawCh := make(chan []byte, 1)
	go func() {
		defer func() { _ = c2.Close() }()
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(c2, hdr); err != nil {
			return
		}
		recordLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		payload := make([]byte, recordLen)
		if _, err := io.ReadFull(c2, payload); err != nil {
			return
		}
		rawCh <- payload
	}()

	_, _ = DialCodexRustlsTLS(context.Background(), c1, host, alpn, nil)

	select {
	case raw := <-rawCh:
		return raw
	case <-time.After(5 * time.Second):
		t.Fatal("timed out capturing ClientHello")
		return nil
	}
}

func parseClientHelloJA4(t *testing.T, handshake []byte) (string, []string, []uint16, bool) {
	t.Helper()

	if len(handshake) < 42 || handshake[0] != 0x01 {
		t.Fatalf("invalid ClientHello handshake message (len=%d)", len(handshake))
	}
	pos := 4 + 2 + 32 // type+len, legacy_version, random
	sessionIDLen := int(handshake[pos])
	pos += 1 + sessionIDLen
	cipherLen := int(binary.BigEndian.Uint16(handshake[pos : pos+2]))
	pos += 2
	var ciphers []uint16
	hasGREASE := false
	for i := 0; i < cipherLen; i += 2 {
		cs := binary.BigEndian.Uint16(handshake[pos+i : pos+i+2])
		if isGREASEUint16(cs) {
			hasGREASE = true
			continue
		}
		ciphers = append(ciphers, cs)
	}
	pos += cipherLen
	compLen := int(handshake[pos])
	pos += 1 + compLen
	extTotalLen := int(binary.BigEndian.Uint16(handshake[pos : pos+2]))
	pos += 2
	extEnd := pos + extTotalLen

	var allExtIDs []uint16
	var ja4ExtIDs []uint16
	var sigAlgs []uint16
	var alpn []string
	hasSNI := false
	maxVer := uint16(0x0303)

	for pos+4 <= extEnd {
		extID := binary.BigEndian.Uint16(handshake[pos : pos+2])
		extLen := int(binary.BigEndian.Uint16(handshake[pos+2 : pos+4]))
		pos += 4
		data := handshake[pos : pos+extLen]
		pos += extLen

		if isGREASEUint16(extID) {
			hasGREASE = true
			continue
		}
		allExtIDs = append(allExtIDs, extID)
		if extID != 0x0000 && extID != 0x0010 {
			ja4ExtIDs = append(ja4ExtIDs, extID)
		}
		switch extID {
		case 0x0000:
			hasSNI = true
		case 0x000d:
			if len(data) >= 2 {
				listLen := int(binary.BigEndian.Uint16(data[0:2]))
				for i := 2; i+2 <= 2+listLen && i+2 <= len(data); i += 2 {
					sigAlgs = append(sigAlgs, binary.BigEndian.Uint16(data[i:i+2]))
				}
			}
		case 0x0010:
			if len(data) >= 2 {
				listLen := int(binary.BigEndian.Uint16(data[0:2]))
				for i := 2; i < 2+listLen && i < len(data); {
					n := int(data[i])
					i++
					if i+n <= len(data) {
						alpn = append(alpn, string(data[i:i+n]))
					}
					i += n
				}
			}
		case 0x002b:
			if len(data) >= 1 {
				listLen := int(data[0])
				for i := 1; i+2 <= 1+listLen && i+2 <= len(data); i += 2 {
					v := binary.BigEndian.Uint16(data[i : i+2])
					if !isGREASEUint16(v) && v > maxVer {
						maxVer = v
					}
				}
			}
		}
	}

	verStr := "12"
	if maxVer == 0x0304 {
		verStr = "13"
	}
	sniChar := "i"
	if hasSNI {
		sniChar = "d"
	}
	alpnChars := "00"
	if len(alpn) > 0 && len(alpn[0]) > 0 {
		first := alpn[0]
		alpnChars = string([]byte{first[0], first[len(first)-1]})
	}
	ja4A := fmt.Sprintf("t%s%s%02d%02d%s", verStr, sniChar, len(ciphers), len(allExtIDs), alpnChars)

	sortedCiphers := append([]uint16(nil), ciphers...)
	sort.Slice(sortedCiphers, func(i, j int) bool { return sortedCiphers[i] < sortedCiphers[j] })
	cipherHex := make([]string, len(sortedCiphers))
	for i, c := range sortedCiphers {
		cipherHex[i] = fmt.Sprintf("%04x", c)
	}
	hB := sha256.Sum256([]byte(strings.Join(cipherHex, ",")))
	ja4B := hex.EncodeToString(hB[:])[:12]

	sortedExts := append([]uint16(nil), ja4ExtIDs...)
	sort.Slice(sortedExts, func(i, j int) bool { return sortedExts[i] < sortedExts[j] })
	extHex := make([]string, len(sortedExts))
	for i, e := range sortedExts {
		extHex[i] = fmt.Sprintf("%04x", e)
	}
	sigHex := make([]string, len(sigAlgs))
	for i, s := range sigAlgs {
		sigHex[i] = fmt.Sprintf("%04x", s)
	}
	ja4CInput := strings.Join(extHex, ",") + "_" + strings.Join(sigHex, ",")
	hC := sha256.Sum256([]byte(ja4CInput))
	ja4C := hex.EncodeToString(hC[:])[:12]

	return ja4A + "_" + ja4B + "_" + ja4C, alpn, allExtIDs, hasGREASE
}

func isGREASEUint16(v uint16) bool {
	return (v&0x0f0f) == 0x0a0a && byte(v>>8) == byte(v)
}

func mustCreateTestCert(t *testing.T, host string, useRSA bool) (stdtls.Certificate, *x509.CertPool) {
	t.Helper()

	var priv any
	var pub any
	if useRSA {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("rsa generate: %v", err)
		}
		priv, pub = key, &key.PublicKey
	} else {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("ecdsa generate: %v", err)
		}
		priv, pub = key, &key.PublicKey
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: host},
		DNSNames:              []string{host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return stdtls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, pool
}
