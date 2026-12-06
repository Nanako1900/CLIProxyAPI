package codex

import (
	"bufio"
	"bytes"
	"context"
	stdtls "crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	utlstls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// Native codex-cli 0.174.0 (reqwest + hyper + h2) HTTP/2 wire parameters
// measured directly against a local TLS+H2 probe server:
// Akamai H2 fingerprint: 2:0;4:2097152;5:16384;6:16384|5177345|0|m,s,a,p
const (
	codexH2DefaultInitialWindowSize = 2 * 1024 * 1024 // 2097152 (hyper DEFAULT_STREAM_WINDOW)
	codexH2DefaultConnWindowSize    = 5 * 1024 * 1024 // 5242880 (hyper DEFAULT_CONN_WINDOW)
	codexH2RFCInitialWindowSize     = 65535
	codexH2ConnWindowUpdate         = codexH2DefaultConnWindowSize - codexH2RFCInitialWindowSize // 5177345
	codexH2DefaultMaxFrameSize      = 16384
	codexH2MaxHeaderListSize        = 16384
	codexH2ReadMaxHeaderListSize    = 1 << 20 // defensive 1 MiB cap when decoding server responses
	codexH2WindowReplenishThreshold = 512 * 1024
	codexH2CloseWriteTimeout        = 250 * time.Millisecond
)

// defaultCodexH2HeaderOrder is used when no explicit HeaderOrder is supplied,
// matching native codex-tui's deterministic lowercase header layout instead of
// Go's randomized map iteration order.
var defaultCodexH2HeaderOrder = []string{
	"x-codex-beta-features",
	"x-codex-window-id",
	"x-codex-turn-metadata",
	"x-codex-turn-state",
	"x-codex-routing-hint",
	"x-client-request-id",
	"session-id",
	"thread-id",
	"chatgpt-account-id",
	"accept",
	"content-type",
	"content-encoding",
	"authorization",
	"originator",
	"user-agent",
	"accept-encoding",
	"content-length",
}

// RoundTripCodexH2 executes a single HTTP/2 request on an already-handshaken
// uTLS (or net.Conn) connection using native codex-cli (reqwest/hyper/h2)
// HTTP/2 SETTINGS, connection WINDOW_UPDATE, m,s,a,p pseudo-header order, and
// deterministic lowercase HPACK header order. Closing resp.Body gracefully
// sends GOAWAY and closes both tlsConn and rawConn (if provided).
func RoundTripCodexH2(
	req *http.Request,
	tlsConn net.Conn,
	rawConn net.Conn,
	headerOrder []string,
) (*http.Response, error) {
	if req == nil || req.URL == nil {
		closeCodexConns(tlsConn, rawConn)
		return nil, errors.New("codex h2: nil request or URL")
	}
	if tlsConn == nil {
		closeCodexConns(nil, rawConn)
		return nil, errors.New("codex h2: nil TLS connection")
	}

	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	c := newCodexH2SingleConn(tlsConn, rawConn)

	// Send client preface + native codex-cli SETTINGS + stream-0 WINDOW_UPDATE
	// + stream-1 HEADERS (with CONTINUATION if needed) in one flushed batch.
	hasBody := req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0
	if err := c.sendPrefaceAndHeaders(req, headerOrder, !hasBody); err != nil {
		c.shutdown(true)
		return nil, err
	}

	// Start concurrent frame reader so server SETTINGS / WINDOW_UPDATE / PING /
	// HEADERS / DATA frames are processed while large POST bodies stream.
	go c.readLoop(req)

	// Start concurrent request body writer if needed.
	if hasBody {
		go c.writeBodyLoop(ctx, req.Body)
	}

	// Watch caller context cancellation until either response headers arrive or
	// body is closed.
	stopCancel := context.AfterFunc(ctx, func() {
		c.failAll(ctx.Err())
		c.shutdown(true)
	})

	select {
	case resp := <-c.respCh:
		// Keep cancel watcher active while caller streams resp.Body; closing
		// resp.Body deregisters it.
		resp.Body = &codexH2Body{
			conn:       c,
			stopCancel: stopCancel,
		}
		return resp, nil
	case err := <-c.respErrCh:
		stopCancel()
		c.shutdown(true)
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	case <-ctx.Done():
		stopCancel()
		c.shutdown(true)
		return nil, ctx.Err()
	}
}

type codexH2SingleConn struct {
	tlsConn net.Conn
	rawConn net.Conn

	writeMu sync.Mutex
	bw      *bufio.Writer
	fr      *http2.Framer

	// Outbound H2 flow control (protected by flowMu).
	flowMu          sync.Mutex
	flowCond        *sync.Cond
	peerMaxFrame    uint32
	peerInitWin     int64
	connSendWin     int64
	streamSendWin   int64
	closed          bool
	streamEndedRecv bool
	streamEndedSend bool

	// Inbound response delivery.
	respOnce  sync.Once
	respCh    chan *http.Response
	respErrCh chan error

	// Inbound body chunk queue + receive flow control (protected by bodyMu).
	bodyMu         sync.Mutex
	bodyCond       *sync.Cond
	bodyChunks     [][]byte
	bodyErr        error
	bodyClosed     bool
	connRecvUnack  uint32
	strmRecvUnack  uint32
	respTrailers   http.Header

	shutdownOnce sync.Once
}

func newCodexH2SingleConn(tlsConn, rawConn net.Conn) *codexH2SingleConn {
	bw := bufio.NewWriterSize(tlsConn, 32*1024)
	fr := http2.NewFramer(bw, tlsConn)
	fr.SetMaxReadFrameSize(codexH2DefaultMaxFrameSize)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	fr.MaxHeaderListSize = codexH2ReadMaxHeaderListSize

	c := &codexH2SingleConn{
		tlsConn:       tlsConn,
		rawConn:       rawConn,
		bw:            bw,
		fr:            fr,
		peerMaxFrame:  codexH2DefaultMaxFrameSize,
		peerInitWin:   codexH2RFCInitialWindowSize,
		connSendWin:   codexH2RFCInitialWindowSize,
		streamSendWin: codexH2RFCInitialWindowSize,
		respCh:        make(chan *http.Response, 1),
		respErrCh:     make(chan error, 1),
	}
	c.flowCond = sync.NewCond(&c.flowMu)
	c.bodyCond = sync.NewCond(&c.bodyMu)
	return c
}

func (c *codexH2SingleConn) sendPrefaceAndHeaders(req *http.Request, headerOrder []string, endStream bool) error {
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	scheme := req.URL.Scheme
	if scheme == "" {
		scheme = "https"
	}
	authority := req.Host
	if authority == "" {
		authority = req.URL.Host
	}
	path := req.URL.RequestURI()
	if path == "" {
		path = "/"
	}

	// Native reqwest/hyper/h2 pseudo-header order: m,s,a,p.
	for _, hf := range []hpack.HeaderField{
		{Name: ":method", Value: method},
		{Name: ":scheme", Value: scheme},
		{Name: ":authority", Value: authority},
		{Name: ":path", Value: path},
	} {
		if err := henc.WriteField(hf); err != nil {
			return fmt.Errorf("codex h2: encode pseudo-header %s: %w", hf.Name, err)
		}
	}

	fields := buildOrderedCodexH2Headers(req, headerOrder)
	for _, hf := range fields {
		if err := henc.WriteField(hf); err != nil {
			return fmt.Errorf("codex h2: encode header %s: %w", hf.Name, err)
		}
	}

	headerBlock := hbuf.Bytes()

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if _, err := c.bw.WriteString(http2.ClientPreface); err != nil {
		return fmt.Errorf("codex h2: write preface: %w", err)
	}
	if err := c.fr.WriteSettings(
		http2.Setting{ID: http2.SettingEnablePush, Val: 0},
		http2.Setting{ID: http2.SettingInitialWindowSize, Val: codexH2DefaultInitialWindowSize},
		http2.Setting{ID: http2.SettingMaxFrameSize, Val: codexH2DefaultMaxFrameSize},
		http2.Setting{ID: http2.SettingMaxHeaderListSize, Val: codexH2MaxHeaderListSize},
	); err != nil {
		return fmt.Errorf("codex h2: write settings: %w", err)
	}
	if err := c.fr.WriteWindowUpdate(0, codexH2ConnWindowUpdate); err != nil {
		return fmt.Errorf("codex h2: write conn window update: %w", err)
	}

	maxFrag := codexH2DefaultMaxFrameSize
	first := true
	for len(headerBlock) > 0 || first {
		n := len(headerBlock)
		if n > maxFrag {
			n = maxFrag
		}
		chunk := headerBlock[:n]
		headerBlock = headerBlock[n:]
		endHeaders := len(headerBlock) == 0
		if first {
			if err := c.fr.WriteHeaders(http2.HeadersFrameParam{
				StreamID:      1,
				BlockFragment: chunk,
				EndStream:     endStream,
				EndHeaders:    endHeaders,
			}); err != nil {
				return fmt.Errorf("codex h2: write headers: %w", err)
			}
			first = false
		} else {
			if err := c.fr.WriteContinuation(1, endHeaders, chunk); err != nil {
				return fmt.Errorf("codex h2: write continuation: %w", err)
			}
		}
	}
	if endStream {
		c.flowMu.Lock()
		c.streamEndedSend = true
		c.flowMu.Unlock()
	}
	if err := c.bw.Flush(); err != nil {
		return fmt.Errorf("codex h2: flush request headers: %w", err)
	}
	return nil
}

func buildOrderedCodexH2Headers(req *http.Request, headerOrder []string) []hpack.HeaderField {
	byLower := make(map[string][]string, len(req.Header)+2)
	for rawName, vals := range req.Header {
		lower := strings.ToLower(strings.TrimSpace(rawName))
		if lower == "" || isForbiddenH2Header(lower, vals) {
			continue
		}
		if lower == "user-agent" {
			// Never synthesize Go-http-client/2.0; omit User-Agent when explicitly empty.
			var nonEmpty []string
			for _, v := range vals {
				if v != "" {
					nonEmpty = append(nonEmpty, v)
				}
			}
			if len(nonEmpty) == 0 {
				continue
			}
			byLower[lower] = append(byLower[lower], nonEmpty...)
			continue
		}
		byLower[lower] = append(byLower[lower], vals...)
	}

	if _, hasCL := byLower["content-length"]; !hasCL {
		if req.ContentLength > 0 {
			byLower["content-length"] = []string{strconv.FormatInt(req.ContentLength, 10)}
		} else if req.ContentLength == 0 && (req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch) {
			byLower["content-length"] = []string{"0"}
		}
	}

	order := headerOrder
	if len(order) == 0 {
		order = defaultCodexH2HeaderOrder
	}

	emitted := make(map[string]struct{}, len(byLower))
	fields := make([]hpack.HeaderField, 0, len(byLower)+2)
	appendName := func(lower string) {
		if _, done := emitted[lower]; done {
			return
		}
		vals, ok := byLower[lower]
		if !ok {
			return
		}
		emitted[lower] = struct{}{}
		sensitive := lower == "authorization" || lower == "cookie" || lower == "proxy-authorization"
		for _, v := range vals {
			fields = append(fields, hpack.HeaderField{
				Name:      lower,
				Value:     v,
				Sensitive: sensitive,
			})
		}
	}

	for _, name := range order {
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower != "" {
			appendName(lower)
		}
	}

	var rest []string
	for lower := range byLower {
		if _, done := emitted[lower]; !done {
			rest = append(rest, lower)
		}
	}
	sort.Strings(rest)
	for _, lower := range rest {
		appendName(lower)
	}
	return fields
}

func isForbiddenH2Header(lower string, vals []string) bool {
	switch lower {
	case "host", "connection", "proxy-connection", "keep-alive", "transfer-encoding", "upgrade":
		return true
	case "te":
		for _, v := range vals {
			if !strings.EqualFold(strings.TrimSpace(v), "trailers") {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (c *codexH2SingleConn) writeBodyLoop(ctx context.Context, body io.ReadCloser) {
	defer func() { _ = body.Close() }()

	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		data := buf[:n]
		for len(data) > 0 {
			chunkLen, ok := c.reserveSendWindow(ctx, len(data))
			if !ok {
				return
			}
			chunk := data[:chunkLen]
			data = data[chunkLen:]
			endStream := len(data) == 0 && errors.Is(readErr, io.EOF)
			if err := c.writeDataFrame(chunk, endStream); err != nil {
				c.failAll(err)
				c.shutdown(true)
				return
			}
			if endStream {
				return
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if err := c.writeDataFrame(nil, true); err != nil {
					c.failAll(err)
					c.shutdown(true)
				}
				return
			}
			c.failAll(fmt.Errorf("codex h2: read request body: %w", readErr))
			c.shutdown(true)
			return
		}
	}
}

func (c *codexH2SingleConn) reserveSendWindow(ctx context.Context, want int) (int, bool) {
	c.flowMu.Lock()
	defer c.flowMu.Unlock()

	for {
		if c.closed || ctx.Err() != nil {
			return 0, false
		}
		avail := c.connSendWin
		if c.streamSendWin < avail {
			avail = c.streamSendWin
		}
		if avail > 0 {
			take := int64(want)
			if take > avail {
				take = avail
			}
			if maxF := int64(c.peerMaxFrame); take > maxF {
				take = maxF
			}
			c.connSendWin -= take
			c.streamSendWin -= take
			return int(take), true
		}
		c.flowCond.Wait()
	}
}

func (c *codexH2SingleConn) writeDataFrame(data []byte, endStream bool) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.fr.WriteData(1, endStream, data); err != nil {
		return fmt.Errorf("codex h2: write data: %w", err)
	}
	if err := c.bw.Flush(); err != nil {
		return fmt.Errorf("codex h2: flush data: %w", err)
	}
	if endStream {
		c.flowMu.Lock()
		c.streamEndedSend = true
		c.flowMu.Unlock()
	}
	return nil
}

func (c *codexH2SingleConn) readLoop(req *http.Request) {
	var respDelivered bool
	for {
		f, err := c.fr.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) && respDelivered {
				c.finishBody(io.ErrUnexpectedEOF)
			} else {
				c.failAll(err)
			}
			return
		}

		switch ff := f.(type) {
		case *http2.SettingsFrame:
			if !ff.IsAck() {
				c.applyPeerSettings(ff)
				c.writeMu.Lock()
				_ = c.fr.WriteSettingsAck()
				_ = c.bw.Flush()
				c.writeMu.Unlock()
			}
		case *http2.WindowUpdateFrame:
			c.flowMu.Lock()
			if ff.StreamID == 0 {
				c.connSendWin += int64(ff.Increment)
			} else if ff.StreamID == 1 {
				c.streamSendWin += int64(ff.Increment)
			}
			c.flowCond.Broadcast()
			c.flowMu.Unlock()
		case *http2.PingFrame:
			if !ff.IsAck() {
				c.writeMu.Lock()
				_ = c.fr.WritePing(true, ff.Data)
				_ = c.bw.Flush()
				c.writeMu.Unlock()
			}
		case *http2.GoAwayFrame:
			if ff.LastStreamID < 1 {
				c.failAll(fmt.Errorf("codex h2: server GOAWAY (%v)", ff.ErrCode))
				return
			}
		case *http2.RSTStreamFrame:
			if ff.StreamID == 1 {
				c.failAll(fmt.Errorf("codex h2: stream reset (%v)", ff.ErrCode))
				return
			}
		case *http2.MetaHeadersFrame:
			if ff.StreamID != 1 {
				continue
			}
			if !respDelivered {
				resp, statusCode, errParse := parseCodexH2ResponseHeaders(req, ff, c.tlsConn)
				if errParse != nil {
					c.failAll(errParse)
					return
				}
				// Ignore 1xx informational headers (100 Continue, 103 Early Hints).
				if statusCode >= 100 && statusCode <= 199 {
					continue
				}
				respDelivered = true
				c.bodyMu.Lock()
				c.respTrailers = resp.Trailer
				c.bodyMu.Unlock()
				if ff.StreamEnded() {
					c.markStreamRecvEnded()
					c.finishBody(io.EOF)
				}
				c.deliverResponse(resp)
				if ff.StreamEnded() {
					return
				}
			} else {
				// Trailing HEADERS frame.
				c.bodyMu.Lock()
				if c.respTrailers != nil {
					for _, hf := range ff.RegularFields() {
						c.respTrailers.Add(textproto.CanonicalMIMEHeaderKey(hf.Name), hf.Value)
					}
				}
				c.bodyMu.Unlock()
				if ff.StreamEnded() {
					c.markStreamRecvEnded()
					c.finishBody(io.EOF)
					return
				}
			}
		case *http2.DataFrame:
			if ff.StreamID != 1 {
				continue
			}
			payload := ff.Data()
			flowConsumed := ff.Length // RFC 7540 §6.9.1: includes padding
			if len(payload) > 0 {
				copied := make([]byte, len(payload))
				copy(copied, payload)
				c.pushBodyChunk(copied, flowConsumed)
			} else if flowConsumed > 0 {
				c.ackFlowWindow(flowConsumed)
			}
			if ff.StreamEnded() {
				c.markStreamRecvEnded()
				c.finishBody(io.EOF)
				return
			}
		}
	}
}

func (c *codexH2SingleConn) applyPeerSettings(sf *http2.SettingsFrame) {
	c.flowMu.Lock()
	defer c.flowMu.Unlock()
	_ = sf.ForeachSetting(func(s http2.Setting) error {
		switch s.ID {
		case http2.SettingInitialWindowSize:
			delta := int64(s.Val) - c.peerInitWin
			c.peerInitWin = int64(s.Val)
			c.streamSendWin += delta
		case http2.SettingMaxFrameSize:
			if s.Val >= codexH2DefaultMaxFrameSize && s.Val <= 16777215 {
				c.peerMaxFrame = s.Val
			}
		}
		return nil
	})
	c.flowCond.Broadcast()
}

func parseCodexH2ResponseHeaders(req *http.Request, f *http2.MetaHeadersFrame, tlsConn net.Conn) (*http.Response, int, error) {
	statusStr := f.PseudoValue("status")
	statusCode, err := strconv.Atoi(statusStr)
	if err != nil || statusCode < 100 || statusCode > 999 {
		return nil, 0, fmt.Errorf("codex h2: invalid response :status %q", statusStr)
	}
	headers := make(http.Header, len(f.Fields))
	for _, hf := range f.RegularFields() {
		headers.Add(textproto.CanonicalMIMEHeaderKey(hf.Name), hf.Value)
	}
	contentLength := int64(-1)
	if clStr := headers.Get("Content-Length"); clStr != "" {
		if parsed, errCL := strconv.ParseInt(strings.TrimSpace(clStr), 10, 64); errCL == nil && parsed >= 0 {
			contentLength = parsed
		}
	}
	resp := &http.Response{
		Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		StatusCode:    statusCode,
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		ProtoMinor:    0,
		Header:        headers,
		Trailer:       make(http.Header),
		ContentLength: contentLength,
		Request:       req,
		TLS:           extractStdTLSState(tlsConn),
	}
	return resp, statusCode, nil
}

func extractStdTLSState(conn net.Conn) *stdtls.ConnectionState {
	switch tc := conn.(type) {
	case *utlstls.UConn:
		st := tc.ConnectionState()
		return &stdtls.ConnectionState{
			Version:            st.Version,
			HandshakeComplete:  st.HandshakeComplete,
			DidResume:          st.DidResume,
			CipherSuite:        st.CipherSuite,
			NegotiatedProtocol: st.NegotiatedProtocol,
			ServerName:         st.ServerName,
		}
	case *stdtls.Conn:
		st := tc.ConnectionState()
		return &st
	default:
		return nil
	}
}

func (c *codexH2SingleConn) deliverResponse(resp *http.Response) {
	c.respOnce.Do(func() {
		c.respCh <- resp
	})
}

func (c *codexH2SingleConn) failAll(err error) {
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	c.respOnce.Do(func() {
		c.respErrCh <- err
	})
	c.finishBody(err)
}

func (c *codexH2SingleConn) markStreamRecvEnded() {
	c.flowMu.Lock()
	c.streamEndedRecv = true
	c.flowMu.Unlock()
}

func (c *codexH2SingleConn) pushBodyChunk(chunk []byte, flowBytes uint32) {
	c.bodyMu.Lock()
	if c.bodyClosed {
		c.bodyMu.Unlock()
		return
	}
	c.bodyChunks = append(c.bodyChunks, chunk)
	c.connRecvUnack += flowBytes
	c.strmRecvUnack += flowBytes
	shouldAckConn := c.connRecvUnack >= codexH2WindowReplenishThreshold
	shouldAckStrm := c.strmRecvUnack >= codexH2WindowReplenishThreshold
	var connInc, strmInc uint32
	if shouldAckConn {
		connInc = c.connRecvUnack
		c.connRecvUnack = 0
	}
	if shouldAckStrm {
		strmInc = c.strmRecvUnack
		c.strmRecvUnack = 0
	}
	c.bodyCond.Signal()
	c.bodyMu.Unlock()

	if connInc > 0 || strmInc > 0 {
		c.sendWindowUpdates(connInc, strmInc)
	}
}

func (c *codexH2SingleConn) ackFlowWindow(flowBytes uint32) {
	c.bodyMu.Lock()
	c.connRecvUnack += flowBytes
	c.strmRecvUnack += flowBytes
	var connInc, strmInc uint32
	if c.connRecvUnack >= codexH2WindowReplenishThreshold {
		connInc = c.connRecvUnack
		c.connRecvUnack = 0
	}
	if c.strmRecvUnack >= codexH2WindowReplenishThreshold {
		strmInc = c.strmRecvUnack
		c.strmRecvUnack = 0
	}
	c.bodyMu.Unlock()

	if connInc > 0 || strmInc > 0 {
		c.sendWindowUpdates(connInc, strmInc)
	}
}

func (c *codexH2SingleConn) sendWindowUpdates(connInc, strmInc uint32) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if connInc > 0 {
		_ = c.fr.WriteWindowUpdate(0, connInc)
	}
	if strmInc > 0 {
		_ = c.fr.WriteWindowUpdate(1, strmInc)
	}
	_ = c.bw.Flush()
}

