package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type accountHeaderTestExecutor struct {
	provider string

	mu            sync.Mutex
	failAuthOnce  map[string]error
	spoofHeaders  bool
	upstreamExtra http.Header
}

func (e *accountHeaderTestExecutor) Identifier() string { return e.provider }

func (e *accountHeaderTestExecutor) nextErrorLocked(authID string) error {
	if e.failAuthOnce == nil {
		return nil
	}
	err := e.failAuthOnce[authID]
	if err != nil {
		delete(e.failAuthOnce, authID)
	}
	return err
}

func (e *accountHeaderTestExecutor) responseHeaders() http.Header {
	headers := make(http.Header)
	for k, vals := range e.upstreamExtra {
		headers[k] = append([]string(nil), vals...)
	}
	if e.spoofHeaders {
		headers.Set(CPAAccountIDHeader, "spoofed-account")
		headers.Set(CPAAccountSwitchedHeader, "1")
		headers.Set(CPASwitchReasonHeader, "spoofed-reason")
	}
	return headers
}

func (e *accountHeaderTestExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	err := e.nextErrorLocked(auth.ID)
	headers := e.responseHeaders()
	e.mu.Unlock()
	if err != nil {
		return coreexecutor.Response{}, err
	}
	return coreexecutor.Response{
		Payload: []byte(`{"id":"msg_1","type":"message","stop_reason":"end_turn"}`),
		Headers: headers,
	}, nil
}

func (e *accountHeaderTestExecutor) ExecuteStream(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	err := e.nextErrorLocked(auth.ID)
	headers := e.responseHeaders()
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{
		Headers: headers,
		Chunks:  chunks,
	}, nil
}

func (e *accountHeaderTestExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *accountHeaderTestExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (e *accountHeaderTestExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "not implemented", HTTPStatus: http.StatusNotImplemented}
}

func setupAccountHeaderTestManager(t *testing.T, selector coreauth.Selector, exec *accountHeaderTestExecutor, model string) (*coreauth.Manager, *coreauth.Auth, *coreauth.Auth) {
	t.Helper()
	manager := coreauth.NewManager(nil, selector, nil)
	manager.RegisterExecutor(exec)

	auth1 := &coreauth.Auth{
		ID:       "acct-header-auth-1-" + t.Name(),
		Provider: exec.provider,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": "a1@example.com"},
	}
	auth2 := &coreauth.Auth{
		ID:       "acct-header-auth-2-" + t.Name(),
		Provider: exec.provider,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": "a2@example.com"},
	}
	reg1, errReg1 := manager.Register(context.Background(), auth1)
	if errReg1 != nil {
		t.Fatalf("manager.Register(auth1): %v", errReg1)
	}
	reg2, errReg2 := manager.Register(context.Background(), auth2)
	if errReg2 != nil {
		t.Fatalf("manager.Register(auth2): %v", errReg2)
	}
	reg1.EnsureIndex()
	reg2.EnsureIndex()

	registry.GetGlobalRegistry().RegisterClient(reg1.ID, reg1.Provider, []*registry.ModelInfo{{ID: model}})
	registry.GetGlobalRegistry().RegisterClient(reg2.ID, reg2.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(reg1.ID)
		registry.GetGlobalRegistry().UnregisterClient(reg2.ID)
	})
	return manager, reg1, reg2
}

func drainStreamResponse(t *testing.T, dataChan <-chan []byte, errChan <-chan *interfaces.ErrorMessage) {
	t.Helper()
	for range dataChan {
	}
	for errMsg := range errChan {
		if errMsg != nil {
			t.Fatalf("unexpected stream error: %+v", errMsg)
		}
	}
}

