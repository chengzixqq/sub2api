package service

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/gemini"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// claudeThinkingIntent 是 Anthropic 请求体里与思考相关的意图。
type claudeThinkingIntent struct {
	thinkingType string // enabled / adaptive / disabled / 空
	tier         string
	budgetTokens json.RawMessage
}

// parseClaudeThinkingIntent 保留显式预算的 JSON 数值，并读取独立的 effort 控制。
func parseClaudeThinkingIntent(claudeBody []byte) claudeThinkingIntent {
	intent := claudeThinkingIntent{
		thinkingType: strings.ToLower(strings.TrimSpace(gjson.GetBytes(claudeBody, "thinking.type").String())),
	}
	intent.tier = gjson.GetBytes(claudeBody, "output_config.effort").String()
	switch intent.tier {
	case "none", "minimal":
		intent.tier = "minimal"
	case "max":
		intent.tier = "high"
	}
	if budget := gjson.GetBytes(claudeBody, "thinking.budget_tokens"); budget.Exists() {
		intent.budgetTokens = json.RawMessage(budget.Raw)
	}
	return intent
}

// claudeRequestEnablesThinking 判断 Anthropic 请求是否开启了思考输出。
func claudeRequestEnablesThinking(claudeBody []byte) bool {
	switch parseClaudeThinkingIntent(claudeBody).thinkingType {
	case "enabled", "adaptive":
		return true
	default:
		return false
	}
}

// applyGeminiCompatThinkingConfig 把兼容入口（Anthropic 形态请求体）的思考意图写进转换后的
// Gemini 请求 generationConfig.thinkingConfig。includeThoughts 为 true 时要求上游返回
// 思考摘要（thought=true 的 part）；思考被关闭（预算为 0）时不要求。
func applyGeminiCompatThinkingConfig(geminiReq, claudeBody []byte, upstreamModel string, includeThoughts bool) ([]byte, error) {
	param := gemini.ThinkingParameterForModel(upstreamModel)
	intent := parseClaudeThinkingIntent(claudeBody)
	if gjson.GetBytes(claudeBody, "thinking").Exists() {
		switch intent.thinkingType {
		case "enabled", "adaptive", "disabled":
		default:
			return nil, &antigravity.UnsupportedThinkingControlError{Field: "thinking.type=" + intent.thinkingType}
		}
	}
	for _, field := range []string{"thinking.display", "thinking.block_binding"} {
		if gjson.GetBytes(claudeBody, field).Exists() {
			return nil, &antigravity.UnsupportedThinkingControlError{Field: field}
		}
	}
	if effort := gjson.GetBytes(claudeBody, "output_config.effort"); effort.Exists() && (effort.Type != gjson.String || effort.String() == "") {
		return nil, &antigravity.UnsupportedThinkingControlError{Field: "output_config.effort"}
	}
	if intent.thinkingType == "disabled" && intent.budgetTokens != nil {
		return nil, &antigravity.UnsupportedThinkingControlError{Field: "thinking.budget_tokens with disabled thinking"}
	}
	if param == gemini.ThinkingParameterNone {
		if intent.thinkingType != "" || intent.tier != "" || intent.budgetTokens != nil {
			return nil, &antigravity.UnsupportedThinkingControlError{Field: "thinking controls for " + upstreamModel}
		}
		return geminiReq, nil
	}
	if intent.tier != "" && (intent.budgetTokens != nil || intent.thinkingType == "disabled") {
		return nil, &antigravity.UnsupportedThinkingControlError{Field: "output_config.effort together with a thinking budget or disabled thinking"}
	}
	out := geminiReq
	thinkingOff := intent.thinkingType == "disabled"
	switch {
	case thinkingOff:
		out = setGeminiThinkingField(out, "thinkingBudget", 0)
	case intent.budgetTokens != nil:
		out = setGeminiThinkingField(out, "thinkingBudget", intent.budgetTokens)
	case intent.tier != "" && param == gemini.ThinkingParameterLevel:
		out = setGeminiThinkingField(out, "thinkingLevel", intent.tier)
	case intent.tier != "":
		budget, ok := gemini.ThinkingBudgetForEffort(upstreamModel, intent.tier)
		if !ok {
			return nil, &antigravity.UnsupportedThinkingControlError{Field: "output_config.effort=" + intent.tier}
		}
		out = setGeminiThinkingField(out, "thinkingBudget", budget)
		thinkingOff = budget == 0
	}
	if includeThoughts && !thinkingOff {
		out = setGeminiThinkingField(out, "includeThoughts", true)
	}
	return out, nil
}

