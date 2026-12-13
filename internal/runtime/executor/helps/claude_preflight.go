package helps

import (
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	claudeMaxCacheControlBreakpoints = 4
	claudeMinThinkingBudgetTokens    = 1024
	claudeMinEFormCryptoBytesLen     = 16
)

var claudeStrictBase64 = base64.StdEncoding.Strict()

// ClaudePreflightOptions controls which strict Anthropic invariants apply during
// read-only preflight validation of the final Claude upstream request body.
type ClaudePreflightOptions struct {
	// FirstPartyAnthropic enables strict api.anthropic.com invariants (thinking
	// signature envelope + infrastructure class, tool_use/tool_result pairing,
	// leading user turn, thinking/sampling conflicts, cache_control rules).
	FirstPartyAnthropic bool
	// CountTokens indicates the /v1/messages/count_tokens path, which omits
	// generation parameters (max_tokens, sampling) and allows a trailing
	// assistant turn containing tool_use blocks before tools are executed.
	CountTokens bool
	// NativeClaudeSource indicates the caller submitted native Claude Messages
	// JSON (not translated from OpenAI/Gemini/Responses). Used to gate classic
	// E-form thinking-text hash verification against the observed response cache.
	NativeClaudeSource bool
	// PayloadTouchedToolChoice indicates an explicit operator payload rule wrote
	// tool_choice, which may intentionally override built-in thinking/tool_choice
	// compatibility guards.
	PayloadTouchedToolChoice bool
	// CacheScope isolates negative signature cache entries per account pool
	// (empty string for unpooled traffic) so one pool's upstream rejection never
	// blocks another pool.
	CacheScope string
}

// ClaudePreflightError reports a guaranteed-400 Claude request violation caught
// locally before any upstream call. It is always request-scoped and terminal so
// CPA neither cools credentials nor retries the broken request across accounts.
type ClaudePreflightError struct {
	msg string
}

func (e ClaudePreflightError) Error() string {
	return e.msg
}

func (ClaudePreflightError) StatusCode() int {
	return http.StatusBadRequest
}

func (ClaudePreflightError) IsRequestScoped() bool {
	return true
}

func (ClaudePreflightError) IsRequestStop() bool {
	return true
}

func newClaudePreflightError(format string, args ...any) error {
	return ClaudePreflightError{
		msg: fmt.Sprintf(format, args...),
	}
}

type claudeToolIDRef struct {
	id       string
	msgIdx   int
	blockIdx int
}

type claudeTurnRun struct {
	role          string
	firstMsgIdx   int
	toolUses      []claudeToolIDRef
	toolUseSet    map[string]struct{}
	toolResults   []claudeToolIDRef
	toolResultSet map[string]struct{}
}

// ValidateClaudeUpstreamRequest performs read-only validation on the final
// prepared Claude upstream payload right before dispatch (after payload config
// rules have been applied). It rejects guaranteed-400 request errors locally
// while staying strictly permissive toward MCP tools, web search, server tools,
// advisor, tool search, inline tools, effort/timing directives, compaction,
// Claude Threads, omitted/redacted thinking, and unknown future fields/blocks.
func ValidateClaudeUpstreamRequest(body []byte, opts ClaudePreflightOptions) error {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return newClaudePreflightError("request body must be valid JSON")
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return newClaudePreflightError("request body must be a JSON object")
	}

	modelField := root.Get("model")
	if !modelField.Exists() || modelField.Type != ojson.String || strings.TrimSpace(modelField.String()) == "" {
		return newClaudePreflightError("model must be a non-empty string")
	}
	model := strings.TrimSpace(modelField.String())

	var maxTokens int64
	hasMaxTokens := false
	if opts.FirstPartyAnthropic && !opts.CountTokens {
		if mt := root.Get("max_tokens"); mt.Exists() {
			val, ok := parsePositiveJSONInt(mt)
			if !ok {
				return newClaudePreflightError("max_tokens must be a positive integer")
			}
			maxTokens = val
			hasMaxTokens = true
		}
	}

	cacheBreakpoints := 0
	if err := validateClaudeTopLevelSystem(root.Get("system"), opts.FirstPartyAnthropic, &cacheBreakpoints); err != nil {
		return err
	}
	if opts.FirstPartyAnthropic {
		if topCC := root.Get("cache_control"); isNonNullJSON(topCC) {
			if !isValidClaudeCacheControlObject(topCC) {
				return newClaudePreflightError("cache_control must be an object with a non-empty type")
			}
			cacheBreakpoints++
		}
	}

	if err := validateClaudeTools(root.Get("tools"), opts.FirstPartyAnthropic, &cacheBreakpoints); err != nil {
		return err
	}

	toolChoiceType, err := validateClaudeToolChoice(root.Get("tool_choice"))
	if err != nil {
		return err
	}

	if opts.FirstPartyAnthropic {
		if err := validateClaudeOutputConfig("output_config", root.Get("output_config")); err != nil {
			return err
		}
	}

	if opts.FirstPartyAnthropic && !opts.CountTokens {
		if err := validateClaudeTopLevelThinking(root, toolChoiceType, hasMaxTokens, maxTokens, opts.PayloadTouchedToolChoice); err != nil {
			return err
		}
	}

	if err := validateClaudeMessages(root, model, opts, &cacheBreakpoints); err != nil {
		return err
	}

	if opts.FirstPartyAnthropic && cacheBreakpoints > claudeMaxCacheControlBreakpoints {
		return newClaudePreflightError("a maximum of %d blocks with cache_control may be provided", claudeMaxCacheControlBreakpoints)
	}

	return nil
}

