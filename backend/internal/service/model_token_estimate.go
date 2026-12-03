package service

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

// EstimateFailurePromptTokensForModel uses the upstream attempt's model. The
// wire shape selects the parser independently of the provider vocabulary.
func EstimateFailurePromptTokensForModel(platform, model string, body []byte) int {
	if len(body) == 0 || len(body) > maxEstimableBodyBytes {
		return 0
	}
	name := tokenModelName(model)
	countText := estimateCalibratedText
	if strings.HasPrefix(name, "claude-") || isOpenAITokenModel(name) {
		countText = func(text string) int { return countStreamPrefix(text, name) }
	}
	req := gjson.Parse(openAIWSPayloadStringView(body))
	if req.Get("contents").IsArray() || req.Get("systemInstruction").Exists() {
		if strings.HasPrefix(name, "claude-") {
			n, err := estimateClaudeGeminiPrompt(body, name, maxEstimableTextBytes)
			if err != nil {
				return 0
			}
			return n
		}
		return estimateGeminiTextParts(body, countText, maxEstimableTextBytes)
	}
	fallback := func() int {
		return estimateFallbackTextWith(body, countText)
	}
	var n int
	var err error
	switch {
	case req.Get("input").Exists():
		var in openAIInputTokensCountRequest
		if err = json.Unmarshal(body, &in); err == nil {
			in.Model = name
			n, err = estimateRoutedResponses(in)
		}
	case req.Get("messages").IsArray() && (req.Get("model").Str != "" || model != ""):
		switch {
		case hasChatSpecificFields(req):
			n, err = estimateChatPrompt(body, name)
		case strings.HasPrefix(name, "claude-"):
			n, err = estimateClaudePrompt(body, model, maxEstimableTextBytes)
		default:
			n, err = estimateAnthropicWithTiktoken(body, name, true)
		}
	case platform == PlatformGemini || platform == PlatformAntigravity:
		return 0
	default:
		return fallback()
	}
	if errors.Is(err, errEstimateTooLarge) {
		return 0
	}
	if err != nil {
		return fallback()
	}
	return max(0, n)
}

func hasChatSpecificFields(req gjson.Result) bool {
	if req.Get("tools.0.function").Exists() || req.Get("functions").Exists() {
		return true
	}
	found := false
	req.Get("messages").ForEach(func(_, m gjson.Result) bool {
		role := m.Get("role").Str
		found = role == "system" || role == "developer" || role == "tool" || role == "function" || m.Get("tool_calls").Exists() || m.Get("function_call").Exists() || m.Get("content.#(type==image_url)").Exists()
		return !found
	})
	return found
}

func estimateChatPrompt(body []byte, model string) (int, error) {
	var chat apicompat.ChatCompletionsRequest
	if err := json.Unmarshal(body, &chat); err != nil {
		return 0, err
	}
	res, err := apicompat.ChatCompletionsToResponses(&chat)
	if err != nil {
		return 0, err
	}
	return estimateRoutedResponses(openAIInputTokensCountRequest{Model: model, Instructions: res.Instructions, Input: res.Input, Tools: res.Tools, ToolChoice: res.ToolChoice})
}

func estimateRoutedResponses(req openAIInputTokensCountRequest) (int, error) {
	if strings.HasPrefix(tokenModelName(req.Model), "claude-") {
		return estimateClaudeResponses(req, maxEstimableTextBytes)
	}
	return estimateBoundedOpenAIInput(req)
}

func estimateClaudeResponses(req openAIInputTokensCountRequest, textLimit int) (int, error) {
	res := apicompat.ResponsesRequest{Model: req.Model, Input: req.Input, Tools: req.Tools, ToolChoice: req.ToolChoice, Instructions: req.Instructions}
	msg, err := apicompat.ResponsesToAnthropicRequest(&res)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return 0, err
	}
	return estimateClaudePrompt(body, req.Model, textLimit)
}

type limitedInputCounter struct {
	textTokenCounter
	remaining int
}

func (c *limitedInputCounter) Count(text string) (int, error) {
	if len(text) > c.remaining {
		return 0, errEstimateTooLarge
	}
	c.remaining -= len(text)
	return c.textTokenCounter.Count(text)
}

func estimateBoundedOpenAIInput(req openAIInputTokensCountRequest) (int, error) {
	codec, err := openAIInputTokensCounterForModel(req.Model)
	if err != nil {
		return 0, err
	}
	return countOpenAIInputTokens(req, &limitedInputCounter{textTokenCounter: codec, remaining: maxEstimableTextBytes})
}
