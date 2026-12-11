package apicompat

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestThinkingBridgesRejectExplicitNonPositiveTokenLimits(t *testing.T) {
	for _, limit := range []int{0, -1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			t.Run("responses", func(t *testing.T) {
				_, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: "claude-opus-5-5", Input: json.RawMessage(`"hello"`), MaxOutputTokens: &limit,
				})
				require.ErrorContains(t, err, "max_output_tokens")
			})
			for index, request := range []*ChatCompletionsRequest{
				{MaxTokens: &limit},
				{MaxCompletionTokens: &limit},
				{MaxTokens: &limit, MaxCompletionTokens: new(10)},
				{MaxTokens: new(10), MaxCompletionTokens: &limit},
			} {
				t.Run(fmt.Sprintf("chat_%d", index), func(t *testing.T) {
					request.Model = "claude-opus-5-5"
					request.Messages = []ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}}
					_, err := ChatCompletionsToResponses(request)
					require.ErrorContains(t, err, "tokens")
				})
			}
		})
	}
}

func TestManualThinkingUnknownEffortPreservesUpstreamExtension(t *testing.T) {
	converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-5", Input: json.RawMessage(`"hello"`),
		MaxOutputTokens: new(64), Reasoning: &ResponsesReasoning{Effort: "future"},
	})
	require.NoError(t, err)
	require.Nil(t, converted.Thinking)
	require.Equal(t, "future", converted.OutputConfig.Effort)
	require.Equal(t, 64, converted.MaxTokens)
}

func TestResponsesToAnthropicPreservesReasoningDefaults(t *testing.T) {
	for _, model := range []string{
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-opus-5", "claude-sonnet-5", "claude-opus-4-7", "claude-opus-4-8",
		"claude-opus-4-6", "claude-sonnet-4-6", "claude-mythos-preview",
		"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
		"claude-sonnet-4-5", "client-alias",
	} {
		t.Run(model, func(t *testing.T) {
			for _, reasoning := range []*ResponsesReasoning{nil, {}, {Summary: "auto"}} {
				out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`), Reasoning: reasoning,
				})
				require.NoError(t, err)
				require.Nil(t, out.Thinking)
				require.Nil(t, out.OutputConfig)
				require.Equal(t, 8192, out.MaxTokens)
				wire, err := json.Marshal(out)
				require.NoError(t, err)
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(wire, &fields))
				require.NotContains(t, fields, "thinking")
				require.NotContains(t, fields, "output_config")
			}
		})
	}
}

func TestResponsesToAnthropicPreservesAdaptiveEffort(t *testing.T) {
	for _, model := range []string{
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-opus-5", "claude-sonnet-5", "claude-opus-4-7", "claude-opus-4-8",
		"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
		"anthropic/claude-opus-5-20260901-thinking", "models/claude-fable-5-1",
		"global.anthropic.claude-sonnet-5-5", "anthropic/claude-opus-5.5",
	} {
		for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
			t.Run(model+"/"+effort, func(t *testing.T) {
				limit := 128000
				out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`), MaxOutputTokens: &limit,
					Reasoning: &ResponsesReasoning{Effort: effort},
				})
				require.NoError(t, err)
				require.Equal(t, &AnthropicThinking{Type: "adaptive"}, out.Thinking)
				require.Equal(t, &AnthropicOutputConfig{Effort: effort}, out.OutputConfig)
				require.Equal(t, limit, out.MaxTokens)
			})
		}
	}
	for _, model := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-mythos-preview"} {
		for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
			t.Run(model+"/"+effort, func(t *testing.T) {
				out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`), Reasoning: &ResponsesReasoning{Effort: effort},
				})
				require.NoError(t, err)
				require.Equal(t, &AnthropicThinking{Type: "adaptive"}, out.Thinking)
				expectedEffort := effort
				if effort == "xhigh" {
					expectedEffort = "max"
				}
				require.Equal(t, &AnthropicOutputConfig{Effort: expectedEffort}, out.OutputConfig)
			})
		}
	}
}

func TestResponsesToAnthropicClaude55SamplingDefaults(t *testing.T) {
	for _, model := range []string{
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-fable-5-2", "claude-mythos-5-2",
	} {
		for _, tc := range []struct {
			name        string
			temperature *float64
			topP        *float64
			errorField  string
		}{
			{name: "omitted"},
			{name: "temperature_default", temperature: new(1.0)},
			{name: "top_p_default", topP: new(0.99)},
			{name: "temperature_zero", temperature: new(0.0), errorField: "temperature"},
			{name: "temperature_below_default", temperature: new(0.99), errorField: "temperature"},
			{name: "top_p_below_default", topP: new(0.9899), errorField: "top_p"},
			{name: "top_p_above_default", topP: new(0.9901), errorField: "top_p"},
			{name: "top_p_one", topP: new(1.0), errorField: "top_p"},
			{name: "both_defaults", temperature: new(1.0), topP: new(0.99), errorField: "together"},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`),
					Temperature: tc.temperature, TopP: tc.topP,
				})
				if tc.errorField != "" {
					require.ErrorContains(t, err, tc.errorField)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tc.temperature, out.Temperature)
				require.Equal(t, tc.topP, out.TopP)
			})
		}
	}
}