func validateClaudeTopLevelSystem(system ojson.Result, firstPartyAnthropic bool, cacheBreakpoints *int) error {
	if !system.Exists() || system.Type == ojson.Null {
		return nil
	}
	if system.Type == ojson.String {
		return nil
	}
	if !system.IsArray() {
		return newClaudePreflightError("system must be a string or an array of text blocks")
	}
	for i, block := range system.Array() {
		if !block.IsObject() {
			return newClaudePreflightError("system.%d: block must be an object", i)
		}
		blockTypeField := block.Get("type")
		if !blockTypeField.Exists() || blockTypeField.Type != ojson.String || strings.TrimSpace(blockTypeField.String()) == "" {
			return newClaudePreflightError("system.%d.type: must be a non-empty string", i)
		}
		blockType := blockTypeField.String()
		if firstPartyAnthropic {
			if blockType != "text" {
				return newClaudePreflightError("system.%d.type: Input should be 'text'", i)
			}
			textField := block.Get("text")
			if !textField.Exists() || textField.Type != ojson.String {
				return newClaudePreflightError("system.%d.text: must be a string", i)
			}
			if cc := block.Get("cache_control"); isNonNullJSON(cc) {
				if !isValidClaudeCacheControlObject(cc) {
					return newClaudePreflightError("system.%d.cache_control: must be an object with a non-empty type", i)
				}
				if strings.TrimSpace(textField.String()) == "" {
					return newClaudePreflightError("system.%d: cache_control cannot be set on an empty text block", i)
				}
				*cacheBreakpoints++
			}
		}
	}
	return nil
}

func validateClaudeTools(tools ojson.Result, firstPartyAnthropic bool, cacheBreakpoints *int) error {
	if !tools.Exists() || tools.Type == ojson.Null {
		return nil
	}
	if !tools.IsArray() {
		return newClaudePreflightError("tools must be an array")
	}
	for i, tool := range tools.Array() {
		if !tool.IsObject() {
			return newClaudePreflightError("tools.%d: tool definition must be an object", i)
		}
		toolType := ""
		if tf := tool.Get("type"); tf.Exists() && tf.Type != ojson.Null {
			if tf.Type != ojson.String {
				return newClaudePreflightError("tools.%d.type: must be a string", i)
			}
			toolType = strings.TrimSpace(tf.String())
		}
		// Only untyped or "custom" tools require name and object input_schema.
		// Built-in server tools (web_search_*, web_fetch_*, code_execution_*,
		// tool_search_tool_*, advisor_*, bash_*, computer_*, text_editor_*) and
		// remote MCP toolsets (mcp_toolset) use type-specific schemas without
		// input_schema (and mcp_toolset uses mcp_server_name instead of name).
		if toolType == "" || toolType == "custom" {
			nameField := tool.Get("name")
			if !nameField.Exists() || nameField.Type != ojson.String || strings.TrimSpace(nameField.String()) == "" {
				return newClaudePreflightError("tools.%d.name: must be a non-empty string", i)
			}
			if schema := tool.Get("input_schema"); schema.Exists() && !schema.IsObject() {
				return newClaudePreflightError("tools.%d.input_schema: must be an object", i)
			}
		}
		if firstPartyAnthropic {
			if cc := tool.Get("cache_control"); isNonNullJSON(cc) {
				if !isValidClaudeCacheControlObject(cc) {
					return newClaudePreflightError("tools.%d.cache_control: must be an object with a non-empty type", i)
				}
				*cacheBreakpoints++
			}
		}
	}
	return nil
}

