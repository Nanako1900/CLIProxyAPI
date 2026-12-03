package accounting

import (
	"math/big"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func pricePayload(t *testing.T, expressions map[string]string) []byte {
	t.Helper()
	doc := ojson.NewDocString(`{"success":true,"data":{}}`)
	if errSet := doc.Set("data.billing_expr", expressions); errSet != nil {
		t.Fatal(errSet)
	}
	return doc.Bytes()
}

func assertUSD(t *testing.T, got, want string) {
	t.Helper()
	a, okA := new(big.Rat).SetString(got)
	b, okB := new(big.Rat).SetString(want)
	if !okA || !okB || a.Cmp(b) != 0 {
		t.Fatalf("amount got %q, want %q", got, want)
	}
}

func TestPricingCanonicalBuckets(t *testing.T) {
	snapshot, rules, errParse := parsePrices(pricePayload(t, map[string]string{"model": `tier("standard", p * 3 + cr * 0.3 + cc * 3.75 + cc1h * 6 + c * 15)`}), "test", time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	event := Event{UsageReported: true, Model: "model", Tokens: usage.NewIndependentTokenBreakdown(1000, 500, 300, 150, 50, 0), Cache1h: 100, RequestedAt: time.Now()}
	value := priceEvent(event, snapshot, rules, nil)
	if value.Status != "priced" {
		t.Fatalf("valuation: %+v", value)
	}
	assertUSD(t, value.OutputUSD, "0.003")
	assertUSD(t, value.TotalUSD, "0.0075")
	if value.Tier != "standard" {
		t.Fatal(value)
	}
}

func TestPricingConditionsKeepInputContextForOutput(t *testing.T) {
	payload := pricePayload(t, map[string]string{"tiered": `len <= 200000 ? tier("short", p * 2 + cr * 0.2 + c * 10) : tier("long", p * 4 + cr * 0.4 + c * 15)`, "thinking": `param("enable_thinking") == true ? tier("thinking", p * 1 + c * 4) : tier("standard", p * 1 + c * 2)`, "schedule": `weekday("UTC") >= 1 && weekday("UTC") <= 5 && hour("UTC") >= 1 && hour("UTC") < 4 ? tier("peak", p * 1 + c * 6) : tier("off_peak", p * 0.5 + c * 3)`})
	snapshot, rules, errParse := parsePrices(payload, "test", time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	for _, tc := range []struct {
		model      string
		input      int64
		params     map[string]bool
		hour       int
		want, tier string
	}{{"tiered", 200000, nil, 2, "0.01", "short"}, {"tiered", 200001, nil, 2, "0.015", "long"}, {"thinking", 10, map[string]bool{"enable_thinking": true}, 2, "0.004", "thinking"}, {"thinking", 10, map[string]bool{"enable_thinking": false}, 2, "0.002", "standard"}, {"schedule", 10, nil, 2, "0.006", "peak"}, {"schedule", 10, nil, 12, "0.003", "off_peak"}} {
		t.Run(tc.model+tc.tier, func(t *testing.T) {
			e := Event{UsageReported: true, Model: tc.model, Tokens: usage.NewSubsetTokenBreakdown(tc.input, 0, 0, 1000, 100, 0), PricingParams: tc.params, RequestedAt: time.Date(2026, 11, 9, tc.hour, 0, 0, 0, time.UTC)}
			v := priceEvent(e, snapshot, rules, nil)
			if v.Status != "priced" || v.Tier != tc.tier {
				t.Fatal(v)
			}
			assertUSD(t, v.OutputUSD, tc.want)
		})
	}
	missing := priceEvent(Event{UsageReported: true, Model: "thinking", Tokens: usage.NewSubsetTokenBreakdown(10, 0, 0, 10, 0, 0)}, snapshot, rules, nil)
	if missing.Status != "unpriced" || missing.Reason != "invalid_pricing_context" {
		t.Fatal(missing)
	}
}

func TestPricingGapsZeroAndFailedUsage(t *testing.T) {
	snapshot, rules, errParse := parsePrices(pricePayload(t, map[string]string{"model": `tier("standard", p * 0.00547945 + c * 0.0273973)`}), "test", time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	e := Event{UsageReported: true, Model: "model", Tokens: usage.NewSubsetTokenBreakdown(1, 0, 0, 1, 0, 0)}
	v := priceEvent(e, snapshot, rules, nil)
	assertUSD(t, v.TotalUSD, "0.00000003287675")
	e.Failed = true
	v = priceEvent(e, snapshot, rules, nil)
	if v.Status != "partial" {
		t.Fatal(v)
	}
	e.Failed = false
	e.Tokens = usage.NewSubsetTokenBreakdown(0, 0, 0, 0, 0, 0)
	v = priceEvent(e, snapshot, rules, nil)
	if v.Status != "priced" {
		t.Fatal(v)
	}
	assertUSD(t, v.TotalUSD, "0")
	e.UsageReported = false
	v = priceEvent(e, snapshot, rules, nil)
	if v.Reason != "missing_usage" {
		t.Fatal(v)
	}
	e.UsageReported = true
	e.Model = "unknown"
	v = priceEvent(e, snapshot, rules, nil)
	if v.Reason != "unknown_model" {
		t.Fatal(v)
	}
}

func TestBuiltinPricesCompile(t *testing.T) {
	snapshot, rules, errParse := parsePrices(builtinPrices, DefaultPriceURL, time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if snapshot.EffectiveCurrency() != "CNY" {
		t.Fatalf("expected CNY currency for MeowAPI builtin catalog, got %q", snapshot.EffectiveCurrency())
	}
	if len(rules) < 30 || len(snapshot.GroupRatios) < 5 {
		t.Fatalf("incomplete built-in MeowAPI catalog: models=%d groups=%d", len(rules), len(snapshot.GroupRatios))
	}
	for model, rule := range rules {
		if rule.err != nil {
			t.Errorf("%s: %v", model, rule.err)
		}
	}
}

func TestMeowAPIPricingChannelsRatiosAndUnlistedModels(t *testing.T) {
	snapshot, rules, errParse := parsePrices(builtinPrices, DefaultPriceURL, time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}

	// Claude Max (group_ratio = 1.0): 1M input (4) + 1M output (20) = 24 CNY.
	claudeEvent := Event{
		UsageReported: true,
		Provider:      "claude",
		Model:         "claude-opus-5-5",
		Tokens:        usage.NewSubsetTokenBreakdown(1_000_000, 0, 0, 1_000_000, 0, 0),
		RequestedAt:   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v := priceEvent(claudeEvent, snapshot, rules, nil)
	if v.Status != "priced" || v.Currency != "CNY" || v.ChannelGroup != "Claude Max" || v.GroupRatio != "1" {
		t.Fatalf("unexpected claude valuation: %+v", v)
	}
	assertUSD(t, v.OutputUSD, "20")
	assertUSD(t, v.TotalUSD, "24")

	// Kiro enterprise (group_ratio = 0.4): 1M input (1.6) + 1M output (8) = 9.6 CNY.
	kiroEvent := claudeEvent
	kiroEvent.Provider = "kiro"
	v = priceEvent(kiroEvent, snapshot, rules, nil)
	if v.Status != "priced" || v.ChannelGroup != "Kiro 企业" || v.GroupRatio != "0.4" {
		t.Fatalf("unexpected kiro valuation: %+v", v)
	}
	assertUSD(t, v.OutputUSD, "8")
	assertUSD(t, v.TotalUSD, "9.6")

	// Explicit pool channel override.
	poolEvent := claudeEvent
	poolEvent.PoolID = "custom-kiro-pool"
	v = priceEvent(poolEvent, snapshot, rules, map[string]string{"custom-kiro-pool": "Kiro 企业"})
	if v.Status != "priced" || v.ChannelGroup != "Kiro 企业" {
		t.Fatalf("expected channel-groups override, got %+v", v)
	}
	assertUSD(t, v.TotalUSD, "9.6")

	// GPT Pro pool (group_ratio = 0.25) with tiered context threshold at 272k.
	gptShort := Event{
		UsageReported: true,
		Provider:      "codex",
		Model:         "gpt-6.2-sol",
		Tokens:        usage.NewSubsetTokenBreakdown(100_000, 0, 0, 100_000, 0, 0),
		RequestedAt:   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v = priceEvent(gptShort, snapshot, rules, nil)
	if v.Status != "priced" || v.Tier != "0_272k" || v.ChannelGroup != "GPT Pro号池" || v.GroupRatio != "0.25" {
		t.Fatalf("unexpected gpt short valuation: %+v", v)
	}
	// 0.1M * 2 * 0.25 = 0.05; 0.1M * 10 * 0.25 = 0.25 => total 0.30 CNY.
	assertUSD(t, v.OutputUSD, "0.25")
	assertUSD(t, v.TotalUSD, "0.3")

	// Gemini 4 Neon (has `ai` term in expression, pure text request with AudioInput=0 must still price!).
	geminiText := Event{
		UsageReported: true,
		Provider:      "gemini",
		Model:         "models/gemini-4-neon",
		Tokens:        usage.NewSubsetTokenBreakdown(1_000_000, 0, 0, 1_000_000, 0, 0),
		RequestedAt:   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v = priceEvent(geminiText, snapshot, rules, nil)
	if v.Status != "priced" || v.ChannelGroup != "Gemini Ultra" || v.GroupRatio != "0.75" {
		t.Fatalf("unexpected gemini-4-neon valuation: %+v", v)
	}
	// 1M * 3 * 0.75 = 2.25; 1M * 15 * 0.75 = 11.25 => total 13.5 CNY.
	assertUSD(t, v.OutputUSD, "11.25")
	assertUSD(t, v.TotalUSD, "13.5")

	// Ratio-based Gemini model (gemini-3-flash: model_ratio=0.25, completion_ratio=6, cache_ratio=0.1, group_ratio=0.75).
	geminiRatio := Event{
		UsageReported: true,
		Provider:      "gemini",
		Model:         "gemini-3-flash",
		Tokens:        usage.NewSubsetTokenBreakdown(2_000_000, 1_000_000, 0, 1_000_000, 0, 0),
		RequestedAt:   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v = priceEvent(geminiRatio, snapshot, rules, nil)
	if v.Status != "priced" || v.ChannelGroup != "Gemini Ultra" {
		t.Fatalf("unexpected gemini-3-flash valuation: %+v", v)
	}
	// Uncached 1M * 0.375 + cache_read 1M * 0.0375 + output 1M * 2.25 = 2.6625 CNY.
	assertUSD(t, v.OutputUSD, "2.25")
	assertUSD(t, v.TotalUSD, "2.6625")

	// Model not in MeowAPI catalog is unpriced (0 cost).
	unlisted := Event{
		UsageReported: true,
		Provider:      "openai",
		Model:         "gpt-4o",
		Tokens:        usage.NewSubsetTokenBreakdown(1000, 0, 0, 500, 0, 0),
		RequestedAt:   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v = priceEvent(unlisted, snapshot, rules, nil)
	if v.Status != "unpriced" || v.Reason != "unknown_model" {
		t.Fatalf("expected unlisted model to remain unpriced: %+v", v)
	}
	assertUSD(t, v.TotalUSD, "0")

	// Multimodal gpt-image-2.6: img_cr is a subset of cr (must not double-charge cr or double-subtract p).
	// Input total = 4M: 1M text uncached (p), 1M image uncached (img), 1M text cache read (cr), 1M image cache read (img_cr).
	// Output total = 1M (c). GPT Pro group_ratio = 0.25.
	// Base = 1*5 + 1*1.25 + 1*8 + 1*2 + 1*30 = 46.25; * 0.25 = 11.5625 CNY (output = 30 * 0.25 = 7.5 CNY).
	gptImg := Event{
		UsageReported:  true,
		Provider:       "codex",
		Model:          "gpt-image-2.6",
		Tokens:         usage.NewSubsetTokenBreakdown(4_000_000, 2_000_000, 0, 1_000_000, 0, 0),
		ImageInput:     1_000_000,
		ImageCacheRead: 1_000_000,
		RequestedAt:    time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	v = priceEvent(gptImg, snapshot, rules, nil)
	if v.Status != "priced" || v.ChannelGroup != "GPT Pro号池" {
		t.Fatalf("unexpected gpt-image-2.6 valuation: %+v", v)
	}
	assertUSD(t, v.OutputUSD, "7.5")
	assertUSD(t, v.TotalUSD, "11.5625")
}

func TestInvalidExpressionsFailWithoutPanics(t *testing.T) {
	for _, source := range []string{"", `tier("x")`, `unknown()`, `p ** c`, `p ? c`, `param("x",1)`, `len <= 100 ? 1 :`, `(p + c`, `arbitrary`, `tier("x", p + c);`} {
		if _, _, errCompile := compileExpression(source); errCompile == nil {
			t.Errorf("accepted %q", source)
		}
	}
}

func TestPricingDoesNotAssignFixedFeesToOutputTokens(t *testing.T) {
	snapshot, rules, errParse := parsePrices(pricePayload(t, map[string]string{"model": `tier("standard", fixed(0.01) + p * 2 + c * 10)`, "cross-bucket": `p * c`}), "test", time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	event := Event{Model: "model", UsageReported: true, Tokens: usage.NewSubsetTokenBreakdown(1000, 0, 0, 200, 0, 0)}
	value := priceEvent(event, snapshot, rules, nil)
	if value.Status != "priced" {
		t.Fatal(value)
	}
	assertUSD(t, value.OutputUSD, "0.002")
	assertUSD(t, value.TotalUSD, "0.014")
	event.Model = "cross-bucket"
	if value = priceEvent(event, snapshot, rules, nil); value.Status != "unpriced" {
		t.Fatal("priced an ambiguous output contribution", value)
	}
}
