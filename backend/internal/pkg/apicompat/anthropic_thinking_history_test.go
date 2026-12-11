package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnthropicSignedHistoryAcrossModels(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5", "claude-sonnet-4-6", "claude-opus-4-7", "claude-fable-5-1", "claude-mythos-5-1", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			blocks := []AnthropicContentBlock{
				{Type: "text", Text: "working"},
				{Type: "thinking", Thinking: "", Signature: "signed-history"},
				{Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: json.RawMessage(`{"id":9007199254740993}`)},
				{Type: "text", Text: ""},
				{Type: "redacted_thinking", Data: "opaque-history"},
				{Type: "thinking", Thinking: "between tools", Signature: "signed-between-tools"},
				{Type: "tool_use", ID: "toolu_2", Name: "lookup", Input: json.RawMessage(`{}`)},
			}
			response := AnthropicToResponsesResponse(&AnthropicResponse{Model: model, Content: blocks})
			require.Len(t, response.Output, len(blocks))
			require.Equal(t, "message", response.Output[0].Type)
			require.NotEmpty(t, response.Output[1].EncryptedContent)
			raw, err := json.Marshal(response.Output)
			require.NoError(t, err)
			var items []ResponsesInputItem
			require.NoError(t, json.Unmarshal(raw, &items))
			for _, output := range response.Output {
				if output.Type == "function_call" {
					items = append(items, ResponsesInputItem{Type: "function_call_output", CallID: output.CallID, Output: "ok"})
				}
			}
			raw, err = json.Marshal(items)
			require.NoError(t, err)
			converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: model, Input: raw})
			require.NoError(t, err)
			require.Len(t, converted.Messages, 2)
			var restored []AnthropicContentBlock
			require.NoError(t, json.Unmarshal(converted.Messages[0].Content, &restored))
			require.Equal(t, blocks, restored)
		})
	}
}

func TestResponsesSignedHistoryPreservesUnansweredToolCall(t *testing.T) {
	blocks := []AnthropicContentBlock{
		{Type: "thinking", Thinking: "before", Signature: "signed-history"},
		{Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: json.RawMessage(`{}`)},
	}
	response := AnthropicToResponsesResponse(&AnthropicResponse{Content: blocks})
	input, err := json.Marshal(response.Output)
	require.NoError(t, err)
	converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: input})
	require.NoError(t, err)
	require.Len(t, converted.Messages, 1)
	var restored []AnthropicContentBlock
	require.NoError(t, json.Unmarshal(converted.Messages[0].Content, &restored))
	require.Equal(t, blocks, restored)
}

func TestAnthropicStreamingSignedHistoryAcrossModels(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5", "claude-opus-4-7", "claude-fable-5-1", "claude-mythos-5-1", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			state := NewAnthropicEventToResponsesState()
			for _, event := range []AnthropicStreamEvent{
				{Type: "message_start", Message: &AnthropicResponse{Model: model}},
				{Type: "content_block_start", ContentBlock: &AnthropicContentBlock{Type: "thinking"}},
				{Type: "content_block_delta", Delta: &AnthropicDelta{Type: "signature_delta", Signature: "signed-"}},
				{Type: "content_block_delta", Delta: &AnthropicDelta{Type: "signature_delta", Signature: "history"}},
				{Type: "content_block_stop"},
				{Type: "content_block_start", ContentBlock: &AnthropicContentBlock{Type: "redacted_thinking", Data: "opaque-history"}},
				{Type: "content_block_stop"},
				{Type: "message_stop"},
			} {
				AnthropicEventToResponsesEvents(&event, state)
			}
			require.Len(t, state.Outputs, 2)
			for _, output := range state.Outputs {
				require.NotEmpty(t, output.EncryptedContent)
			}
		})
	}
}
