package executor

import (
	"context"
	"strings"
)

type requestProxyContextKey struct{}
type failoverAttemptContextKey struct{}

// WithFailoverAttempt stamps the 0-based failover attempt index onto ctx
// (0 = initial credential attempt, >=1 = retry after a prior credential failed).
func WithFailoverAttempt(ctx context.Context, attempt int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if attempt < 0 {
		attempt = 0
	}
	return context.WithValue(ctx, failoverAttemptContextKey{}, attempt)
}

// FailoverAttempt returns the 0-based failover attempt index on ctx (0 when unset).
func FailoverAttempt(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	attempt, _ := ctx.Value(failoverAttemptContextKey{}).(int)
	if attempt < 0 {
		return 0
	}
	return attempt
}

// WithRequestProxyURL replaces the execution-scoped proxy override.
// An empty proxy clears any override inherited from the parent context.
func WithRequestProxyURL(ctx context.Context, proxyURL string) context.Context {
	proxyURL = strings.TrimSpace(proxyURL)
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestProxyContextKey{}, proxyURL)
}

// WithoutRequestProxyURL removes an execution-scoped proxy override.
// Credential refresh uses this so token exchange keeps the account or global proxy.
func WithoutRequestProxyURL(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithValue(ctx, requestProxyContextKey{}, "")
}

// RequestProxyURL returns the execution-scoped proxy override, or empty when unset.
func RequestProxyURL(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	proxyURL, _ := ctx.Value(requestProxyContextKey{}).(string)
	return strings.TrimSpace(proxyURL)
}
