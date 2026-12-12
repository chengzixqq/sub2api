package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIToAnthropicPreservesTokenLimitPresence(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		for _, tc := range []struct {
			name, chatFields, responsesFields, want string
		}{
			{name: "omitted"},
			{name: "null", chatFields: `,"max_tokens":null,"max_completion_tokens":null`, responsesFields: `,"max_output_tokens":null`},
			{name: "explicit", chatFields: `,"max_tokens":2048`, responsesFields: `,"max_output_tokens":2048`, want: "2048"},
			{name: "completion precedence", chatFields: `,"max_tokens":4096,"max_completion_tokens":2048`, responsesFields: `,"max_output_tokens":2048`, want: "2048"},
			{name: "null completion fallback", chatFields: `,"max_tokens":2048,"max_completion_tokens":null`, responsesFields: `,"max_output_tokens":2048`, want: "2048"},
			{name: "null legacy limit", chatFields: `,"max_tokens":null,"max_completion_tokens":2048`, responsesFields: `,"max_output_tokens":2048`, want: "2048"},
		} {
			for _, effort := range []string{"", "high"} {
				t.Run(protocol+"/"+tc.name+"/effort="+effort, func(t *testing.T) {
					var responses ResponsesRequest
					if protocol == "chat" {
						var chat ChatCompletionsRequest
						require.NoError(t, json.Unmarshal([]byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]`+tc.chatFields+`}`), &chat))
						chat.ReasoningEffort = effort
						converted, err := ChatCompletionsToResponses(&chat)
						require.NoError(t, err)
						responses = *converted
					} else {
						require.NoError(t, json.Unmarshal([]byte(`{"model":"claude-sonnet-4-5","input":"hello"`+tc.responsesFields+`}`), &responses))
						if effort != "" {
							responses.Reasoning = &ResponsesReasoning{Effort: effort}
						}
					}
					out, err := ResponsesToAnthropicRequest(&responses)
					require.NoError(t, err)
					wire, err := json.Marshal(out)
					require.NoError(t, err)
					var fields map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(wire, &fields))
					require.Equal(t, tc.want, string(fields["max_tokens"]), string(wire))
					if effort != "" {
						budget := 10240
						if tc.want != "" {
							budget = 2047
						}
						require.Equal(t, &AnthropicThinking{Type: "enabled", BudgetTokens: budget}, out.Thinking)
					}
				})
			}
		}
	}
}