func TestExposeAccountHeaders_DisabledByDefaultStripsSpoofedHeaders(t *testing.T) {
	model := "claude-sonnet-acct-hdr-disabled"
	exec := &accountHeaderTestExecutor{
		provider:      "claude",
		spoofHeaders:  true,
		upstreamExtra: http.Header{"X-Upstream-Custom": {"ok"}},
	}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, _, _ := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		PassthroughHeaders:   true,
		ExposeAccountHeaders: false,
	}, manager)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-disabled"}}`)
	_, respHeaders, errMsg := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager failed: %+v", errMsg)
	}
	if got := respHeaders.Get("X-Upstream-Custom"); got != "ok" {
		t.Fatalf("X-Upstream-Custom = %q, want %q", got, "ok")
	}
	for _, key := range []string{CPAAccountIDHeader, CPAAccountSwitchedHeader, CPASwitchReasonHeader} {
		if got := respHeaders.Get(key); got != "" {
			t.Fatalf("expected %s to be omitted when expose-account-headers is false, got %q", key, got)
		}
	}

	dataChan, streamHeaders, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", model, payload, "")
	drainStreamResponse(t, dataChan, errChan)
	for _, key := range []string{CPAAccountIDHeader, CPAAccountSwitchedHeader, CPASwitchReasonHeader} {
		if got := streamHeaders.Get(key); got != "" {
			t.Fatalf("expected stream %s to be omitted when expose-account-headers is false, got %q", key, got)
		}
	}
}

func TestExposeAccountHeaders_SessionAffinityHitAndRateLimitSwitch(t *testing.T) {
	model := "claude-sonnet-acct-hdr-sticky"
	exec := &accountHeaderTestExecutor{
		provider:      "claude",
		spoofHeaders:  true,
		upstreamExtra: http.Header{"X-Upstream-Secret": {"hidden"}},
	}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, auth1, auth2 := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		PassthroughHeaders:   false,
		ExposeAccountHeaders: true,
	}, manager)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-sticky-1"}}`)

	// Turn 1: initial binding to auth1 (or auth2 depending on map order).
	_, hdr1, err1 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err1 != nil {
		t.Fatalf("turn 1 failed: %+v", err1)
	}
	if got := hdr1.Get("X-Upstream-Secret"); got != "" {
		t.Fatalf("expected upstream header to stay filtered when passthrough-headers is false, got %q", got)
	}
	firstAccount := hdr1.Get(CPAAccountIDHeader)
	if firstAccount != auth1.Index && firstAccount != auth2.Index {
		t.Fatalf("turn 1 %s = %q, want %q or %q", CPAAccountIDHeader, firstAccount, auth1.Index, auth2.Index)
	}
	if got := hdr1.Get(CPAAccountSwitchedHeader); got != "0" {
		t.Fatalf("turn 1 %s = %q, want %q", CPAAccountSwitchedHeader, got, "0")
	}
	if got := hdr1.Get(CPASwitchReasonHeader); got != "" {
		t.Fatalf("turn 1 %s = %q, want empty", CPASwitchReasonHeader, got)
	}

	// Turn 2: sticky hit on the same account.
	_, hdr2, err2 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err2 != nil {
		t.Fatalf("turn 2 failed: %+v", err2)
	}
	if got := hdr2.Get(CPAAccountIDHeader); got != firstAccount {
		t.Fatalf("turn 2 %s = %q, want sticky %q", CPAAccountIDHeader, got, firstAccount)
	}
	if got := hdr2.Get(CPAAccountSwitchedHeader); got != "0" {
		t.Fatalf("turn 2 %s = %q, want %q", CPAAccountSwitchedHeader, got, "0")
	}

	// Put the currently bound account into 429 cooldown (e.g. triggered by another session) so Turn 3 must switch.
	boundAuth := auth1
	expectedNext := auth2
	if firstAccount == auth2.Index {
		boundAuth = auth2
		expectedNext = auth1
	}
	retryAfter := 5 * time.Minute
	manager.MarkResult(context.Background(), coreauth.Result{
		AuthID:     boundAuth.ID,
		Provider:   "claude",
		Model:      model,
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &coreauth.Error{Code: "rate_limit", Message: "rate limited", HTTPStatus: http.StatusTooManyRequests},
	})

	// Turn 3: switches to the other account and reports rate_limit.
	_, hdr3, err3 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err3 != nil {
		t.Fatalf("turn 3 failed: %+v", err3)
	}
	if got := hdr3.Get(CPAAccountIDHeader); got != expectedNext.Index {
		t.Fatalf("turn 3 %s = %q, want %q", CPAAccountIDHeader, got, expectedNext.Index)
	}
	if got := hdr3.Get(CPAAccountSwitchedHeader); got != "1" {
		t.Fatalf("turn 3 %s = %q, want %q", CPAAccountSwitchedHeader, got, "1")
	}
	if got := hdr3.Get(CPASwitchReasonHeader); got != "rate_limit" {
		t.Fatalf("turn 3 %s = %q, want %q", CPASwitchReasonHeader, got, "rate_limit")
	}

	// Turn 4 (streaming): stays bound to the new account with switched=0.
	dataChan, hdr4, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", model, payload, "")
	drainStreamResponse(t, dataChan, errChan)
	if got := hdr4.Get(CPAAccountIDHeader); got != expectedNext.Index {
		t.Fatalf("turn 4 %s = %q, want %q", CPAAccountIDHeader, got, expectedNext.Index)
	}
	if got := hdr4.Get(CPAAccountSwitchedHeader); got != "0" {
		t.Fatalf("turn 4 %s = %q, want %q", CPAAccountSwitchedHeader, got, "0")
	}
	if got := hdr4.Get(CPASwitchReasonHeader); got != "" {
		t.Fatalf("turn 4 %s = %q, want empty", CPASwitchReasonHeader, got)
	}
}

