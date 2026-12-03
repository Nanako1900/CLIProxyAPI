package accounting

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const DefaultPriceURL = "https://www.meowapi.dev/api/pricing"

//go:embed prices.json
var builtinPrices []byte

type PriceSnapshot struct {
	Version     string              `json:"version"`
	Source      string              `json:"source"`
	Currency    string              `json:"currency,omitempty"`
	FetchedAt   time.Time           `json:"fetched_at"`
	Expressions map[string]string   `json:"-"`
	ModelGroups map[string][]string `json:"-"`
	GroupRatios map[string]string   `json:"-"`
}

func (p PriceSnapshot) EffectiveCurrency() string {
	if c := strings.TrimSpace(p.Currency); c != "" {
		return c
	}
	return "USD"
}

type priceRule struct {
	expr *expression
	refs map[string]bool
	err  error
}

func formatRatDecimal(r *big.Rat) string {
	if r == nil {
		return "0"
	}
	s := r.FloatString(12)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "" || s == "-0" {
		return "0"
	}
	return s
}

func synthesizeRatioExpression(item ojson.Result) (string, error) {
	modelRatioRaw := strings.TrimSpace(item.Get("model_ratio").Raw)
	modelRatio, okModel := decimalLiteral(modelRatioRaw)
	if !okModel || modelRatio.Sign() < 0 {
		return "", fmt.Errorf("invalid model_ratio")
	}
	compRatio := big.NewRat(1, 1)
	if rawComp := strings.TrimSpace(item.Get("completion_ratio").Raw); rawComp != "" {
		parsed, okComp := decimalLiteral(rawComp)
		if !okComp || parsed.Sign() < 0 {
			return "", fmt.Errorf("invalid completion_ratio")
		}
		compRatio = parsed
	}
	// NewAPI ratio pricing uses base = model_ratio * 2 per 1M tokens.
	inputRate := new(big.Rat).Mul(modelRatio, big.NewRat(2, 1))
	outputRate := new(big.Rat).Mul(inputRate, compRatio)
	var terms []string
	terms = append(terms, "p * "+formatRatDecimal(inputRate))
	if cacheRes := item.Get("cache_ratio"); cacheRes.Exists() {
		rawCache := strings.TrimSpace(cacheRes.Raw)
		if rawCache != "" {
			cacheRatio, okCache := decimalLiteral(rawCache)
			if !okCache || cacheRatio.Sign() < 0 {
				return "", fmt.Errorf("invalid cache_ratio")
			}
			cacheRate := new(big.Rat).Mul(inputRate, cacheRatio)
			terms = append(terms, "cr * "+formatRatDecimal(cacheRate))
		}
	}
	terms = append(terms, "c * "+formatRatDecimal(outputRate))
	return fmt.Sprintf(`tier("standard", %s)`, strings.Join(terms, " + ")), nil
}

