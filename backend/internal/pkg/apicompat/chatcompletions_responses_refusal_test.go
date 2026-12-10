package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsResponseToResponses_PreservesRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		parts   string
	}{
		{
			name:    "refusal only",
			message: `{"role":"assistant","content":null,"refusal":"I cannot help."}`,
			parts:   `[{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name:    "mixed text and refusal",
			message: `{"role":"assistant","content":"Explanation. ","refusal":"I cannot help."}`,
			parts:   `[{"type":"output_text","text":"Explanation. ","annotations":[],"logprobs":[]},{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name:    "refusal suppresses reasoning fallback",
			message: `{"role":"assistant","content":null,"reasoning_content":"private reasoning","refusal":"I cannot help."}`,
			parts:   `[{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name:    "refusal alongside tool call",
			message: `{"role":"assistant","refusal":"I cannot help.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`,
			parts:   `[{"type":"refusal","refusal":"I cannot help."}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response ChatCompletionsResponse
			require.NoError(t, json.Unmarshal([]byte(`{"id":"chat_refusal","choices":[{"message":`+tc.message+`,"finish_reason":"stop"}]}`), &response))
			converted := ChatCompletionsResponseToResponses(&response, "client-model", nil, nil, false, nil)

			var messages []ResponsesOutput
			for _, output := range converted.Output {
				if output.Type == "message" {
					messages = append(messages, output)
				}
			}
			require.Len(t, messages, 1)
			raw, err := json.Marshal(messages[0])
			require.NoError(t, err)
			var wire map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &wire))
			require.JSONEq(t, tc.parts, string(wire["content"]))
			require.Equal(t, "completed", converted.Status)
			require.Nil(t, converted.IncompleteDetails)
		})
	}
}

func TestChatCompletionsResponseToResponses_ContentFilterIsIncomplete(t *testing.T) {
	for _, message := range []string{
		`{"role":"assistant","content":"Partial answer"}`,
		`{"role":"assistant","content":"Partial answer","refusal":"I cannot help."}`,
		`{"role":"assistant","content":null}`,
	} {
		t.Run(message, func(t *testing.T) {
			var response ChatCompletionsResponse
			require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"message":`+message+`,"finish_reason":"content_filter"}]}`), &response))
			converted := ChatCompletionsResponseToResponses(&response, "client-model", nil, nil, false, nil)
			require.Equal(t, "incomplete", converted.Status)
			require.Equal(t, &ResponsesIncompleteDetails{Reason: "content_filter"}, converted.IncompleteDetails)
			chat := ResponsesToChatCompletions(converted, "client-model")
			require.Equal(t, "content_filter", chat.Choices[0].FinishReason)
		})
	}
}

