package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/tidwall/gjson"
)

var errEstimateTooLarge = errors.New("token estimate exceeds text limit")

type claudePromptCounter struct {
	rules         claudetok.MessageRules
	bytes, tokens int
	textLimit     int
}

func (c *claudePromptCounter) chargeBytes(text string) error {
	c.bytes += len(text)
	if c.bytes > c.textLimit {
		return errEstimateTooLarge
	}
	return nil
}

func (c *claudePromptCounter) addText(text string) error {
	return c.addRoleText("", text)
}

func (c *claudePromptCounter) addRoleText(role, text string) error {
	if err := c.chargeBytes(text); err != nil {
		return err
	}
	n, err := claudetok.CountText(c.rules.Text(role, text), c.rules.Family)
	c.tokens += n
	return err
}

func (c *claudePromptCounter) addJSON(value gjson.Result) error {
	text, err := compactOpenAIInputTokensJSON(json.RawMessage(value.Raw))
	if err != nil {
		return err
	}
	return c.addText(text)
}

// Preserve the media contribution of Anthropic-to-Responses estimation: one
// part plus its URL or data URI header in o200k. Document blocks do not
// contribute text in that converter. Inline binary data is never tokenized.
func (c *claudePromptCounter) addImage(source gjson.Result) error {
	url := source.Get("url").String()
	if source.Get("type").Str != "url" {
		if !rawJSONView(source.Raw).field("data").hasString() {
			return nil
		}
		media := source.Get("media_type").Str
		if media == "" {
			media = "image/png"
		}
		url = "data:" + media + ";base64"
	}
	text := estimateOpenAIInputImageText(url)
	if text == "" {
		return nil
	}
	if err := c.chargeBytes(text); err != nil {
		return err
	}
	codec, err := openAIInputTokensCounterForModel("")
	if err != nil {
		return err
	}
	n, err := codec.Count(text)
	c.tokens += openAIResponsesContentPartOverhead + n
	return err
}

func (c *claudePromptCounter) content(role string, value gjson.Result, inToolResult bool) error {
	if value.Type == gjson.String {
		return c.addRoleText(role, value.Str)
	}
	if !value.IsArray() {
		return fmt.Errorf("expected %s content string or blocks", role)
	}
	var err error
	var text strings.Builder
	flush := func() error {
		if text.Len() == 0 {
			return nil
		}
		s := text.String()
		text.Reset()
		return c.addRoleText(role, s)
	}
	value.ForEach(func(_, block gjson.Result) bool {
		kind := block.Get("type").Str
		if kind == "text" {
			part := block.Get("text").Str
			if len(part) > c.textLimit-c.bytes-text.Len() {
				err = errEstimateTooLarge
				return false
			}
			_, _ = text.WriteString(part) // strings.Builder always returns a nil error.
			return true
		}
		if err = flush(); err != nil {
			return false
		}
		switch kind {
		case "thinking":
			err = c.addText(block.Get("thinking").Str)
		case "tool_use":
			err = c.addJSON(block.Get("input"))
		case "tool_result":
			if inToolResult {
				err = errors.New("nested tool_result")
				return false
			}
			if result := block.Get("content"); result.Exists() {
				err = c.content(role, result, true)
			}
		case "image":
			err = c.addImage(block.Get("source"))
		}
		return err == nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// A single user frame is measured by ctok. In a conversation we assume one
// such frame per user/assistant message and one for a nonempty system prompt.
// Tool definitions and tool inputs contribute their compact JSON separately.
func estimateClaudePrompt(body []byte, model string, textLimit int) (int, error) {
	if !gjson.ValidBytes(body) {
		return 0, errors.New("invalid Anthropic JSON")
	}
	req := gjson.Parse(openAIWSPayloadStringView(body))
	messages := req.Get("messages")
	if !messages.IsArray() {
		return 0, errors.New("expected Anthropic messages")
	}
	c := claudePromptCounter{rules: claudetok.MessageRulesForModel(model), textLimit: textLimit}
	if sys := req.Get("system"); sys.Exists() && sys.Type != gjson.Null {
		if err := c.content("system", sys, false); err != nil {
			return 0, err
		}
		if c.tokens > 0 {
			c.tokens += c.rules.Frame
		}
	}
	var err error
	messages.ForEach(func(_, msg gjson.Result) bool {
		role := msg.Get("role").Str
		if role != "user" && role != "assistant" {
			err = fmt.Errorf("unsupported Anthropic role %q", role)
			return false
		}
		c.tokens += c.rules.Frame
		err = c.content(role, msg.Get("content"), false)
		return err == nil
	})
	if err != nil {
		return 0, err
	}
	tools := req.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return 0, errors.New("expected an array of tool definitions")
	}
	tools.ForEach(func(_, tool gjson.Result) bool { err = c.addJSON(tool); return err == nil })
	if err != nil {
		return 0, err
	}
	return c.tokens, nil
}

// Native Gemini clients can reach Claude through a mapped route. Reuse the
// same frame assumption and the native estimator's treatment of binary parts.
func estimateClaudeGeminiPrompt(body []byte, model string, textLimit int) (int, error) {
	if !gjson.ValidBytes(body) {
		return 0, errors.New("invalid Gemini JSON")
	}
	req := gjson.Parse(openAIWSPayloadStringView(body))
	if wrapped := req.Get("generateContentRequest"); wrapped.IsObject() {
		req = wrapped
	}
	c := claudePromptCounter{rules: claudetok.MessageRulesForModel(model), textLimit: textLimit}
	var err error
	addContent := func(role string, content gjson.Result) {
		start := c.tokens
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			switch {
			case part.Get("text").Type == gjson.String:
				err = c.addRoleText(role, part.Get("text").Str)
			case part.Get("functionCall.args").Exists():
				err = c.addJSON(part.Get("functionCall.args"))
			case part.Get("functionResponse.response").Exists():
				err = c.addJSON(part.Get("functionResponse.response"))
			}
			return err == nil
		})
		if role != "system" || c.tokens > start {
			c.tokens += c.rules.Frame
		}
	}
	if sys := req.Get("systemInstruction"); sys.Exists() {
		addContent("system", sys)
	}
	if err != nil {
		return 0, err
	}
	req.Get("contents").ForEach(func(_, content gjson.Result) bool {
		role := "user"
		if content.Get("role").Str == "model" {
			role = "assistant"
		}
		addContent(role, content)
		return err == nil
	})
	if err != nil {
		return 0, err
	}
	req.Get("tools").ForEach(func(_, tool gjson.Result) bool { err = c.addJSON(tool); return err == nil })
	if err != nil {
		return 0, err
	}
	return c.tokens, nil
}