func parsePrices(payload []byte, source string, at time.Time) (PriceSnapshot, map[string]priceRule, error) {
	if !ojson.ValidBytes(payload) {
		return PriceSnapshot{}, nil, fmt.Errorf("invalid pricing JSON")
	}
	root := ojson.NewDoc(payload)
	if success := root.Get("success"); success.Exists() && !success.Bool() {
		return PriceSnapshot{}, nil, fmt.Errorf("pricing source reported failure")
	}
	data := root.Get("data")
	hash := sha256.Sum256(payload)
	snapshot := PriceSnapshot{
		Version:     fmt.Sprintf("%x", hash),
		Source:      source,
		FetchedAt:   at,
		Expressions: make(map[string]string),
		ModelGroups: make(map[string][]string),
		GroupRatios: make(map[string]string),
	}
	rules := make(map[string]priceRule)

	if data.IsArray() {
		// MeowAPI / NewAPI /api/pricing catalog format (CNY per 1M tokens with group_ratio multipliers).
		snapshot.Currency = "CNY"
		if currency := strings.TrimSpace(root.Get("currency").String()); currency != "" {
			snapshot.Currency = currency
		}
		if groupRatioObj := root.Get("group_ratio"); groupRatioObj.IsObject() {
			var groupErr error
			groupRatioObj.ForEach(func(key, value ojson.Result) bool {
				groupName := strings.TrimSpace(key.String())
				rawRatio := strings.TrimSpace(value.Raw)
				if groupName == "" || rawRatio == "" {
					groupErr = fmt.Errorf("invalid group_ratio entry")
					return false
				}
				parsed, ok := decimalLiteral(rawRatio)
				if !ok || parsed.Sign() < 0 {
					groupErr = fmt.Errorf("invalid group_ratio value for %s", groupName)
					return false
				}
				snapshot.GroupRatios[groupName] = rawRatio
				return true
			})
			if groupErr != nil {
				return PriceSnapshot{}, nil, groupErr
			}
		}
		var itemErr error
		data.ForEach(func(_, item ojson.Result) bool {
			if !item.IsObject() {
				itemErr = fmt.Errorf("invalid model pricing entry")
				return false
			}
			model := strings.TrimSpace(item.Get("model_name").String())
			if model == "" {
				return true
			}
			var groups []string
			if eg := item.Get("enable_groups"); eg.IsArray() {
				eg.ForEach(func(_, g ojson.Result) bool {
					if name := strings.TrimSpace(g.String()); name != "" {
						groups = append(groups, name)
					}
					return true
				})
			}
			var exprSource string
			rawExpr := strings.TrimSpace(item.Get("billing_expr").String())
			mode := strings.TrimSpace(item.Get("billing_mode").String())
			if rawExpr != "" {
				if mode != "" && mode != "tiered_expr" {
					itemErr = fmt.Errorf("unsupported billing mode for %s", model)
					return false
				}
				exprSource = rawExpr
			} else if item.Get("quota_type").Int() == 0 && item.Get("model_ratio").Exists() {
				synthesized, errSynth := synthesizeRatioExpression(item)
				if errSynth != nil {
					rules[model] = priceRule{err: errSynth}
					return true
				}
				exprSource = synthesized
			} else {
				return true
			}
			expr, refs, errCompile := compileExpression(exprSource)
			rules[model] = priceRule{expr: expr, refs: refs, err: errCompile}
			snapshot.Expressions[model] = exprSource
			if len(groups) > 0 {
				snapshot.ModelGroups[model] = groups
			}
			return true
		})
		if itemErr != nil {
			return PriceSnapshot{}, nil, itemErr
		}
	} else {
		// Legacy BaseLLM ratio_config-v1-base format (data.billing_expr map).
		snapshot.Currency = "USD"
		if currency := strings.TrimSpace(data.Get("currency").String()); currency != "" {
			snapshot.Currency = currency
		}
		expressions := data.Get("billing_expr")
		if !expressions.IsObject() {
			return PriceSnapshot{}, nil, fmt.Errorf("pricing source has no supported pricing data")
		}
		var invalid error
		expressions.ForEach(func(key, value ojson.Result) bool {
			model := strings.TrimSpace(key.String())
			if value.Type != ojson.String || model == "" {
				invalid = fmt.Errorf("invalid model billing expression")
				return false
			}
			if mode := data.Get("billing_mode." + ojson.Escape(model)); mode.Exists() && mode.String() != "tiered_expr" {
				invalid = fmt.Errorf("unsupported billing mode for %s", model)
				return false
			}
			expr, refs, errCompile := compileExpression(value.String())
			// Keep unsupported individual rules visible without discarding valid models.
			rules[model] = priceRule{expr: expr, refs: refs, err: errCompile}
			snapshot.Expressions[model] = value.String()
			return true
		})
		if invalid != nil {
			return PriceSnapshot{}, nil, invalid
		}
	}

	if len(rules) == 0 || len(rules) > 20000 {
		return PriceSnapshot{}, nil, fmt.Errorf("pricing source has an invalid model count")
	}
	valid := false
	for _, rule := range rules {
		if rule.err == nil {
			valid = true
			break
		}
	}
	if !valid {
		return PriceSnapshot{}, nil, fmt.Errorf("pricing source contains no supported expressions")
	}
	return snapshot, rules, nil
}

type Valuation struct {
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Model        string `json:"model,omitempty"`
	Tier         string `json:"tier,omitempty"`
	Currency     string `json:"currency,omitempty"`
	ChannelGroup string `json:"channel_group,omitempty"`
	GroupRatio   string `json:"group_ratio,omitempty"`
	PriceVersion string `json:"price_version"`
	OutputUSD    string `json:"output_usd"`
	TotalUSD     string `json:"total_usd"`
}

func containsGroup(groups []string, target string) bool {
	for _, g := range groups {
		if g == target {
			return true
		}
	}
	return false
}

func defaultGroupForProvider(provider, poolID string) string {
	lowerPool := strings.ToLower(strings.TrimSpace(poolID))
	lowerProvider := strings.ToLower(strings.TrimSpace(provider))
	if strings.Contains(lowerPool, "kiro") || strings.Contains(lowerProvider, "kiro") {
		return "Kiro 企业"
	}
	switch lowerProvider {
	case "claude", "anthropic":
		return "Claude Max"
	case "codex", "openai":
		return "GPT Pro号池"
	case "gemini", "antigravity", "vertex", "gemini-interactions":
		return "Gemini Ultra"
	}
	return ""
}

