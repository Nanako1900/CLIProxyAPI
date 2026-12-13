package helps

import (
	"bytes"
	"crypto/sha256"
	"hash"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const (
	claudeThinkingSigPositiveCap = 16384
	claudeThinkingSigNegativeCap = 4096
	claudeThinkingSigNegativeTTL = 15 * time.Minute
	claudeThinkingStreamSigCap   = 256 * 1024
)

var claudeInvalidThinkingSigErrRe = regexp.MustCompile(`messages\.(\d+)\.content\.(\d+):\s*Invalid\s+[` + "`'" + `]?signature[` + "`'" + `]?\s+in\s+[` + "`'" + `]?thinking[` + "`'" + `]?\s+block`)

type claudeThinkingSigEntry struct {
	thinkingHash [32]byte
}

type claudeThinkingSigCache struct {
	mu          sync.RWMutex
	nowFunc     func() time.Time
	negativeTTL time.Duration

	positive    map[[32]byte]claudeThinkingSigEntry
	positiveLog [][32]byte
	positivePos int

	negative    map[[32]byte]time.Time
	negativeLog [][32]byte
	negativePos int
}

var globalClaudeThinkingSigCache = newClaudeThinkingSigCache()

func newClaudeThinkingSigCache() *claudeThinkingSigCache {
	return &claudeThinkingSigCache{
		nowFunc:     time.Now,
		negativeTTL: claudeThinkingSigNegativeTTL,
		positive:    make(map[[32]byte]claudeThinkingSigEntry, 256),
		positiveLog: make([][32]byte, 0, claudeThinkingSigPositiveCap),
		negative:    make(map[[32]byte]time.Time, 64),
		negativeLog: make([][32]byte, 0, claudeThinkingSigNegativeCap),
	}
}

func (c *claudeThinkingSigCache) now() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func normalizeClaudeThinkingSigScope(scope []string) string {
	if len(scope) == 0 {
		return ""
	}
	return strings.TrimSpace(scope[0])
}

// ClaudeThinkingSignatureCacheScope combines an optional pool/isolation scope
// with the canonicalized request model so negative cache entries stay isolated
// across both account pools and target models.
func ClaudeThinkingSignatureCacheScope(poolScope, model string) string {
	poolScope = strings.TrimSpace(poolScope)
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return poolScope
	}
	if poolScope == "" {
		return "model:" + model
	}
	return poolScope + "\x00model:" + model
}

