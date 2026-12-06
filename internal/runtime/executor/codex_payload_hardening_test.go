package executor

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestNativeCodexClientHeadersSkipSyntheticImageGenAndEmptyInstructions(t *testing.T) {
	headers := http.Header{}
	headers.Set("User-Agent", "codex-tui/0.174.0 (Mac OS 26.4.1; arm64) ghostty")
	headers.Set("X-Codex-Turn-Metadata", `{"installation_id":"inst-1","session_id":"sess-1"}`)

	body := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"hello"}]}`)
	out := ensureImageGenerationTool(body, "gpt-5.4", nil, headers)
	if ojson.GetBytes(out, "tools").Exists() {
		t.Fatalf("expected no synthetic image_generation tool injected for native Codex CLI, got %s", out)
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Headers:      headers,
	}
	if !skipCodexEmptyInstructions(body, opts) {
		t.Fatalf("expected skipCodexEmptyInstructions=true for native Codex CLI responses request")
	}
	doc := ojson.NewDoc(body)
	if normalizeCodexInstructionsDoc(doc, skipCodexEmptyInstructions(body, opts)) {
		t.Fatalf("expected native Codex CLI request to keep instructions omitted, got %s", doc.String())
	}
}