func TestChatCompletionsChunkToResponsesEvents_PreservesRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		parts  string
	}{
		{
			name: "refusal only",
			chunks: []string{
				`{"choices":[{"delta":{"refusal":"I cannot "}}]}`,
				`{"choices":[{"delta":{"refusal":"help."},"finish_reason":"stop"}]}`,
			},
			parts: `[{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name: "text then refusal",
			chunks: []string{
				`{"choices":[{"delta":{"content":"Explanation. "}}]}`,
				`{"choices":[{"delta":{"refusal":"I cannot help."},"finish_reason":"stop"}]}`,
			},
			parts: `[{"type":"output_text","text":"Explanation. ","annotations":[],"logprobs":[]},{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name: "refusal then text",
			chunks: []string{
				`{"choices":[{"delta":{"refusal":"I cannot help."}}]}`,
				`{"choices":[{"delta":{"content":" Safe alternative."},"finish_reason":"stop"}]}`,
			},
			parts: `[{"type":"refusal","refusal":"I cannot help."},{"type":"output_text","text":" Safe alternative.","annotations":[],"logprobs":[]}]`,
		},
		{
			name: "refusal and text in terminal chunk",
			chunks: []string{
				`{"choices":[{"delta":{"content":"Explanation. ","refusal":"I cannot help."},"finish_reason":"stop"}]}`,
			},
			parts: `[{"type":"output_text","text":"Explanation. ","annotations":[],"logprobs":[]},{"type":"refusal","refusal":"I cannot help."}]`,
		},
		{
			name: "refusal suppresses reasoning fallback",
			chunks: []string{
				`{"choices":[{"delta":{"reasoning_content":"private reasoning"}}]}`,
				`{"choices":[{"delta":{"refusal":"I cannot help."},"finish_reason":"stop"}]}`,
			},
			parts: `[{"type":"refusal","refusal":"I cannot help."}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := collectStreamEvents(t, tc.chunks)
			var expectedParts []map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.parts), &expectedParts))
			parts := map[int]string{}
			var refusal strings.Builder
			var messageDone, refusalDone, terminal bool
			for i, event := range events {
				require.Equal(t, i, event.SequenceNumber)
				sse, err := ResponsesEventToSSE(event)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(sse, "event: "+event.Type+"\ndata: "))
				var wire map[string]any
				require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(strings.SplitN(sse, "\ndata: ", 2)[1])), &wire))
				switch event.Type {
				case "response.content_part.added":
					require.NotNil(t, event.Part)
					parts[event.ContentIndex] = event.Part.Type
					require.Equal(t, expectedParts[event.ContentIndex]["type"], event.Part.Type)
					require.Equal(t, float64(event.ContentIndex), wire["content_index"])
					if event.Part.Type == "refusal" {
						require.Equal(t, map[string]any{"type": "refusal", "refusal": ""}, wire["part"])
					}
				case "response.refusal.delta":
					require.Equal(t, "refusal", parts[event.ContentIndex])
					require.Equal(t, float64(event.ContentIndex), wire["content_index"])
					require.Equal(t, float64(event.OutputIndex), wire["output_index"])
					_, _ = refusal.WriteString(event.Delta)
				case "response.refusal.done":
					refusalDone = true
					require.Equal(t, "I cannot help.", wire["refusal"])
					require.Equal(t, float64(event.ContentIndex), wire["content_index"])
				case "response.content_part.done":
					require.Equal(t, expectedParts[event.ContentIndex], wire["part"])
				case "response.output_item.done":
					if event.Item.Type == "message" {
						messageDone = true
						raw, err := json.Marshal(wire["item"].(map[string]any)["content"])
						require.NoError(t, err)
						require.JSONEq(t, tc.parts, string(raw))
					}
				case "response.completed":
					terminal = true
					require.Equal(t, "completed", event.Response.Status)
					for _, output := range wire["response"].(map[string]any)["output"].([]any) {
						item := output.(map[string]any)
						if item["type"] == "message" {
							raw, err := json.Marshal(item["content"])
							require.NoError(t, err)
							require.JSONEq(t, tc.parts, string(raw))
						}
					}
				}
			}
			require.Equal(t, "I cannot help.", refusal.String())
			require.True(t, refusalDone)
			require.True(t, messageDone)
			require.True(t, terminal)
			require.Len(t, parts, len(expectedParts))
		})
	}
}

func TestChatCompletionsChunkToResponsesEvents_ContentFilterIsIncomplete(t *testing.T) {
	for _, delta := range []string{
		`{"content":"Partial answer"}`,
		`{"content":"Partial answer","refusal":"I cannot help."}`,
		`{}`,
	} {
		t.Run(delta, func(t *testing.T) {
			events := collectStreamEvents(t, []string{
				`{"choices":[{"delta":` + delta + `,"finish_reason":"content_filter"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
			})
			terminals := terminalEvents(events)
			require.Len(t, terminals, 1)
			terminal := terminals[0]
			require.Equal(t, "response.incomplete", terminal.Type)
			require.Equal(t, "incomplete", terminal.Response.Status)
			require.Equal(t, &ResponsesIncompleteDetails{Reason: "content_filter"}, terminal.Response.IncompleteDetails)
			require.Equal(t, 5, terminal.Response.Usage.TotalTokens)
			require.Equal(t, terminal.Type, events[len(events)-1].Type)
			sse, err := ResponsesEventToSSE(terminal)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(sse, "event: response.incomplete\n"))
			require.Contains(t, sse, `"incomplete_details":{"reason":"content_filter"}`)

			state := NewResponsesEventToChatState()
			var finishReason string
			for i := range events {
				for _, chunk := range ResponsesEventToChatChunks(&events[i], state) {
					for _, choice := range chunk.Choices {
						if choice.FinishReason != nil {
							finishReason = *choice.FinishReason
						}
					}
				}
			}
			require.Equal(t, "content_filter", finishReason)
		})
	}
}

func TestChatCompletionsChunkToResponsesEvents_RefusalStopsAtFinalization(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("client-model")
	var chunk ChatCompletionsChunk
	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"delta":{"refusal":"I cannot help."},"finish_reason":"content_filter"}]}`), &chunk))
	events := ChatCompletionsChunkToResponsesEvents(&chunk, state)
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	require.Equal(t, "response.incomplete", events[len(events)-1].Type)
	require.Empty(t, FinalizeChatCompletionsResponsesStream(state))

	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"delta":{"refusal":"late refusal","content":"late text"}}]}`), &chunk))
	require.Empty(t, ChatCompletionsChunkToResponsesEvents(&chunk, state))
	require.Equal(t, "I cannot help.", state.Refusal.String())
	require.Empty(t, state.Text.String())
}