func (c *codexH2SingleConn) finishBody(err error) {
	c.bodyMu.Lock()
	if c.bodyErr == nil {
		c.bodyErr = err
	}
	c.bodyCond.Broadcast()
	c.bodyMu.Unlock()
}

func (c *codexH2SingleConn) shutdown(cancelStream bool) {
	c.shutdownOnce.Do(func() {
		c.flowMu.Lock()
		c.closed = true
		sendRST := cancelStream && !c.streamEndedRecv
		c.flowCond.Broadcast()
		c.flowMu.Unlock()

		c.bodyMu.Lock()
		c.bodyClosed = true
		if c.bodyErr == nil {
			c.bodyErr = net.ErrClosed
		}
		c.bodyChunks = nil
		c.bodyCond.Broadcast()
		c.bodyMu.Unlock()

		// Bound any in-flight writer BEFORE acquiring writeMu so an early
		// server response or full TCP send buffer can never deadlock shutdown.
		_ = c.tlsConn.SetWriteDeadline(time.Now().Add(codexH2CloseWriteTimeout))

		// Best-effort graceful RST_STREAM + GOAWAY bounded by a short deadline
		// so a hung peer can never stall connection teardown.
		c.writeMu.Lock()
		if sendRST {
			_ = c.fr.WriteRSTStream(1, http2.ErrCodeCancel)
		}
		_ = c.fr.WriteGoAway(0, http2.ErrCodeNo, nil)
		_ = c.bw.Flush()
		c.writeMu.Unlock()

		closeCodexConns(c.tlsConn, c.rawConn)
	})
}