func validateClaudeToolChoice(toolChoice ojson.Result) (string, error) {
	if !toolChoice.Exists() || toolChoice.Type == ojson.Null {
		return "", nil
	}
	if !toolChoice.IsObject() {
		return "", newClaudePreflightError("tool_choice must be an object")
	}
	typeField := toolChoice.Get("type")
	if !typeField.Exists() || typeField.Type != ojson.String || strings.TrimSpace(typeField.String()) == "" {
		return "", newClaudePreflightError("tool_choice.type must be a non-empty string")
	}
	tcType := strings.TrimSpace(typeField.String())
	if tcType == "tool" {
		nameField := toolChoice.Get("name")
		if !nameField.Exists() || nameField.Type != ojson.String || strings.TrimSpace(nameField.String()) == "" {
			return "", newClaudePreflightError("tool_choice.name must be a non-empty string when tool_choice.type is 'tool'")
		}
	}
	return tcType, nil
}

func validateClaudeTopLevelThinking(root ojson.Result, toolChoiceType string, hasMaxTokens bool, maxTokens int64, payloadTouchedToolChoice bool) error {
	thinking := root.Get("thinking")
	if !thinking.Exists() || thinking.Type == ojson.Null {
		return nil
	}
	if !thinking.IsObject() {
		return newClaudePreflightError("thinking must be an object")
	}
	thinkingType := strings.TrimSpace(thinking.Get("type").String())
	if thinkingType == "enabled" {
		if budget := thinking.Get("budget_tokens"); budget.Exists() && budget.Type != ojson.Null {
			budgetVal, ok := parseJSONInt(budget)
			if !ok || budgetVal < claudeMinThinkingBudgetTokens {
				return newClaudePreflightError("thinking.budget_tokens must be an integer >= %d", claudeMinThinkingBudgetTokens)
			}
			if hasMaxTokens && budgetVal >= maxTokens {
				return newClaudePreflightError("max_tokens must be greater than thinking.budget_tokens")
			}
		}
	}
	if thinkingType == "enabled" || thinkingType == "adaptive" {
		if !payloadTouchedToolChoice && (toolChoiceType == "any" || toolChoiceType == "tool") {
			return newClaudePreflightError("thinking may not be enabled when tool_choice forces tool use")
		}
		if temp := root.Get("temperature"); temp.Exists() && temp.Type != ojson.Null {
			if temp.Type != ojson.Number || temp.Num != 1 {
				return newClaudePreflightError("temperature may only be set to 1 when thinking is enabled")
			}
		}
		if topP := root.Get("top_p"); topP.Exists() && topP.Type != ojson.Null {
			if topP.Type != ojson.Number || topP.Num < 0.95 || topP.Num > 1 {
				return newClaudePreflightError("top_p must be between 0.95 and 1 when thinking is enabled")
			}
		}
		if topK := root.Get("top_k"); topK.Exists() && topK.Type != ojson.Null {
			return newClaudePreflightError("top_k may not be set when thinking is enabled")
		}
	}
	return nil
}

func validateClaudeOutputConfig(path string, oc ojson.Result) error {
	if !oc.Exists() || oc.Type == ojson.Null {
		return nil
	}
	if !oc.IsObject() {
		return newClaudePreflightError("%s must be an object", path)
	}
	effort := oc.Get("effort")
	if !effort.Exists() || effort.Type == ojson.Null {
		return nil
	}
	if effort.Type != ojson.String {
		return newClaudePreflightError("%s.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'", path)
	}
	switch effort.String() {
	case "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return newClaudePreflightError("%s.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'", path)
	}
}