func setGeminiThinkingField(body []byte, field string, value any) []byte {
	updated, err := sjson.SetBytes(body, "generationConfig.thinkingConfig."+field, value)
	if err != nil {
		return body
	}
	return updated
}

// isGeminiThoughtPart 判断响应 part 是否为思考摘要。
func isGeminiThoughtPart(part map[string]any) bool {
	thought, _ := part["thought"].(bool)
	return thought
}

// dropClaudeHistoryThinkingBlocks 删除 Anthropic 请求历史消息里的 thinking/redacted_thinking 块，
// 只含思考块的消息整条删除；与 convertClaudeMessagesToGeminiContents 的取舍一致，供签名降级
// 重试在把思考块改写成正文之前使用。
func dropClaudeHistoryThinkingBlocks(claudeBody []byte) []byte {
	var req map[string]any
	if err := json.Unmarshal(claudeBody, &req); err != nil {
		return claudeBody
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		return claudeBody
	}
	changed := false
	kept := make([]any, 0, len(messages))
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			kept = append(kept, m)
			continue
		}
		blocks, ok := mm["content"].([]any)
		if !ok {
			kept = append(kept, m)
			continue
		}
		filtered := make([]any, 0, len(blocks))
		for _, block := range blocks {
			if bm, ok := block.(map[string]any); ok {
				if bt, _ := bm["type"].(string); bt == "thinking" || bt == "redacted_thinking" {
					continue
				}
			}
			filtered = append(filtered, block)
		}
		if len(filtered) == len(blocks) {
			kept = append(kept, m)
			continue
		}
		// 原消息是多块，转换器会过滤空白正文块；删掉思考块后同样过滤，避免剩下的单块空白正文被原样发出。
		nonBlank := filtered[:0]
		for _, block := range filtered {
			if bm, ok := block.(map[string]any); ok {
				if bt, _ := bm["type"].(string); bt == "text" {
					if text, _ := bm["text"].(string); strings.TrimSpace(text) == "" {
						continue
					}
				}
			}
			nonBlank = append(nonBlank, block)
		}
		filtered = nonBlank
		changed = true
		if len(filtered) == 0 {
			continue
		}
		mm["content"] = filtered
		kept = append(kept, mm)
	}
	if !changed {
		return claudeBody
	}
	req["messages"] = kept
	out, err := json.Marshal(req)
	if err != nil {
		return claudeBody
	}
	return out
}

// dropChatReasoningContentParts 删除 Chat Completions assistant 消息 content 数组里
// type 为 thinking/reasoning 的部分；字符串形态的 content 原样返回。
func dropChatReasoningContentParts(content json.RawMessage) json.RawMessage {
	if !bytes.HasPrefix(bytes.TrimSpace(content), []byte("[")) {
		return content
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return content
	}
	kept := make([]json.RawMessage, 0, len(parts))
	for _, part := range parts {
		switch gjson.GetBytes(part, "type").String() {
		case "thinking", "reasoning":
			continue
		}
		kept = append(kept, part)
	}
	if len(kept) == len(parts) {
		return content
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return content
	}
	return out
}

// nextGeminiSignatureRetryRequest skips stages that do not change the actual
// upstream request. Both stages drop history thinking and retain client thinking
// parameters; the existing tool-downgrade switch gates the second stage.
func nextGeminiSignatureRetryRequest(originalClaudeBody, currentGeminiReq []byte, originalModel, mappedModel string, includeThoughts bool, stage int, toolDowngradeEnabled bool) ([]byte, int, string, error) {
	source := dropClaudeHistoryThinkingBlocks(originalClaudeBody)
	for stage < 2 {
		if stage > 0 && !toolDowngradeEnabled {
			break
		}
		stage++
		name := "thinking-only"
		stripped := FilterThinkingBlocksForRetry(source, originalModel)
		if stage == 2 {
			name = "thinking+tools"
			stripped = FilterSignatureSensitiveBlocksForRetry(source, originalModel)
		}
		next, err := convertClaudeMessagesToGeminiGenerateContent(stripped, mappedModel)
		if err != nil {
			return nil, stage, name, err
		}
		next = ensureGeminiFunctionCallThoughtSignatures(next)
		next, err = applyGeminiCompatThinkingConfig(next, originalClaudeBody, mappedModel, includeThoughts)
		if err != nil {
			return nil, stage, name, err
		}
		var before, after any
		if json.Unmarshal(currentGeminiReq, &before) == nil && json.Unmarshal(next, &after) == nil && reflect.DeepEqual(before, after) {
			continue
		}
		return next, stage, name, nil
	}
	return nil, stage, "", nil
}
