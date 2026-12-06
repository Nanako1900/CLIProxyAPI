package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveConfigPreserveCommentsPrunesClearedCodexExtraHeaders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := `oauth:
  providers:
    codex:
      header-defaults:
        user-agent: "codex-tui/0.174.0 (Mac OS 26.4.1; arm64) ghostty"
        force-http1: true
        extra-headers:
          x-codex-exclude: "tools"
          x-custom-keep: "1"
`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.CodexHeaderDefaults.ForceHTTP1 = false
	cfg.CodexHeaderDefaults.ExtraHeaders = nil

	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.CodexHeaderDefaults.ForceHTTP1 {
		t.Fatalf("expected ForceHTTP1=false after save, got true")
	}
	if len(reloaded.CodexHeaderDefaults.ExtraHeaders) != 0 {
		t.Fatalf("expected ExtraHeaders cleared after save, got %#v", reloaded.CodexHeaderDefaults.ExtraHeaders)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "x-codex-exclude") {
		t.Fatalf("stale x-codex-exclude survived on disk:\n%s", string(raw))
	}
}

func TestValidateUserAgentsRejectsInvalidExtraHeadersAndOrder(t *testing.T) {
	cases := []struct {
		name string
		cfg  *Config
	}{
		{
			name: "crlf in extra header value",
			cfg: &Config{
				CodexHeaderDefaults: CodexHeaderDefaults{
					ExtraHeaders: map[string]string{"X-Test": "ok\r\nEvil: 1"},
				},
			},
		},
		{
			name: "invalid extra header name",
			cfg: &Config{
				CodexHeaderDefaults: CodexHeaderDefaults{
					ExtraHeaders: map[string]string{"Bad Header": "1"},
				},
			},
		},
		{
			name: "invalid header order name",
			cfg: &Config{
				GeminiHeaderDefaults: GeminiHeaderDefaults{
					HeaderOrder: []string{"User-Agent", "Bad:Name"},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.ValidateUserAgents(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestSanitizeCodexHeaderDefaultsDedupsExtraHeadersCaseInsensitively(t *testing.T) {
	cfg := &Config{
		CodexHeaderDefaults: CodexHeaderDefaults{
			ExtraHeaders: map[string]string{
				"X-Custom": "old",
				"x-custom": "new",
			},
		},
	}
	cfg.SanitizeCodexHeaderDefaults()
	if len(cfg.CodexHeaderDefaults.ExtraHeaders) != 1 {
		t.Fatalf("expected 1 deduplicated extra header, got %#v", cfg.CodexHeaderDefaults.ExtraHeaders)
	}
}
