package service

import (
	"encoding/json"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"net/http"
	"strings"
)

func hasThinkingPayloadForRetry(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	if gjson.GetBytes(body, "thinking").Exists() {
		return true
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, message gjson.Result) bool {
		content := message.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			typ := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
			if typ == "thinking" || typ == "redacted_thinking" {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

func hasSignatureSensitivePayloadForRetry(body []byte) bool {
	if hasThinkingPayloadForRetry(body) {
		return true
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, message gjson.Result) bool {
		content := message.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			typ := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
			if typ == "tool_use" || typ == "tool_result" {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

func preserveGatewayErrorFrame(c *gin.Context, errType, message string) {
	if IsAnthropicMessagesRequest(c) && gatewaySSEStarted(c) {
		PreserveOpsErrorResponse(c, AnthropicErrorWithCodeAndRequestID(errType, "", message, ""), "event:error\ndata:")
	}
}

func anthropicStreamIsPing(eventName, data string) bool {
	return strings.EqualFold(eventName, "ping") || gjson.Get(data, "type").String() == "ping"
}

func rewriteWireCacheCreationJSON(usageObj map[string]any, target string, hasCompaction bool) bool {
	changed := rewriteCacheCreationJSON(usageObj, target)
	if hasCompaction {
		entries, _ := usageObj["iterations"].([]any)
		for _, entry := range entries {
			row, _ := entry.(map[string]any)
			changed = rewriteCacheCreationJSON(row, target) || changed
		}
	}
	return changed
}

func rewriteResponseCacheTTL(body []byte, usagePath, target string) []byte {
	node := gjson.GetBytes(body, usagePath)
	if !node.IsObject() {
		return body
	}
	decoder := json.NewDecoder(strings.NewReader(node.Raw))
	decoder.UseNumber()
	var raw map[string]any
	if decoder.Decode(&raw) != nil || !rewriteCacheCreationJSON(raw, target) {
		return body
	}
	// Set the individual counters so the upstream object's order and other
	// fields retain their original wire representation.
	creation, _ := raw["cache_creation"].(map[string]any)
	for _, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens", "ephemeral_30m_input_tokens", "ephemeral_12h_input_tokens"} {
		if value, ok := creation[key]; ok {
			body, _ = sjson.SetBytes(body, usagePath+".cache_creation."+key, value)
		}
	}
	for _, details := range []string{"input_tokens_details", "prompt_tokens_details"} {
		for _, ttl := range []string{"ttl_30m_tokens", "ttl_12h_tokens"} {
			field := details + ".cache_write_tokens_details." + ttl
			if n, _ := claudeCount(node.Get(field)); n > 0 {
				body, _ = sjson.SetBytes(body, usagePath+"."+field, 0)
			}
		}
	}
	return body
}

func responseUsesCompactionBeta(c *gin.Context, resp *http.Response) bool {
	req := resp.Request
	if req == nil && c != nil {
		req = c.Request
	}
	if req == nil {
		return false
	}
	for name, values := range req.Header {
		if strings.EqualFold(name, "anthropic-beta") {
			for _, value := range values {
				if containsBetaToken(value, claude.BetaCompact) {
					return true
				}
			}
		}
	}
	return false
}