func resolveChannelGroupRatio(model, provider, poolID string, snapshot PriceSnapshot, channelGroups map[string]string) (string, *big.Rat, string) {
	groups := snapshot.ModelGroups[model]
	if len(groups) == 0 {
		return "", big.NewRat(1, 1), ""
	}
	chosen := ""
	if len(groups) == 1 {
		chosen = groups[0]
	} else {
		candidates := make([]string, 0, 5)
		if pool := strings.TrimSpace(poolID); pool != "" {
			if mapped := strings.TrimSpace(channelGroups[pool]); mapped != "" {
				candidates = append(candidates, mapped)
			}
			if mapped := strings.TrimSpace(channelGroups[strings.ToLower(pool)]); mapped != "" {
				candidates = append(candidates, mapped)
			}
		}
		if prov := strings.TrimSpace(provider); prov != "" {
			if mapped := strings.TrimSpace(channelGroups[prov]); mapped != "" {
				candidates = append(candidates, mapped)
			}
			if mapped := strings.TrimSpace(channelGroups[strings.ToLower(prov)]); mapped != "" {
				candidates = append(candidates, mapped)
			}
		}
		if def := defaultGroupForProvider(provider, poolID); def != "" {
			candidates = append(candidates, def)
		}
		for _, candidate := range candidates {
			if containsGroup(groups, candidate) {
				chosen = candidate
				break
			}
		}
		if chosen == "" {
			if containsGroup(groups, "Claude Max") {
				chosen = "Claude Max"
			} else {
				chosen = groups[0]
			}
		}
	}
	rawRatio := strings.TrimSpace(snapshot.GroupRatios[chosen])
	if rawRatio == "" {
		return chosen, big.NewRat(1, 1), "1"
	}
	parsed, ok := decimalLiteral(rawRatio)
	if !ok || parsed.Sign() < 0 {
		return chosen, big.NewRat(1, 1), "1"
	}
	return chosen, parsed, rawRatio
}

