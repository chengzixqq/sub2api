package service

import (
	"bytes"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
)

// CleanGeminiNativeThoughtSignatures 从 Gemini 原生 API 请求中替换 protocol-level part 的 thoughtSignature 字段为 dummy 签名，
// 以避免跨账号签名验证错误。
//
// 保持严格协议边界：仅清理 contents[].parts[] 和 cachedContent.parts[]（或系统指令 parts）中的 thoughtSignature，
// 绝不触碰 user functionCall.args 内部的参数数据、metadata 或其他非协议 part 字段。
// 使用 UseNumber() 保持完整的 JSON 数字精度（例如 > 2^53 的大整数 9007199254740993）。
// 如果未检测到需要替换的协议签名，直接返回原始 bytes（no-op 零开销与零字节抖动）。
func CleanGeminiNativeThoughtSignatures(body []byte) []byte {
	if len(body) == 0 {
		return body
	}

	// 快速检查：如果完全不含 "thoughtSignature"，直接返回原始字节
	if !bytes.Contains(body, []byte(`"thoughtSignature"`)) {
		return body
	}
	if !json.Valid(body) {
		return body
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var data map[string]any
	if err := decoder.Decode(&data); err != nil {
		// 如果解析失败，返回原始 body
		return body
	}

	modified := cleanGeminiProtocolThoughtSignatures(data)
	if !modified {
		return body
	}

	// 重新序列化
	result, err := json.Marshal(data)
	if err != nil {
		return body
	}

	return result
}

// cleanGeminiProtocolThoughtSignatures 仅在 Gemini 协议定义的 parts 数组中替换 thoughtSignature
func cleanGeminiProtocolThoughtSignatures(root map[string]any) bool {
	modified := false

	// 1. contents[].parts[]
	if contents, ok := root["contents"].([]any); ok {
		for _, c := range contents {
			if contentMap, ok := c.(map[string]any); ok {
				if cleanPartsThoughtSignatures(contentMap) {
					modified = true
				}
			}
		}
	}

	// 2. cachedContent.parts[] / cached_content.parts[] / cachedContent.contents[].parts[]
	for _, ccKey := range []string{"cachedContent", "cached_content"} {
		if ccVal, ok := root[ccKey].(map[string]any); ok {
			if cleanPartsThoughtSignatures(ccVal) {
				modified = true
			}
			if contents, ok := ccVal["contents"].([]any); ok {
				for _, c := range contents {
					if contentMap, ok := c.(map[string]any); ok {
						if cleanPartsThoughtSignatures(contentMap) {
							modified = true
						}
					}
				}
			}
		}
	}

	// 3. systemInstruction.parts[] / system_instruction.parts[]
	for _, siKey := range []string{"systemInstruction", "system_instruction"} {
		if siVal, ok := root[siKey].(map[string]any); ok {
			if cleanPartsThoughtSignatures(siVal) {
				modified = true
			}
		}
	}

	return modified
}

// cleanPartsThoughtSignatures 遍历 map 中的 "parts" 列表，仅替换 part 结构本身的 "thoughtSignature"
func cleanPartsThoughtSignatures(parent map[string]any) bool {
	parts, ok := parent["parts"].([]any)
	if !ok || len(parts) == 0 {
		return false
	}

	modified := false
	for _, p := range parts {
		partMap, ok := p.(map[string]any)
		if !ok || partMap == nil {
			continue
		}

		if sigVal, exists := partMap["thoughtSignature"]; exists {
			// 如果已经是 dummy 签名，无需替换
			if str, ok := sigVal.(string); !ok || str != antigravity.DummyThoughtSignature {
				partMap["thoughtSignature"] = antigravity.DummyThoughtSignature
				modified = true
			}
		}
	}

	return modified
}