func TestExposeAccountHeaders_DisabledBoundAuthReportsAccountDisabled(t *testing.T) {
	model := "claude-sonnet-acct-hdr-disabled-bound"
	exec := &accountHeaderTestExecutor{provider: "claude"}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, auth1, auth2 := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		ExposeAccountHeaders: true,
	}, manager)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-disable-1"}}`)
	_, hdr1, err1 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err1 != nil {
		t.Fatalf("turn 1 failed: %+v", err1)
	}
	boundAuth := auth1
	expectedNext := auth2
	if hdr1.Get(CPAAccountIDHeader) == auth2.Index {
		boundAuth = auth2
		expectedNext = auth1
	}

	disabled := boundAuth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	if _, errUpd := manager.Update(context.Background(), disabled); errUpd != nil {
		t.Fatalf("manager.Update(disabled): %v", errUpd)
	}

	dataChan, hdr2, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", model, payload, "")
	drainStreamResponse(t, dataChan, errChan)
	if got := hdr2.Get(CPAAccountIDHeader); got != expectedNext.Index {
		t.Fatalf("turn 2 %s = %q, want %q", CPAAccountIDHeader, got, expectedNext.Index)
	}
	if got := hdr2.Get(CPAAccountSwitchedHeader); got != "1" {
		t.Fatalf("turn 2 %s = %q, want %q", CPAAccountSwitchedHeader, got, "1")
	}
	if got := hdr2.Get(CPASwitchReasonHeader); got != "account_disabled" {
		t.Fatalf("turn 2 %s = %q, want %q", CPASwitchReasonHeader, got, "account_disabled")
	}
}

func TestExposeAccountHeaders_InRequestFailoverSetsSwitchedHeaders(t *testing.T) {
	model := "claude-sonnet-acct-hdr-failover"
	exec := &accountHeaderTestExecutor{
		provider:     "claude",
		spoofHeaders: true,
		failAuthOnce: map[string]error{},
	}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, auth1, auth2 := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		PassthroughHeaders:   true,
		ExposeAccountHeaders: true,
	}, manager)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-failover-1"}}`)
	_, hdr1, err1 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err1 != nil {
		t.Fatalf("turn 1 failed: %+v", err1)
	}
	boundAuth := auth1
	expectedNext := auth2
	if hdr1.Get(CPAAccountIDHeader) == auth2.Index {
		boundAuth = auth2
		expectedNext = auth1
	}

	// Inject a 529 overloaded error on the bound account so the next request fails over mid-request.
	exec.mu.Lock()
	exec.failAuthOnce[boundAuth.ID] = &coreauth.Error{
		Code:       "overloaded",
		Message:    "overloaded",
		Retryable:  true,
		HTTPStatus: 529,
	}
	exec.mu.Unlock()

	_, hdr2, err2 := handler.ExecuteWithAuthManager(context.Background(), "claude", model, payload, "")
	if err2 != nil {
		t.Fatalf("turn 2 failover failed: %+v", err2)
	}
	if got := hdr2.Get(CPAAccountIDHeader); got != expectedNext.Index {
		t.Fatalf("turn 2 %s = %q, want %q", CPAAccountIDHeader, got, expectedNext.Index)
	}
	if got := hdr2.Get(CPAAccountSwitchedHeader); got != "1" {
		t.Fatalf("turn 2 %s = %q, want %q", CPAAccountSwitchedHeader, got, "1")
	}
	if got := hdr2.Get(CPASwitchReasonHeader); got == "" || got == "spoofed-reason" {
		t.Fatalf("turn 2 %s = %q, want valid non-spoofed switch reason", CPASwitchReasonHeader, got)
	}
}