func priceEvent(event Event, snapshot PriceSnapshot, rules map[string]priceRule, channelGroups map[string]string) Valuation {
	result := Valuation{
		Status:       "unpriced",
		Currency:     snapshot.EffectiveCurrency(),
		PriceVersion: snapshot.Version,
		OutputUSD:    "0",
		TotalUSD:     "0",
	}
	if !event.UsageReported {
		result.Reason = "missing_usage"
		return result
	}
	if !event.Tokens.Valid() || event.Tokens.Quality != usage.TokenAccountingQualityComplete {
		result.Reason = "incomplete_token_breakdown"
		return result
	}
	model := strings.TrimSpace(event.PricingModel)
	if model == "" {
		model = strings.TrimSpace(event.Model)
	}
	rule, ok := rules[model]
	if !ok && strings.HasPrefix(model, "models/") {
		trimmed := strings.TrimPrefix(model, "models/")
		if r, okTrimmed := rules[trimmed]; okTrimmed {
			model = trimmed
			rule = r
			ok = true
		}
	}
	result.Model = model
	if !ok {
		result.Reason = "unknown_model"
		return result
	}
	if rule.err != nil {
		result.Reason = "unsupported_expression"
		return result
	}
	// Reject unpriced media dimensions only when the event actually carries non-zero usage
	// that the expression cannot value (or a pure image-count expression with no token terms).
	if (event.AudioInput > 0 && !rule.refs["ai"]) ||
		(event.AudioOutput > 0 && !rule.refs["ao"]) ||
		event.ImageOutput > 0 ||
		(event.ImageCount > 0 && !rule.refs["image_count"]) ||
		(event.ImageInput > 0 && !rule.refs["img"]) ||
		(event.ImageCacheRead > 0 && !rule.refs["img_cr"]) ||
		(rule.refs["image_count"] && !rule.refs["p"] && !rule.refs["c"]) {
		result.Reason = "unsupported_media_pricing"
		return result
	}
	b := event.Tokens
	p := b.Input.TotalTokens
	cr := b.Input.CacheReadTokens
	if rule.refs["cr"] {
		p -= cr
	}
	cc := b.Input.CacheWriteTokens
	if rule.refs["cc"] || rule.refs["cc1h"] || rule.refs["cc12h"] {
		p -= cc
	}
	if rule.refs["img_cr"] && event.ImageCacheRead > 0 {
		if rule.refs["cr"] {
			if event.ImageCacheRead > cr {
				result.Reason = "incomplete_token_breakdown"
				return result
			}
			cr -= event.ImageCacheRead
		} else {
			p -= event.ImageCacheRead
		}
	}
	if rule.refs["ai"] && event.AudioInput > 0 {
		p -= event.AudioInput
	}
	if rule.refs["img"] && event.ImageInput > 0 {
		p -= event.ImageInput
	}
	if p < 0 {
		result.Reason = "incomplete_token_breakdown"
		return result
	}
	c := b.Output.TotalTokens
	if rule.refs["ao"] && event.AudioOutput > 0 {
		if event.AudioOutput > c {
			result.Reason = "incomplete_token_breakdown"
			return result
		}
		c -= event.AudioOutput
	}
	if event.Cache1h < 0 || event.Cache12h < 0 || event.Cache1h > cc || event.Cache12h > cc-event.Cache1h {
		result.Reason = "inconsistent_cache_ttl"
		return result
	}
	if rule.refs["cc1h"] {
		cc -= event.Cache1h
	}
	if rule.refs["cc12h"] {
		cc -= event.Cache12h
	}
	if (rule.refs["cc1h"] || rule.refs["cc12h"]) && !rule.refs["cc"] && cc > 0 {
		result.Reason = "unsupported_cache_ttl"
		return result
	}
	tokens := map[string]int64{
		"p":           p,
		"c":           c,
		"cr":          cr,
		"cc":          cc,
		"cc1h":        event.Cache1h,
		"cc12h":       event.Cache12h,
		"ai":          event.AudioInput,
		"ao":          event.AudioOutput,
		"img":         event.ImageInput,
		"img_cr":      event.ImageCacheRead,
		"image_count": event.ImageCount,
		"len":         b.Input.TotalTokens,
	}
	env := &priceEnvironment{tokens: tokens, params: event.PricingParams, at: event.RequestedAt}
	total, errTotal := rule.expr.eval(env)
	if errTotal != nil || total.kind != 'n' || total.n.Sign() < 0 {
		result.Reason = "invalid_pricing_context"
		return result
	}
	result.Tier = env.tier
	outputTokens := make(map[string]int64, len(tokens))
	for key, value := range tokens {
		if key == "len" || key == "c" || key == "ao" {
			outputTokens[key] = value
		}
	}
	output, errOutput := rule.expr.eval(&priceEnvironment{tokens: outputTokens, params: event.PricingParams, at: event.RequestedAt})
	inputTokens := make(map[string]int64, len(tokens))
	for key, value := range tokens {
		if key != "c" && key != "ao" {
			inputTokens[key] = value
		}
	}
	input, errInput := rule.expr.eval(&priceEnvironment{tokens: inputTokens, params: event.PricingParams, at: event.RequestedAt})
	baseline, errBaseline := rule.expr.eval(&priceEnvironment{tokens: map[string]int64{"len": tokens["len"]}, params: event.PricingParams, at: event.RequestedAt})
	if errOutput != nil || errInput != nil || errBaseline != nil || output.kind != 'n' || input.kind != 'n' || baseline.kind != 'n' {
		result.Reason = "invalid_output_price"
		return result
	}
	// Fixed fees are not output tokens. Cross-bucket expressions cannot be
	// decomposed reliably, so leave them unpriced instead of guessing.
	output.n.Sub(output.n, baseline.n)
	if output.n.Sign() < 0 || output.n.Cmp(total.n) > 0 || new(big.Rat).Add(input.n, output.n).Cmp(total.n) != 0 {
		result.Reason = "invalid_output_price"
		return result
	}
	channelGroup, groupRatio, groupRatioText := resolveChannelGroupRatio(model, event.Provider, event.PoolID, snapshot, channelGroups)
	if groupRatio != nil {
		output.n.Mul(output.n, groupRatio)
		total.n.Mul(total.n, groupRatio)
	}
	result.ChannelGroup = channelGroup
	result.GroupRatio = groupRatioText
	result.OutputUSD = output.n.Quo(output.n, big.NewRat(1000000, 1)).FloatString(18)
	result.TotalUSD = total.n.Quo(total.n, big.NewRat(1000000, 1)).FloatString(18)
	result.Status = "priced"
	if event.Failed {
		result.Status = "partial"
		result.Reason = "failed_attempt_observed_usage"
	}
	return result
}

func addUSD(a, b string) string {
	x, okX := new(big.Rat).SetString(a)
	if !okX {
		x = new(big.Rat)
	}
	y, okY := new(big.Rat).SetString(b)
	if !okY {
		y = new(big.Rat)
	}
	return x.Add(x, y).FloatString(18)
}