func validateClaudeMessages(root ojson.Result, model string, opts ClaudePreflightOptions, cacheBreakpoints *int) error {
	messagesField := root.Get("messages")
	if !messagesField.Exists() || !messagesField.IsArray() {
		return newClaudePreflightError("messages must be a non-empty array")
	}
	messages := messagesField.Array()
	if len(messages) == 0 {
		return newClaudePreflightError("messages must be a non-empty array")
	}

	isThreadContinuation := strings.TrimSpace(root.Get("thread.previous_message_id").String()) != ""

	lastNonDirectiveIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if !messages[i].IsObject() || !isClaudePreflightSystemDirectiveMessage(messages[i]) {
			lastNonDirectiveIdx = i
			break
		}
	}

	runs := make([]claudeTurnRun, 0, len(messages))

	for i, msg := range messages {
		if !msg.IsObject() {
			return newClaudePreflightError("messages.%d: message must be an object", i)
		}
		roleField := msg.Get("role")
		if !roleField.Exists() || roleField.Type != ojson.String {
			return newClaudePreflightError("messages.%d.role: must be a string", i)
		}
		roleRaw := roleField.String()

		if opts.FirstPartyAnthropic {
			if err := validateClaudeOutputConfig(fmt.Sprintf("messages.%d.output_config", i), msg.Get("output_config")); err != nil {
				return err
			}
		}

		if strings.EqualFold(strings.TrimSpace(roleRaw), "system") {
			if err := validateClaudeSystemMessageTurn(i, roleRaw, msg, opts.FirstPartyAnthropic, cacheBreakpoints); err != nil {
				return err
			}
			continue
		}

		if roleRaw != "user" && roleRaw != "assistant" {
			return newClaudePreflightError("messages.%d.role: Input should be 'user', 'assistant' or 'system'", i)
		}

		if len(runs) == 0 || runs[len(runs)-1].role != roleRaw {
			runs = append(runs, claudeTurnRun{role: roleRaw, firstMsgIdx: i})
		}
		curRun := &runs[len(runs)-1]

		content := msg.Get("content")
		if !content.Exists() || (content.Type != ojson.String && !content.IsArray()) {
			return newClaudePreflightError("messages.%d.content: must be a string or an array of content blocks", i)
		}
		if content.Type == ojson.String {
			continue
		}

		blocks := content.Array()
		if len(blocks) == 0 {
			if opts.FirstPartyAnthropic && (roleRaw != "assistant" || i != lastNonDirectiveIdx) {
				return newClaudePreflightError("messages.%d: all messages must have non-empty content except for the optional final assistant message", i)
			}
			continue
		}

		for j, block := range blocks {
			if err := validateClaudeContentBlock(i, j, roleRaw, block, model, opts, curRun, cacheBreakpoints); err != nil {
				return err
			}
		}
	}

	if opts.FirstPartyAnthropic {
		if !isThreadContinuation {
			if len(runs) == 0 || runs[0].role != "user" {
				return newClaudePreflightError(`messages: first message must use the "user" role`)
			}
		}
		if err := validateClaudeToolPairing(runs, opts.CountTokens, isThreadContinuation); err != nil {
			return err
		}
	}

	return nil
}

func validateClaudeSystemMessageTurn(idx int, roleRaw string, msg ojson.Result, firstPartyAnthropic bool, cacheBreakpoints *int) error {
	if isClaudePreflightSystemDirectiveMessage(msg) {
		return nil
	}
	content := msg.Get("content")
	if isClaudePreflightSystemContentEmpty(content) {
		return newClaudePreflightError("messages.%d: system content must contain at least one block", idx)
	}
	if idx == 0 {
		return newClaudePreflightError("messages.0: use the top-level 'system' parameter for the initial system prompt; " +
			"the directive-only form (content: [] with output_config) is accepted at any position")
	}
	if roleRaw != "system" {
		return newClaudePreflightError("messages.%d.role: Input should be 'user', 'assistant' or 'system'", idx)
	}
	if content.Type == ojson.String {
		return nil
	}
	if !content.IsArray() {
		return newClaudePreflightError("messages.%d.content: must be a string or an array of content blocks", idx)
	}
	for j, block := range content.Array() {
		if !block.IsObject() {
			return newClaudePreflightError("messages.%d.content.%d: block must be an object", idx, j)
		}
		typeField := block.Get("type")
		if !typeField.Exists() || typeField.Type != ojson.String || strings.TrimSpace(typeField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.type: must be a non-empty string", idx, j)
		}
		blockType := typeField.String()
		switch blockType {
		case "thinking", "redacted_thinking", "tool_use", "tool_result":
			return newClaudePreflightError("messages.%d.content.%d: block type %q is not allowed in system messages", idx, j, blockType)
		}
		if firstPartyAnthropic {
			if blockType == "text" {
				textField := block.Get("text")
				if !textField.Exists() || textField.Type != ojson.String {
					return newClaudePreflightError("messages.%d.content.%d.text: must be a string", idx, j)
				}
			}
			if cc := block.Get("cache_control"); isNonNullJSON(cc) {
				if !isValidClaudeCacheControlObject(cc) {
					return newClaudePreflightError("messages.%d.content.%d.cache_control: must be an object with a non-empty type", idx, j)
				}
				if blockType == "text" && strings.TrimSpace(block.Get("text").String()) == "" {
					return newClaudePreflightError("messages.%d.content.%d: cache_control cannot be set on an empty text block", idx, j)
				}
				*cacheBreakpoints++
			}
		}
	}
	return nil
}