func TestExposeAccountHeaders_InRequestFailoverStreamSetsSwitchedHeaders(t *testing.T) {
	model := "claude-sonnet-acct-hdr-stream-failover"
	exec := &accountHeaderTestExecutor{
		provider:     "claude",
		spoofHeaders: true,
		failAuthOnce: map[string]error{},
	}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, auth1, auth2 := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		PassthroughHeaders:   true,
		ExposeAccountHeaders: true,
	}, manager)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-stream-failover-1"}}`)
	dataChan1, hdr1, errChan1 := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", model, payload, "")
	drainStreamResponse(t, dataChan1, errChan1)

	boundAuth := auth1
	expectedNext := auth2
	if hdr1.Get(CPAAccountIDHeader) == auth2.Index {
		boundAuth = auth2
		expectedNext = auth1
	}

	// Inject a 429 rate-limit error on the bound account so the streaming request fails over mid-request.
	exec.mu.Lock()
	exec.failAuthOnce[boundAuth.ID] = &coreauth.Error{
		Code:       "rate_limit",
		Message:    "rate limited",
		Retryable:  true,
		HTTPStatus: http.StatusTooManyRequests,
	}
	exec.mu.Unlock()

	dataChan2, hdr2, errChan2 := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", model, payload, "")
	drainStreamResponse(t, dataChan2, errChan2)
	if got := hdr2.Get(CPAAccountIDHeader); got != expectedNext.Index {
		t.Fatalf("turn 2 stream %s = %q, want %q", CPAAccountIDHeader, got, expectedNext.Index)
	}
	if got := hdr2.Get(CPAAccountSwitchedHeader); got != "1" {
		t.Fatalf("turn 2 stream %s = %q, want %q", CPAAccountSwitchedHeader, got, "1")
	}
	if got := hdr2.Get(CPASwitchReasonHeader); got == "" || got == "spoofed-reason" {
		t.Fatalf("turn 2 stream %s = %q, want valid non-spoofed switch reason", CPASwitchReasonHeader, got)
	}
}

func TestExposeAccountHeaders_PreservesCPATraceIDCallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	model := "claude-sonnet-acct-hdr-trace"
	exec := &accountHeaderTestExecutor{provider: "claude"}
	selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager, auth1, auth2 := setupAccountHeaderTestManager(t, selector, exec, model)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		ExposeAccountHeaders: true,
	}, manager)

	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	logging.SetGinRequestID(ginCtx, "req12345")
	ctx := context.WithValue(context.Background(), "gin", ginCtx)

	payload := []byte(`{"model":"` + model + `","metadata":{"user_id":"user_1_account_a_session_sess-trace-1"}}`)
	_, hdr, errMsg := handler.ExecuteWithAuthManager(ctx, "claude", model, payload, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager failed: %+v", errMsg)
	}
	gotAccount := hdr.Get(CPAAccountIDHeader)
	if gotAccount != auth1.Index && gotAccount != auth2.Index {
		t.Fatalf("%s = %q, want %q or %q", CPAAccountIDHeader, gotAccount, auth1.Index, auth2.Index)
	}
	traceID := logging.GetGinCPATraceID(ginCtx)
	if traceID == "" {
		t.Fatal("expected CPA trace ID callback to still run when expose-account-headers is enabled")
	}
}
