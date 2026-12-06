package helps

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	codexScopedTimestampCacheCap = 8192
	codexTurnStateOwnerCacheCap  = 4096
)

var (
	codexScopedUUIDTimestamps = internalcache.NewBoundedLRU[string, int64](codexScopedTimestampCacheCap, nil)
	codexScopedUUIDOutputs    = internalcache.NewBoundedLRU[string, struct{}](codexScopedTimestampCacheCap*2, nil)
	codexTurnStateOwners      = internalcache.NewBoundedLRU[string, string](codexTurnStateOwnerCacheCap, nil)
)

// NewCodexUUIDv7 generates a fresh RFC 9562 time-ordered UUIDv7 matching
// native Codex CLI's identifier format.
func NewCodexUUIDv7() string {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	u, _ := uuid.FromBytes(b[:])
	return u.String()
}

// ScopeCodexUUIDForAuth deterministically scopes a Codex session/thread/cache
// identifier to a specific credential (authID) in UUIDv7 format.
// Same (authID, rawID) always yields the same UUIDv7 (preserving prompt cache
// hits on that account), while distinct accounts receive cryptographically
// unlinkable UUIDv7s on rotation or failover. When authID is empty, rawID is
// returned unchanged.
func ScopeCodexUUIDForAuth(authID, rawID string) string {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return ""
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return rawID
	}
	// Idempotent per authID: if rawID is already a scoped output for this authID,
	// return it untouched so repeated header/body passes never double-hash.
	if _, alreadyScoped := codexScopedUUIDOutputs.Get(authID + "\x00" + rawID); alreadyScoped {
		return rawID
	}

	sum := sha256.Sum256([]byte(rawID + "\x00" + authID + "\x00codex-scope-v1"))
	var b [16]byte

	if parsed, err := uuid.Parse(rawID); err == nil && parsed.Version() == 7 {
		// Preserve realistic coarse timestamp bucket from incoming UUIDv7 while
		// perturbing the low 16ms bits per authID so timestamps are not bit-equal
		// across accounts.
		copy(b[0:6], parsed[0:6])
		b[4] ^= sum[0]
		b[5] ^= sum[1]
		copy(b[6:16], sum[2:12])
	} else {
		cacheKey := authID + "\x00" + rawID
		ms := codexScopedUUIDTimestamps.GetOrAdd(cacheKey, func() int64 {
			return time.Now().UnixMilli()
		})
		ums := uint64(ms)
		b[0] = byte(ums >> 40)
		b[1] = byte(ums >> 32)
		b[2] = byte(ums >> 24)
		b[3] = byte(ums >> 16)
		b[4] = byte(ums >> 8)
		b[5] = byte(ums)
		copy(b[6:16], sum[0:10])
	}

	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	u, _ := uuid.FromBytes(b[:])
	scoped := u.String()
	codexScopedUUIDOutputs.GetOrAdd(authID+"\x00"+scoped, func() struct{} { return struct{}{} })
	return scoped
}

// ScopeCodexWindowIDForAuth scopes the UUID prefix of a Codex window ID
// ("<uuid>:<index>") to authID while preserving its window index suffix.
func ScopeCodexWindowIDForAuth(authID, windowID string) string {
	windowID = strings.TrimSpace(windowID)
	if windowID == "" || strings.TrimSpace(authID) == "" {
		return windowID
	}
	prefix, suffix, hasColon := strings.Cut(windowID, ":")
	scoped := ScopeCodexUUIDForAuth(authID, prefix)
	if hasColon {
		return scoped + ":" + suffix
	}
	return scoped
}

// ScopeCodexInstallationIDForAuth derives a stable per-account UUID for
// X-Codex-Turn-Metadata.installation_id so distinct OAuth accounts behind CPA
// never expose the same host machine installation_id.
func ScopeCodexInstallationIDForAuth(authID string) string {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(authID + "\x00codex-installation-v1"))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40 // UUIDv4 shape matching native Codex installation_id
	b[8] = (b[8] & 0x3f) | 0x80
	u, _ := uuid.FromBytes(b[:])
	return u.String()
}