func claudeThinkingSigNegativeKey(scope string, sigHash, thinkingHash [32]byte) [32]byte {
	h := sha256.New()
	if scope != "" {
		_, _ = h.Write([]byte(scope))
	}
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(sigHash[:])
	_, _ = h.Write(thinkingHash[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (c *claudeThinkingSigCache) recordPositive(scope, sig string, thinkingHash [32]byte) {
	if sig == "" || len(sig) > sigcompat.MaxClaudeThinkingSignatureLen {
		return
	}
	sigHash := sha256.Sum256([]byte(sig))
	scope = strings.TrimSpace(scope)
	scopedNegKey := claudeThinkingSigNegativeKey(scope, sigHash, thinkingHash)
	defaultNegKey := claudeThinkingSigNegativeKey("", sigHash, thinkingHash)

	c.mu.Lock()
	defer c.mu.Unlock()

	// A confirmed upstream response supersedes any matching negative entry for the
	// same scope (and default scope when unscoped).
	delete(c.negative, scopedNegKey)
	if scope != "" {
		delete(c.negative, defaultNegKey)
	}

	if _, exists := c.positive[sigHash]; exists {
		c.positive[sigHash] = claudeThinkingSigEntry{thinkingHash: thinkingHash}
		return
	}
	if len(c.positiveLog) < claudeThinkingSigPositiveCap {
		c.positiveLog = append(c.positiveLog, sigHash)
	} else {
		evict := c.positiveLog[c.positivePos]
		delete(c.positive, evict)
		c.positiveLog[c.positivePos] = sigHash
		c.positivePos = (c.positivePos + 1) % claudeThinkingSigPositiveCap
	}
	c.positive[sigHash] = claudeThinkingSigEntry{thinkingHash: thinkingHash}
}

func (c *claudeThinkingSigCache) recordNegative(scope, sig, thinkingText string) {
	if sig == "" || len(sig) > sigcompat.MaxClaudeThinkingSignatureLen {
		return
	}
	sigHash := sha256.Sum256([]byte(sig))
	thinkingHash := sha256.Sum256([]byte(thinkingText))
	negKey := claudeThinkingSigNegativeKey(scope, sigHash, thinkingHash)

	c.mu.Lock()
	defer c.mu.Unlock()

	// Record explicit upstream 400 rejections even when sigHash was previously
	// seen in c.positive: a signature that succeeded on another model, account,
	// or prefix can still be rejected in this (scope, model) context.
	ttl := c.negativeTTL
	if ttl <= 0 {
		ttl = claudeThinkingSigNegativeTTL
	}
	expiresAt := c.now().Add(ttl)
	if _, exists := c.negative[negKey]; exists {
		c.negative[negKey] = expiresAt
		return
	}
	if len(c.negativeLog) < claudeThinkingSigNegativeCap {
		c.negativeLog = append(c.negativeLog, negKey)
	} else {
		evict := c.negativeLog[c.negativePos]
		delete(c.negative, evict)
		c.negativeLog[c.negativePos] = negKey
		c.negativePos = (c.negativePos + 1) % claudeThinkingSigNegativeCap
	}
	c.negative[negKey] = expiresAt
}

func (c *claudeThinkingSigCache) check(scope, sig, thinkingText string, checkThinkingHash bool) (bool, string) {
	if sig == "" || len(sig) > sigcompat.MaxClaudeThinkingSignatureLen {
		return false, "invalid signature length"
	}
	sigHash := sha256.Sum256([]byte(sig))
	thinkingHash := sha256.Sum256([]byte(thinkingText))
	negKey := claudeThinkingSigNegativeKey(scope, sigHash, thinkingHash)

	c.mu.RLock()
	defer c.mu.RUnlock()

	// Explicit scoped negative entries take precedence over unscoped positive
	// observations so cross-model, cross-account, or prefix-mismatch rejections
	// stop retrying against upstream within the negative TTL.
	if expiresAt, rejected := c.negative[negKey]; rejected && !c.now().After(expiresAt) {
		return false, "signature was previously rejected by upstream"
	}
	if entry, found := c.positive[sigHash]; found {
		if entry.thinkingHash == thinkingHash {
			return true, ""
		}
		if checkThinkingHash {
			return false, "thinking text was modified relative to the upstream signature"
		}
	}
	return true, ""
}

func (c *claudeThinkingSigCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nowFunc = time.Now
	c.negativeTTL = claudeThinkingSigNegativeTTL
	c.positive = make(map[[32]byte]claudeThinkingSigEntry, 256)
	c.positiveLog = c.positiveLog[:0]
	c.positivePos = 0
	c.negative = make(map[[32]byte]time.Time, 64)
	c.negativeLog = c.negativeLog[:0]
	c.negativePos = 0
}

// RecordClaudeThinkingSignatureHash records a verified first-party Anthropic
// thinking signature together with the SHA-256 digest of its thinking text.
// No plaintext thinking content or raw signature is retained in memory.
func RecordClaudeThinkingSignatureHash(sig string, thinkingHash [32]byte, scope ...string) {
	globalClaudeThinkingSigCache.recordPositive(normalizeClaudeThinkingSigScope(scope), sig, thinkingHash)
}

// RecordClaudeThinkingSignatureResponse extracts completed thinking blocks from
// a non-streaming Anthropic JSON message response and records their signature
// digests in the bounded integrity cache.
func RecordClaudeThinkingSignatureResponse(body []byte, firstPartyAnthropic bool, scope ...string) {
	if !firstPartyAnthropic || len(body) == 0 || !ojson.ValidBytes(body) {
		return
	}
	content := ojson.GetBytesNoCopy(body, "content")
	if !content.IsArray() {
		return
	}
	cacheScope := normalizeClaudeThinkingSigScope(scope)
	content.ForEach(func(_, block ojson.Result) bool {
		if !block.IsObject() || block.Get("type").String() != "thinking" {
			return true
		}
		sigField := block.Get("signature")
		if !sigField.Exists() || sigField.Type != ojson.String {
			return true
		}
		sig := sigField.String()
		if sig == "" {
			return true
		}
		thinkingField := block.Get("thinking")
		if !thinkingField.Exists() || thinkingField.Type != ojson.String {
			return true
		}
		thinkingHash := sha256.Sum256([]byte(thinkingField.String()))
		globalClaudeThinkingSigCache.recordPositive(cacheScope, sig, thinkingHash)
		return true
	})
}

// RecordClaudeUpstreamInvalidThinkingSignature records an exact (signature, thinking)
// pair that first-party Anthropic explicitly rejected with 400 Invalid signature in
// thinking block, preventing repeated retries of the same broken pair from reaching
// upstream again within the optional isolation scope and TTL.
func RecordClaudeUpstreamInvalidThinkingSignature(requestBody []byte, statusCode int, errorBody []byte, firstPartyAnthropic bool, scope ...string) {
	if !firstPartyAnthropic || statusCode != http.StatusBadRequest || len(requestBody) == 0 || len(errorBody) == 0 {
		return
	}
	errMsg := ""
	if ojson.ValidBytes(errorBody) {
		errMsg = ojson.GetBytesNoCopy(errorBody, "error.message").String()
	}
	if errMsg == "" {
		errMsg = string(errorBody)
	}
	matches := claudeInvalidThinkingSigErrRe.FindStringSubmatch(errMsg)
	if len(matches) != 3 {
		return
	}
	msgIdx, errMsgIdx := strconv.Atoi(matches[1])
	blockIdx, errBlockIdx := strconv.Atoi(matches[2])
	if errMsgIdx != nil || errBlockIdx != nil || msgIdx < 0 || blockIdx < 0 {
		return
	}
	if !ojson.ValidBytes(requestBody) {
		return
	}
	blockPath := "messages." + strconv.Itoa(msgIdx) + ".content." + strconv.Itoa(blockIdx)
	block := ojson.GetBytesNoCopy(requestBody, blockPath)
	if !block.IsObject() || block.Get("type").String() != "thinking" {
		return
	}
	sigField := block.Get("signature")
	thinkingField := block.Get("thinking")
	if !sigField.Exists() || sigField.Type != ojson.String || sigField.String() == "" {
		return
	}
	if !thinkingField.Exists() || thinkingField.Type != ojson.String {
		return
	}
	reqModel := ojson.GetBytesNoCopy(requestBody, "model").String()
	cacheScope := ClaudeThinkingSignatureCacheScope(normalizeClaudeThinkingSigScope(scope), reqModel)
	globalClaudeThinkingSigCache.recordNegative(cacheScope, sigField.String(), thinkingField.String())
}

// CheckClaudeThinkingSignatureIntegrity checks a replayed thinking block against
// the bounded integrity cache. Unknown signatures always pass (no false positives
// across restarts or external history). When checkThinkingHash is true, a cached
// first-party signature whose recorded thinking digest differs is rejected.
func CheckClaudeThinkingSignatureIntegrity(sig, thinkingText string, checkThinkingHash bool, scope ...string) (bool, string) {
	return globalClaudeThinkingSigCache.check(normalizeClaudeThinkingSigScope(scope), sig, thinkingText, checkThinkingHash)
}

// ResetClaudeThinkingSignatureCacheForTest clears the global thinking signature
// integrity cache. Intended for unit tests only.
func ResetClaudeThinkingSignatureCacheForTest() {
	globalClaudeThinkingSigCache.reset()
}

// SetClaudeThinkingSignatureCacheNowFuncForTest overrides the clock used for
// negative-cache TTL checks. Intended for deterministic unit tests only.
func SetClaudeThinkingSignatureCacheNowFuncForTest(fn func() time.Time) {
	globalClaudeThinkingSigCache.mu.Lock()
	defer globalClaudeThinkingSigCache.mu.Unlock()
	if fn == nil {
		globalClaudeThinkingSigCache.nowFunc = time.Now
		return
	}
	globalClaudeThinkingSigCache.nowFunc = fn
}

type claudeThinkingStreamBlock struct {
	hasher      hash.Hash
	sig         strings.Builder
	sigOverflow bool
}

// ClaudeThinkingSignatureStreamObserver incrementally hashes thinking_delta chunks
// and captures signature_delta chunks across a Claude SSE response without
// buffering plaintext thinking text in memory.
type ClaudeThinkingSignatureStreamObserver struct {
	firstPartyAnthropic bool
	cacheScope          string
	failed              bool
	blocks              map[int]*claudeThinkingStreamBlock
}

// NewClaudeThinkingSignatureStreamObserver creates an SSE observer for thinking
// block signatures. When firstPartyAnthropic is false, ObserveSSEEvent is a no-op.
func NewClaudeThinkingSignatureStreamObserver(firstPartyAnthropic bool, scope ...string) *ClaudeThinkingSignatureStreamObserver {
	return &ClaudeThinkingSignatureStreamObserver{
		firstPartyAnthropic: firstPartyAnthropic,
		cacheScope:          normalizeClaudeThinkingSigScope(scope),
	}
}

// ObserveSSEEvent parses one raw SSE event block (or standalone JSON line) and
// records completed thinking signatures upon content_block_stop.
func (o *ClaudeThinkingSignatureStreamObserver) ObserveSSEEvent(rawEvent []byte) {
	if o == nil || !o.firstPartyAnthropic || o.failed || len(rawEvent) == 0 {
		return
	}
	payload := extractClaudeSSEEventJSON(rawEvent)
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	switch root.Get("type").String() {
	case "error":
		o.failed = true
		o.blocks = nil
	case "content_block_start":
		cb := root.Get("content_block")
		if !cb.IsObject() || cb.Get("type").String() != "thinking" {
			return
		}
		idxField := root.Get("index")
		if !idxField.Exists() || idxField.Type != ojson.Number {
			return
		}
		idx := int(idxField.Int())
		blk := &claudeThinkingStreamBlock{hasher: sha256.New()}
		if initialThinking := cb.Get("thinking"); initialThinking.Type == ojson.String && initialThinking.String() != "" {
			_, _ = blk.hasher.Write([]byte(initialThinking.String()))
		}
		if initialSig := cb.Get("signature"); initialSig.Type == ojson.String && initialSig.String() != "" {
			appendBoundedSig(&blk.sig, &blk.sigOverflow, initialSig.String())
		}
		if o.blocks == nil {
			o.blocks = make(map[int]*claudeThinkingStreamBlock, 2)
		}
		o.blocks[idx] = blk
	case "content_block_delta":
		if len(o.blocks) == 0 {
			return
		}
		idxField := root.Get("index")
		if !idxField.Exists() || idxField.Type != ojson.Number {
			return
		}
		blk := o.blocks[int(idxField.Int())]
		if blk == nil {
			return
		}
		delta := root.Get("delta")
		if !delta.IsObject() {
			return
		}
		switch delta.Get("type").String() {
		case "thinking_delta":
			if t := delta.Get("thinking"); t.Type == ojson.String && t.String() != "" {
				_, _ = blk.hasher.Write([]byte(t.String()))
			}
		case "signature_delta":
			if s := delta.Get("signature"); s.Type == ojson.String && s.String() != "" {
				appendBoundedSig(&blk.sig, &blk.sigOverflow, s.String())
			}
		}
	case "content_block_stop":
		if len(o.blocks) == 0 {
			return
		}
		idxField := root.Get("index")
		if !idxField.Exists() || idxField.Type != ojson.Number {
			return
		}
		idx := int(idxField.Int())
		blk := o.blocks[idx]
		if blk == nil {
			return
		}
		delete(o.blocks, idx)
		if blk.sigOverflow || blk.sig.Len() == 0 {
			return
		}
		var thinkingHash [32]byte
		copy(thinkingHash[:], blk.hasher.Sum(nil))
		globalClaudeThinkingSigCache.recordPositive(o.cacheScope, blk.sig.String(), thinkingHash)
	}
}

func appendBoundedSig(b *strings.Builder, overflow *bool, chunk string) {
	if *overflow {
		return
	}
	if b.Len()+len(chunk) > claudeThinkingStreamSigCap {
		*overflow = true
		b.Reset()
		return
	}
	b.WriteString(chunk)
}

func extractClaudeSSEEventJSON(rawEvent []byte) []byte {
	var dataLines [][]byte
	for _, line := range bytes.Split(rawEvent, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if len(payload) > 0 {
			dataLines = append(dataLines, payload)
		}
	}
	if len(dataLines) == 0 {
		trimmed := bytes.TrimSpace(rawEvent)
		if bytes.HasPrefix(trimmed, []byte("{")) {
			return trimmed
		}
		return nil
	}
	if len(dataLines) == 1 {
		return dataLines[0]
	}
	return bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
}