func validateClaudeContentBlock(
	msgIdx, blockIdx int,
	role string,
	block ojson.Result,
	model string,
	opts ClaudePreflightOptions,
	run *claudeTurnRun,
	cacheBreakpoints *int,
) error {
	if !block.IsObject() {
		return newClaudePreflightError("messages.%d.content.%d: content block must be an object", msgIdx, blockIdx)
	}
	typeField := block.Get("type")
	if !typeField.Exists() || typeField.Type != ojson.String || strings.TrimSpace(typeField.String()) == "" {
		return newClaudePreflightError("messages.%d.content.%d.type: must be a non-empty string", msgIdx, blockIdx)
	}
	blockType := typeField.String()

	if opts.FirstPartyAnthropic {
		if cc := block.Get("cache_control"); isNonNullJSON(cc) {
			if blockType == "thinking" || blockType == "redacted_thinking" {
				return newClaudePreflightError("messages.%d.content.%d: cache_control cannot be set on %s blocks", msgIdx, blockIdx, blockType)
			}
			if !isValidClaudeCacheControlObject(cc) {
				return newClaudePreflightError("messages.%d.content.%d.cache_control: must be an object with a non-empty type", msgIdx, blockIdx)
			}
			if blockType == "text" && strings.TrimSpace(block.Get("text").String()) == "" {
				return newClaudePreflightError("messages.%d.content.%d: cache_control cannot be set on an empty text block", msgIdx, blockIdx)
			}
			*cacheBreakpoints++
		}
	}

	switch blockType {
	case "text":
		if opts.FirstPartyAnthropic {
			textField := block.Get("text")
			if !textField.Exists() || textField.Type != ojson.String {
				return newClaudePreflightError("messages.%d.content.%d.text: must be a string", msgIdx, blockIdx)
			}
		}
	case "thinking":
		if role != "assistant" {
			return newClaudePreflightError("messages.%d.content.%d: thinking blocks are only allowed in assistant messages", msgIdx, blockIdx)
		}
		return validateClaudeThinkingBlock(msgIdx, blockIdx, block, model, opts)
	case "redacted_thinking":
		if role != "assistant" {
			return newClaudePreflightError("messages.%d.content.%d: redacted_thinking blocks are only allowed in assistant messages", msgIdx, blockIdx)
		}
		dataField := block.Get("data")
		if !dataField.Exists() || dataField.Type != ojson.String || strings.TrimSpace(dataField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.data: must be a non-empty string", msgIdx, blockIdx)
		}
	case "tool_use":
		// Strictly exact "tool_use" only: server_tool_use and mcp_tool_use are
		// server-managed blocks that legitimately stay inside assistant turns.
		if role != "assistant" {
			return newClaudePreflightError("messages.%d.content.%d: tool_use blocks are only allowed in assistant messages", msgIdx, blockIdx)
		}
		idField := block.Get("id")
		if !idField.Exists() || idField.Type != ojson.String || strings.TrimSpace(idField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.id: must be a non-empty string", msgIdx, blockIdx)
		}
		nameField := block.Get("name")
		if !nameField.Exists() || nameField.Type != ojson.String || strings.TrimSpace(nameField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.name: must be a non-empty string", msgIdx, blockIdx)
		}
		inputField := block.Get("input")
		if !inputField.Exists() || !inputField.IsObject() {
			return newClaudePreflightError("messages.%d.content.%d.input: must be an object", msgIdx, blockIdx)
		}
		id := idField.String()
		if run.toolUseSet == nil {
			run.toolUseSet = make(map[string]struct{}, 2)
		}
		if opts.FirstPartyAnthropic {
			if _, dup := run.toolUseSet[id]; dup {
				return newClaudePreflightError("messages.%d.content.%d: duplicate tool_use id %q", msgIdx, blockIdx, id)
			}
		}
		run.toolUseSet[id] = struct{}{}
		run.toolUses = append(run.toolUses, claudeToolIDRef{id: id, msgIdx: msgIdx, blockIdx: blockIdx})
	case "tool_result":
		// Strictly exact "tool_result" only: web_search_tool_result, mcp_tool_result,
		// advisor_tool_result, tool_search_tool_result, code_execution_tool_result,
		// etc. are server-managed blocks that legitimately appear inside assistant turns.
		if role != "user" {
			return newClaudePreflightError("messages.%d.content.%d: tool_result blocks are only allowed in user messages", msgIdx, blockIdx)
		}
		idField := block.Get("tool_use_id")
		if !idField.Exists() || idField.Type != ojson.String || strings.TrimSpace(idField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.tool_use_id: must be a non-empty string", msgIdx, blockIdx)
		}
		if err := validateClaudeToolResultContent(msgIdx, blockIdx, block.Get("content")); err != nil {
			return err
		}
		id := idField.String()
		if run.toolResultSet == nil {
			run.toolResultSet = make(map[string]struct{}, 2)
		}
		if opts.FirstPartyAnthropic {
			if _, dup := run.toolResultSet[id]; dup {
				return newClaudePreflightError("messages.%d.content.%d: duplicate tool_result for tool_use_id %q", msgIdx, blockIdx, id)
			}
		}
		run.toolResultSet[id] = struct{}{}
		run.toolResults = append(run.toolResults, claudeToolIDRef{id: id, msgIdx: msgIdx, blockIdx: blockIdx})
	}
	return nil
}