// RecordCodexTurnStateOwner records which credential (authID) received an
// upstream X-Codex-Turn-State sticky routing token.
func RecordCodexTurnStateOwner(turnState, authID string) {
	turnState = strings.TrimSpace(turnState)
	authID = strings.TrimSpace(authID)
	if turnState == "" || authID == "" {
		return
	}
	codexTurnStateOwners.Delete(turnState)
	codexTurnStateOwners.GetOrAdd(turnState, func() string { return authID })
}

// IsCodexTurnStateAllowedForAuth reports whether turnState may be sent on a
// request authenticated as authID. It returns false on failover retries and
// whenever turnState was issued to a different credential.
func IsCodexTurnStateAllowedForAuth(ctx context.Context, turnState, authID string) bool {
	turnState = strings.TrimSpace(turnState)
	authID = strings.TrimSpace(authID)
	if turnState == "" {
		return false
	}
	if authID == "" {
		return true
	}
	if cliproxyexecutor.FailoverAttempt(ctx) > 0 {
		return false
	}
	if owner, ok := codexTurnStateOwners.Get(turnState); ok && owner != "" && owner != authID {
		return false
	}
	return true
}

// ScrubCodexCorrelationForAuth isolates per-account session/request/turn
// correlation headers and JSON body client_metadata for multi-account Codex
// OAuth pools. It is a no-op when auth is nil, has an empty ID, or is API-key.
func ScrubCodexCorrelationForAuth(ctx context.Context, headers http.Header, doc *ojson.Doc, auth *cliproxyauth.Auth, upstreamModel string) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	if auth.AuthKind() == cliproxyauth.AuthKindAPIKey || (auth.Attributes != nil && strings.TrimSpace(auth.Attributes["api_key"]) != "") {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	failoverAttempt := cliproxyexecutor.FailoverAttempt(ctx)

	if headers != nil {
		// 1. Strip X-Codex-Turn-State on cross-account failover or owner mismatch.
		if turnState := HeaderValueCaseInsensitive(headers, "X-Codex-Turn-State"); turnState != "" {
			if !IsCodexTurnStateAllowedForAuth(ctx, turnState, authID) {
				deleteHeaderFolded(headers, "X-Codex-Turn-State")
			}
		}

		// 2. Scope session / thread / window / conversation headers per account.
		for _, hName := range []string{"Session-Id", "session_id", "Thread-Id", "Conversation_id"} {
			if val := HeaderValueCaseInsensitive(headers, hName); val != "" {
				scoped := ScopeCodexUUIDForAuth(authID, val)
				replaceHeaderPreservingKey(headers, hName, scoped)
			}
		}
		if win := HeaderValueCaseInsensitive(headers, "X-Codex-Window-Id"); win != "" {
			replaceHeaderPreservingKey(headers, "X-Codex-Window-Id", ScopeCodexWindowIDForAuth(authID, win))
		}

		// 3. Scope X-Client-Request-Id per account, and rotate to a distinct UUIDv7
		// per failover attempt so Account A and Account B never share a request ID
		// while retries within the same attempt stay idempotent.
		if reqID := HeaderValueCaseInsensitive(headers, "X-Client-Request-Id"); reqID != "" {
			if failoverAttempt > 0 {
				failoverScope := fmt.Sprintf("%s#failover:%d", authID, failoverAttempt)
				replaceHeaderPreservingKey(headers, "X-Client-Request-Id", ScopeCodexUUIDForAuth(failoverScope, reqID))
			} else {
				replaceHeaderPreservingKey(headers, "X-Client-Request-Id", ScopeCodexUUIDForAuth(authID, reqID))
			}
		}

		// 4. Rewrite permanent installation_id and session/turn IDs inside X-Codex-Turn-Metadata.
		if meta := HeaderValueCaseInsensitive(headers, "X-Codex-Turn-Metadata"); meta != "" {
			if rewritten, ok := rewriteCodexTurnMetadataJSON(meta, authID, upstreamModel, failoverAttempt); ok {
				replaceHeaderPreservingKey(headers, "X-Codex-Turn-Metadata", rewritten)
			}
		}
	}

	// 5. Apply identical scoping to JSON body prompt_cache_key & client_metadata if present.
	if doc != nil {
		if pck := doc.Get("prompt_cache_key"); pck.Type == ojson.String && strings.TrimSpace(pck.String()) != "" {
			SetStringIfDifferentDoc(doc, "prompt_cache_key", ScopeCodexUUIDForAuth(authID, pck.String()))
		}
		cm := doc.Get("client_metadata")
		if cm.IsObject() {
			if win := cm.Get("x-codex-window-id"); win.Type == ojson.String && strings.TrimSpace(win.String()) != "" {
				_ = doc.Set("client_metadata.x-codex-window-id", ScopeCodexWindowIDForAuth(authID, win.String()))
			}
			if meta := cm.Get("x-codex-turn-metadata"); meta.Type == ojson.String && strings.TrimSpace(meta.String()) != "" {
				if rewritten, ok := rewriteCodexTurnMetadataJSON(meta.String(), authID, upstreamModel, failoverAttempt); ok {
					_ = doc.Set("client_metadata.x-codex-turn-metadata", rewritten)
				}
			}
		}
	}
}

