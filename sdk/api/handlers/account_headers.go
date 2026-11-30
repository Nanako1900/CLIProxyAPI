package handlers

import (
	"net/http"
	"strings"
	"sync"

	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	// CPAAccountIDHeader carries the stable non-PII index of the upstream auth
	// credential that served the response.
	CPAAccountIDHeader = "X-CPA-Account-Id"
	// CPAAccountSwitchedHeader reports "1" when CPA switched away from the
	// previously bound or initially attempted credential, or "0" otherwise.
	CPAAccountSwitchedHeader = "X-CPA-Account-Switched"
	// CPASwitchReasonHeader carries the standardized reason when CPAAccountSwitchedHeader is "1".
	CPASwitchReasonHeader = "X-CPA-Switch-Reason"
)

// ExposeAccountHeadersEnabled reports whether CPA should emit account routing
// headers on downstream inference responses. Default is false.
func ExposeAccountHeadersEnabled(cfg *config.SDKConfig) bool {
	return cfg != nil && cfg.ExposeAccountHeaders
}

// accountHeaderCapture records credential selections and session-affinity switches
// across retries for a single downstream inference request.
type accountHeaderCapture struct {
	mu             sync.Mutex
	firstAuthIndex string
	lastAuthIndex  string
	switched       bool
	switchReason   string
}

func (c *accountHeaderCapture) attach(meta map[string]any) {
	if c == nil || meta == nil {
		return
	}
	prevIndexCB, _ := meta[coreexecutor.SelectedAuthIndexCallbackMetadataKey].(func(string))
	meta[coreexecutor.SelectedAuthIndexCallbackMetadataKey] = func(authIndex string) {
		c.recordAuthIndex(authIndex)
		if prevIndexCB != nil {
			prevIndexCB(authIndex)
		}
	}
	prevSwitchCB, _ := meta[coreexecutor.AccountSwitchCallbackMetadataKey].(func(bool, string))
	meta[coreexecutor.AccountSwitchCallbackMetadataKey] = func(switched bool, reason string) {
		c.recordSwitch(switched, reason)
		if prevSwitchCB != nil {
			prevSwitchCB(switched, reason)
		}
	}
}

func (c *accountHeaderCapture) recordAuthIndex(authIndex string) {
	trimmed := strings.TrimSpace(authIndex)
	if trimmed == "" {
		return
	}
	c.mu.Lock()
	if c.firstAuthIndex == "" {
		c.firstAuthIndex = trimmed
	}
	c.lastAuthIndex = trimmed
	c.mu.Unlock()
}

func (c *accountHeaderCapture) recordSwitch(switched bool, reason string) {
	if !switched {
		return
	}
	trimmedReason := strings.TrimSpace(reason)
	c.mu.Lock()
	c.switched = true
	if trimmedReason != "" {
		c.switchReason = trimmedReason
	}
	c.mu.Unlock()
}

func (c *accountHeaderCapture) applyHeaders(dst http.Header) http.Header {
	if c == nil {
		return dst
	}
	c.mu.Lock()
	firstAuthIndex := c.firstAuthIndex
	lastAuthIndex := c.lastAuthIndex
	switched := c.switched
	switchReason := c.switchReason
	c.mu.Unlock()

	if lastAuthIndex == "" {
		return dst
	}
	if dst == nil {
		dst = make(http.Header, 3)
	}
	didSwitch := switched || (firstAuthIndex != "" && firstAuthIndex != lastAuthIndex)
	dst.Set(CPAAccountIDHeader, lastAuthIndex)
	if didSwitch {
		dst.Set(CPAAccountSwitchedHeader, "1")
		if switchReason == "" {
			switchReason = "failover"
		}
		dst.Set(CPASwitchReasonHeader, switchReason)
	} else {
		dst.Set(CPAAccountSwitchedHeader, "0")
		dst.Del(CPASwitchReasonHeader)
	}
	return dst
}