func closeCodexConns(tlsConn, rawConn net.Conn) {
	if tlsConn != nil {
		_ = tlsConn.SetDeadline(time.Now().Add(codexH2CloseWriteTimeout))
		_ = tlsConn.Close()
	}
	if rawConn != nil && rawConn != tlsConn {
		_ = rawConn.Close()
	}
}

type codexH2Body struct {
	conn       *codexH2SingleConn
	stopCancel func() bool
	closeOnce  sync.Once
	cur        []byte
}

func (b *codexH2Body) Read(p []byte) (int, error) {
	if len(b.cur) > 0 {
		n := copy(p, b.cur)
		b.cur = b.cur[n:]
		return n, nil
	}
	c := b.conn
	c.bodyMu.Lock()
	for len(c.bodyChunks) == 0 && c.bodyErr == nil && !c.bodyClosed {
		c.bodyCond.Wait()
	}
	if len(c.bodyChunks) > 0 {
		chunk := c.bodyChunks[0]
		c.bodyChunks[0] = nil
		c.bodyChunks = c.bodyChunks[1:]
		c.bodyMu.Unlock()
		n := copy(p, chunk)
		if n < len(chunk) {
			b.cur = chunk[n:]
		}
		return n, nil
	}
	err := c.bodyErr
	if err == nil {
		err = io.EOF
	}
	c.bodyMu.Unlock()
	return 0, err
}

func (b *codexH2Body) Close() error {
	b.closeOnce.Do(func() {
		if b.stopCancel != nil {
			b.stopCancel()
		}
		b.conn.shutdown(false)
	})
	return nil
}