func rewriteCodexTurnMetadataJSON(raw, authID, upstreamModel string, failoverAttempt int) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "{") || !ojson.Valid(raw) {
		return raw, false
	}
	md := ojson.NewDocString(raw)
	changed := false

	if v := md.Get("installation_id"); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
		if md.Set("installation_id", ScopeCodexInstallationIDForAuth(authID)) == nil {
			changed = true
		}
	}
	for _, field := range []string{"session_id", "thread_id", "context_window_id", "root_turn_id"} {
		if v := md.Get(field); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
			if md.Set(field, ScopeCodexUUIDForAuth(authID, v.String())) == nil {
				changed = true
			}
		}
	}
	if v := md.Get("turn_id"); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
		var nextTurnID string
		if failoverAttempt > 0 {
			failoverScope := fmt.Sprintf("%s#failover:%d", authID, failoverAttempt)
			nextTurnID = ScopeCodexUUIDForAuth(failoverScope, v.String())
		} else {
			nextTurnID = ScopeCodexUUIDForAuth(authID, v.String())
		}
		if md.Set("turn_id", nextTurnID) == nil {
			changed = true
		}
	}
	if v := md.Get("window_id"); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
		if md.Set("window_id", ScopeCodexWindowIDForAuth(authID, v.String())) == nil {
			changed = true
		}
	}
	if upstreamModel = strings.TrimSpace(upstreamModel); upstreamModel != "" {
		if v := md.Get("model"); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" && v.String() != upstreamModel {
			if md.Set("model", upstreamModel) == nil {
				changed = true
			}
		}
	}
	// Keep turn_started_at_unix_ms deterministically jittered per (authID, failoverAttempt)
	// so millisecond timestamps don't match across accounts while header and body stay aligned.
	if failoverAttempt > 0 {
		if v := md.Get("turn_started_at_unix_ms"); v.Type == ojson.Number && v.Int() > 0 {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00codex-turn-ts", authID, failoverAttempt)))
			delta := int64(binary.BigEndian.Uint16(sum[:2])%350) + 50
			if md.Set("turn_started_at_unix_ms", v.Int()+delta) == nil {
				changed = true
			}
		}
	}

	if !changed {
		return raw, false
	}
	return md.String(), true
}

func replaceHeaderPreservingKey(headers http.Header, targetName, value string) {
	if headers == nil || value == "" {
		return
	}
	for k := range headers {
		if strings.EqualFold(k, targetName) {
			headers[k] = []string{value}
			return
		}
	}
}