func validateClaudeToolResultContent(msgIdx, blockIdx int, content ojson.Result) error {
	if !content.Exists() || content.Type == ojson.Null || content.Type == ojson.String {
		return nil
	}
	if !content.IsArray() {
		return newClaudePreflightError("messages.%d.content.%d.content: must be a string or an array of content blocks", msgIdx, blockIdx)
	}
	for k, item := range content.Array() {
		if !item.IsObject() {
			return newClaudePreflightError("messages.%d.content.%d.content.%d: block must be an object", msgIdx, blockIdx, k)
		}
		typeField := item.Get("type")
		if !typeField.Exists() || typeField.Type != ojson.String || strings.TrimSpace(typeField.String()) == "" {
			return newClaudePreflightError("messages.%d.content.%d.content.%d.type: must be a non-empty string", msgIdx, blockIdx, k)
		}
	}
	return nil
}

func validateClaudeThinkingBlock(msgIdx, blockIdx int, block ojson.Result, model string, opts ClaudePreflightOptions) error {
	sigField := block.Get("signature")
	if sigField.Exists() && sigField.Type == ojson.String && sigcompat.IsCodexCommentarySignatureMarker(sigField.String()) {
		return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
	}
	if !opts.FirstPartyAnthropic {
		return nil
	}

	// On api.anthropic.com, thinking must be a string (empty "" is valid for
	// thinking.display="omitted" and redact-thinking-2026-02-12).
	thinkingField := block.Get("thinking")
	if !thinkingField.Exists() || thinkingField.Type != ojson.String {
		return newClaudePreflightError("messages.%d.content.%d.thinking: must be a string", msgIdx, blockIdx)
	}
	thinkingText := thinkingField.String()

	if !sigField.Exists() || sigField.Type != ojson.String {
		return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
	}
	rawSig := sigField.String()
	if rawSig == "" || len(rawSig) > sigcompat.MaxClaudeThinkingSignatureLen || hasInvalidClaudeSignatureChars(rawSig) {
		return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
	}

	checkClassicThinkingHash := false
	switch rawSig[0] {
	case 'E':
		decoded, errDecode := claudeStrictBase64.DecodeString(rawSig)
		if errDecode != nil || len(decoded) == 0 {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		tree, errInspect := sigcompat.InspectClaudeSignaturePayload(decoded, 1)
		if errInspect != nil || tree.ChannelID == 0 {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		// api.anthropic.com only accepts infra_default (Field 2 absent);
		// Bedrock (1 / infra_aws), Vertex/Antigravity (2 / infra_google), and
		// unknown non-default infrastructures always fail on first-party Anthropic.
		if tree.Field2 != nil {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		if !claudeEFormHasCryptoPayload(decoded) {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		// Classic E-form channels (11, 12) bind SHA-384(thinking) directly in
		// container field 4. Newer channel_id >= 16 models may carry summarized or
		// omitted display text, so text-hash checking stays restricted to classic
		// channels on native Claude pass-through.
		checkClassicThinkingHash = opts.NativeClaudeSource && (tree.ChannelID == 11 || tree.ChannelID == 12)
	case 'C':
		if decoded, errDecode := claudeStrictBase64.DecodeString(rawSig); errDecode != nil || len(decoded) == 0 {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		info, errInspect := sigcompat.InspectClaudeCAISSignature(rawSig)
		if errInspect != nil || info.ChannelID == 0 || info.SignatureLen < claudeMinEFormCryptoBytesLen {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
		if info.Infrastructure != nil {
			return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
		}
	default:
		// Rejects Antigravity R/Q wrappers, GPT Fernet (gAAAA), Gemini (A), SWE,
		// Kimi, Meta, Grok, and arbitrary non-Anthropic signatures.
		return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
	}

	cacheScope := ClaudeThinkingSignatureCacheScope(opts.CacheScope, model)
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(rawSig, thinkingText, checkClassicThinkingHash, cacheScope); !ok {
		return newClaudePreflightError("messages.%d.content.%d: Invalid `signature` in `thinking` block", msgIdx, blockIdx)
	}

	return nil
}

func validateClaudeToolPairing(runs []claudeTurnRun, countTokens, isThreadContinuation bool) error {
	for idx, run := range runs {
		if run.role == "assistant" && len(run.toolUses) > 0 {
			if idx == len(runs)-1 && countTokens {
				continue
			}
			if idx+1 >= len(runs) || runs[idx+1].role != "user" {
				ids := make([]string, 0, len(run.toolUses))
				for _, tu := range run.toolUses {
					ids = append(ids, tu.id)
				}
				return newClaudePreflightError(
					"messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %s",
					run.toolUses[0].msgIdx, strings.Join(ids, ", "),
				)
			}
			nextRun := runs[idx+1]
			var missing []string
			for _, tu := range run.toolUses {
				if _, matched := nextRun.toolResultSet[tu.id]; !matched {
					missing = append(missing, tu.id)
				}
			}
			if len(missing) > 0 {
				return newClaudePreflightError(
					"messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %s",
					run.toolUses[0].msgIdx, strings.Join(missing, ", "),
				)
			}
		}

		if run.role == "user" && len(run.toolResults) > 0 {
			if idx == 0 && isThreadContinuation {
				continue
			}
			if idx == 0 || runs[idx-1].role != "assistant" {
				tr := run.toolResults[0]
				return newClaudePreflightError(
					"messages.%d.content.%d: unexpected `tool_use_id` found in `tool_result` blocks: %s",
					tr.msgIdx, tr.blockIdx, tr.id,
				)
			}
			prevRun := runs[idx-1]
			for _, tr := range run.toolResults {
				if _, matched := prevRun.toolUseSet[tr.id]; !matched {
					return newClaudePreflightError(
						"messages.%d.content.%d: unexpected `tool_use_id` found in `tool_result` blocks: %s",
						tr.msgIdx, tr.blockIdx, tr.id,
					)
				}
			}
		}
	}
	return nil
}

// claudeEFormHasCryptoPayload verifies that a decoded 0x12 E-form signature
// carries cryptographic signature/hash bytes (>= 16 bytes) inside either the
// channel block (e.g. Field 5 ECDSA signature) or the container (e.g. Field 4
// SHA-384 / Field 5 signature/metadata), rejecting stripped/minimal stub protobufs.
func claudeEFormHasCryptoPayload(decoded []byte) bool {
	var container []byte
	for off := 0; off < len(decoded); {
		num, typ, n := protowire.ConsumeTag(decoded[off:])
		if n < 0 {
			return false
		}
		off += n
		valLen := protowire.ConsumeFieldValue(num, typ, decoded[off:])
		if valLen < 0 {
			return false
		}
		if num == 2 && typ == protowire.BytesType {
			val, m := protowire.ConsumeBytes(decoded[off : off+valLen])
			if m < 0 {
				return false
			}
			container = val
		}
		off += valLen
	}
	if len(container) == 0 {
		return false
	}

	var channelBlock []byte
	for off := 0; off < len(container); {
		num, typ, n := protowire.ConsumeTag(container[off:])
		if n < 0 {
			return false
		}
		off += n
		valLen := protowire.ConsumeFieldValue(num, typ, container[off:])
		if valLen < 0 {
			return false
		}
		if typ == protowire.BytesType {
			val, m := protowire.ConsumeBytes(container[off : off+valLen])
			if m < 0 {
				return false
			}
			if num == 1 {
				channelBlock = val
			} else if len(val) >= claudeMinEFormCryptoBytesLen {
				return true
			}
		}
		off += valLen
	}
	for off := 0; off < len(channelBlock); {
		num, typ, n := protowire.ConsumeTag(channelBlock[off:])
		if n < 0 {
			return false
		}
		off += n
		valLen := protowire.ConsumeFieldValue(num, typ, channelBlock[off:])
		if valLen < 0 {
			return false
		}
		if typ == protowire.BytesType && num != 6 && num != 8 && num != 11 {
			val, m := protowire.ConsumeBytes(channelBlock[off : off+valLen])
			if m < 0 {
				return false
			}
			if len(val) >= claudeMinEFormCryptoBytesLen {
				return true
			}
		}
		off += valLen
	}
	return false
}

func hasInvalidClaudeSignatureChars(sig string) bool {
	for i := 0; i < len(sig); i++ {
		b := sig[i]
		if b <= 0x20 || b == 0x7f || b == '#' {
			return true
		}
	}
	return false
}

func isNonNullJSON(res ojson.Result) bool {
	return res.Exists() && res.Type != ojson.Null
}

func isValidClaudeCacheControlObject(cc ojson.Result) bool {
	if !cc.IsObject() {
		return false
	}
	t := cc.Get("type")
	return t.Exists() && t.Type == ojson.String && strings.TrimSpace(t.String()) != ""
}

func parseJSONInt(res ojson.Result) (int64, bool) {
	if !res.Exists() || res.Type != ojson.Number {
		return 0, false
	}
	if math.IsNaN(res.Num) || math.IsInf(res.Num, 0) || math.Trunc(res.Num) != res.Num {
		return 0, false
	}
	raw := strings.TrimSpace(res.Raw)
	if strings.ContainsAny(raw, ".eE") {
		return int64(res.Num), float64(int64(res.Num)) == res.Num
	}
	return res.Int(), true
}

func parsePositiveJSONInt(res ojson.Result) (int64, bool) {
	val, ok := parseJSONInt(res)
	if !ok || val <= 0 {
		return 0, false
	}
	return val, true
}

// ValidateClaudeSystemMessages validates only the {"role":"system"} message
// placement and non-empty-content invariants on a Claude messages payload.
// It shares the exact same rules used by ValidateClaudeUpstreamRequest.
func ValidateClaudeSystemMessages(payload []byte) error {
	messages := ojson.GetBytesNoCopy(payload, "messages")
	if !messages.IsArray() {
		return nil
	}
	var validationErr error
	idx := 0
	messages.ForEach(func(_, message ojson.Result) bool {
		defer func() { idx++ }()
		if !message.IsObject() {
			return true
		}
		roleField := message.Get("role")
		if !roleField.Exists() || roleField.Type != ojson.String {
			return true
		}
		roleRaw := roleField.String()
		if !strings.EqualFold(strings.TrimSpace(roleRaw), "system") {
			return true
		}
		if err := validateClaudeSystemMessageTurn(idx, roleRaw, message, false, nil); err != nil {
			validationErr = err
			return false
		}
		return true
	})
	return validationErr
}

// IsClaudeSystemDirectiveMessage reports whether message is an Anthropic
// directive-only system turn (role "system", empty array content, and a
// non-empty output_config), which Anthropic accepts at any position.
func IsClaudeSystemDirectiveMessage(message ojson.Result) bool {
	return isClaudePreflightSystemDirectiveMessage(message)
}

func isClaudePreflightSystemDirectiveMessage(message ojson.Result) bool {
	content := message.Get("content")
	return message.Get("role").String() == "system" &&
		hasNonEmptyClaudePreflightOutputConfig(message.Get("output_config")) &&
		content.IsArray() && len(content.Array()) == 0
}

func hasNonEmptyClaudePreflightOutputConfig(outputConfig ojson.Result) bool {
	if !outputConfig.Exists() || !outputConfig.IsObject() {
		return false
	}
	hasDirective := false
	outputConfig.ForEach(func(_, val ojson.Result) bool {
		switch val.Type {
		case ojson.Null:
			return true
		case ojson.String:
			if strings.TrimSpace(val.String()) != "" {
				hasDirective = true
				return false
			}
		case ojson.JSON:
			if (val.IsObject() && len(val.Map()) > 0) || (val.IsArray() && len(val.Array()) > 0) {
				hasDirective = true
				return false
			}
		default:
			hasDirective = true
			return false
		}
		return true
	})
	return hasDirective
}

func isClaudePreflightSystemContentEmpty(content ojson.Result) bool {
	if !content.Exists() || content.Type == ojson.Null {
		return true
	}
	if content.IsArray() {
		return len(content.Array()) == 0
	}
	if content.Type == ojson.String {
		return strings.TrimSpace(content.String()) == ""
	}
	return false
}