func TestResponsesToAnthropicBoundsSyntheticManualBudget(t *testing.T) {
	for _, model := range []string{"claude-opus-4-5", "claude-sonnet-4-5", "client-alias"} {
		for _, tc := range []struct {
			name   string
			effort string
			limit  *int
			budget int
		}{
			{name: "default_medium", effort: "medium", budget: 4096},
			{name: "default_high", effort: "high", budget: 8191},
			{name: "default_xhigh", effort: "xhigh", budget: 8191},
			{name: "default_max", effort: "max", budget: 8191},
			{name: "minimum_valid", effort: "high", limit: new(1025), budget: 1024},
			{name: "small_medium", effort: "medium", limit: new(2048), budget: 2047},
			{name: "large_high", effort: "high", limit: new(128000), budget: 10240},
			{name: "large_xhigh", effort: "xhigh", limit: new(128000), budget: 32768},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`),
					MaxOutputTokens: tc.limit, Reasoning: &ResponsesReasoning{Effort: tc.effort},
				})
				require.NoError(t, err)
				expectedLimit := 8192
				if tc.limit != nil {
					expectedLimit = *tc.limit
				}
				require.Equal(t, expectedLimit, out.MaxTokens)
				require.Equal(t, &AnthropicThinking{Type: "enabled", BudgetTokens: tc.budget}, out.Thinking)
				require.Less(t, out.Thinking.BudgetTokens, out.MaxTokens)
			})
		}
		for _, limit := range []int{1, 1000, 1024} {
			t.Run(model+"/insufficient_ceiling", func(t *testing.T) {
				_, err := ResponsesToAnthropicRequest(&ResponsesRequest{
					Model: model, Input: json.RawMessage(`"hello"`),
					MaxOutputTokens: &limit, Reasoning: &ResponsesReasoning{Effort: "high"},
				})
				require.ErrorContains(t, err, "max_tokens")
				require.ErrorContains(t, err, "1024")
			})
		}
	}
}

func TestResponsesToAnthropicExplicitNoReasoning(t *testing.T) {
	for _, tc := range []struct {
		model, mode string
		hasEffort   bool
	}{
		{model: "claude-sonnet-5-5", mode: "between_tools", hasEffort: true},
		{model: "claude-haiku-5-5", mode: "disabled", hasEffort: true},
		{model: "claude-opus-5", mode: "disabled", hasEffort: true},
		{model: "anthropic/claude-opus-5-20260901-thinking", mode: "disabled", hasEffort: true},
		{model: "claude-sonnet-5", mode: "disabled", hasEffort: true},
		{model: "claude-opus-4-7", mode: "disabled", hasEffort: true},
		{model: "claude-opus-4-8", mode: "disabled", hasEffort: true},
		{model: "claude-opus-4-6", mode: "disabled", hasEffort: true},
		{model: "claude-sonnet-4-6", mode: "disabled", hasEffort: true},
		{model: "claude-opus-4-5", mode: "disabled", hasEffort: true},
		{model: "claude-sonnet-4-5", mode: "disabled"},
		{model: "claude-haiku-4-5", mode: "disabled"},
		{model: "client-alias", mode: "disabled"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model: tc.model, Input: json.RawMessage(`"hello"`), Reasoning: &ResponsesReasoning{Effort: "none"},
			})
			require.NoError(t, err)
			require.Equal(t, &AnthropicThinking{Type: tc.mode}, out.Thinking)
			if tc.hasEffort {
				require.Equal(t, &AnthropicOutputConfig{Effort: "low"}, out.OutputConfig)
			} else {
				require.Nil(t, out.OutputConfig)
			}
		})
	}
	for _, model := range []string{
		"claude-opus-5-5", "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-preview", "claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
	} {
		t.Run(model, func(t *testing.T) {
			_, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model: model, Input: json.RawMessage(`"hello"`), Reasoning: &ResponsesReasoning{Effort: "none"},
			})
			require.ErrorContains(t, err, "reasoning effort")
		})
	}
}

func TestChatResponsesToAnthropicPreservesAdaptiveEffort(t *testing.T) {
	for _, model := range []string{"claude-opus-5", "claude-fable-5-1", "claude-opus-5-5"} {
		for _, effort := range []string{"", "low", "xhigh"} {
			t.Run(model+"/"+effort, func(t *testing.T) {
				responses, err := ChatCompletionsToResponses(&ChatCompletionsRequest{
					Model: model, ReasoningEffort: effort,
					Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
				})
				require.NoError(t, err)
				out, err := ResponsesToAnthropicRequest(responses)
				require.NoError(t, err)
				if effort == "" {
					require.Nil(t, out.Thinking)
					require.Nil(t, out.OutputConfig)
				} else {
					require.Equal(t, &AnthropicThinking{Type: "adaptive"}, out.Thinking)
					require.Equal(t, &AnthropicOutputConfig{Effort: effort}, out.OutputConfig)
				}
			})
		}
	}
}
