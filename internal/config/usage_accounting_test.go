package config

import "testing"

func TestUsageAccountingV8Configuration(t *testing.T) {
	defaultCfg, errDefault := ParseConfigBytes([]byte("port: 8317\n"))
	if errDefault != nil {
		t.Fatal(errDefault)
	}
	if !defaultCfg.UsageAccounting.IsEnabled() {
		t.Fatalf("expected usage accounting enabled by default: %+v", defaultCfg.UsageAccounting)
	}

	disabledCfg, errDisabled := ParseConfigBytes([]byte("observability:\n  usage:\n    accounting:\n      enabled: false\n"))
	if errDisabled != nil {
		t.Fatal(errDisabled)
	}
	if disabledCfg.UsageAccounting.IsEnabled() {
		t.Fatalf("expected explicit enabled: false to disable accounting: %+v", disabledCfg.UsageAccounting)
	}

	cfg, errParse := ParseConfigBytes([]byte("observability:\n  usage:\n    accounting:\n      enabled: true\n      path: usage.db\n      detail-retention-days: 60\n      account-bindings: {credential: stable-account}\n      channel-groups: {kiro: 'Kiro 企业'}\n      pricing: {refresh-interval: 12h}\n"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if !cfg.UsageAccounting.IsEnabled() || cfg.UsageAccounting.DetailRetentionDays != 60 || cfg.UsageAccounting.AccountBindings["credential"] != "stable-account" || cfg.UsageAccounting.ChannelGroups["kiro"] != "Kiro 企业" {
		t.Fatalf("lost accounting configuration: %+v", cfg.UsageAccounting)
	}
	clone := cfg.CloneForRuntime()
	clone.UsageAccounting.AccountBindings["credential"] = "changed"
	clone.UsageAccounting.ChannelGroups["kiro"] = "changed"
	if cfg.UsageAccounting.AccountBindings["credential"] != "stable-account" {
		t.Fatal("shared binding map")
	}
	if cfg.UsageAccounting.ChannelGroups["kiro"] != "Kiro 企业" {
		t.Fatal("shared channel-groups map")
	}
	for _, value := range []string{"detail-retention-days: -1", "pricing: {refresh-interval: 1s}", "pricing: {source-url: 'file:///tmp/prices'}", "model-aliases: {alias: ''}", "channel-groups: {kiro: ''}"} {
		if _, errInvalid := ParseConfigBytes([]byte("usage-accounting: {" + value + "}")); errInvalid == nil {
			t.Fatal("invalid accounting configuration accepted", value)
		}
	}
}
