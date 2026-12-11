package antigravity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGeminiTargetExplicitThinkingControls(t *testing.T) {
	for _, model := range []string{"gemini-2.5-pro", "gemini-2.5-flash", "gemini-4-carbon", "gemini-4-carbon-high"} {
		for _, controls := range []string{`{"type":"disabled"}`, `{"type":"enabled","budget_tokens":40000}`, `{"type":"enabled","budget_tokens":-1}`} {
			t.Run(model+"/"+controls, func(t *testing.T) {
				var req ClaudeRequest
				require.NoError(t, json.Unmarshal([]byte(`{"model":"client-alias","max_tokens":50000,"thinking":`+controls+`,"messages":[{"role":"user","content":"hello"}]}`), &req))
				data, err := TransformClaudeToGeminiWithOptions(&req, "project", model, TransformOptions{})
				require.NoError(t, err)
				budget := gjson.Get(controls, "budget_tokens").Raw
				if gjson.Get(controls, "type").String() == "disabled" {
					budget = "0"
				}
				require.Equal(t, budget, gjson.GetBytes(data, "request.generationConfig.thinkingConfig.thinkingBudget").Raw)
				require.False(t, gjson.GetBytes(data, "request.generationConfig.thinkingConfig.thinkingLevel").Exists())
			})
		}
	}
}

func TestGeminiTargetOmittedBudgetRemainsOmitted(t *testing.T) {
	for _, model := range []string{"gemini-2.5-pro", "gemini-2.5-flash", "gemini-3.8-flash", "gemini-4-carbon", "gemini-4-carbon-high"} {
		for _, mode := range []string{"enabled", "adaptive"} {
			req := &ClaudeRequest{Model: model, Thinking: &ThinkingConfig{Type: mode}}
			data, err := TransformClaudeToGeminiWithOptions(req, "project", model, TransformOptions{})
			require.NoError(t, err)
			require.True(t, gjson.GetBytes(data, "request.generationConfig.thinkingConfig.includeThoughts").Bool())
			require.False(t, gjson.GetBytes(data, "request.generationConfig.thinkingConfig.thinkingBudget").Exists(), string(data))
			require.False(t, gjson.GetBytes(data, "request.generationConfig.thinkingConfig.thinkingLevel").Exists(), string(data))
		}
	}
}

// TestBuildParts_ThinkingBlockWithoutSignature 测试thinking block无signature时的处理
func TestBuildParts_ThinkingBlockWithoutSignature(t *testing.T) {
	tests := []struct {
		name              string
		content           string
		allowDummyThought bool
		expectedParts     int
		expectedError     string
		description       string
	}{
		{
			name: "Claude model - reject unrepresentable unsigned thinking",
			content: `[
				{"type": "text", "text": "Hello"},
				{"type": "thinking", "thinking": "Let me think...", "signature": ""},
				{"type": "text", "text": "World"}
			]`,
			allowDummyThought: false,
			expectedError:     "thinking history without an upstream signature",
		},
		{
			name: "Claude model - preserve thinking block with signature",
			content: `[
				{"type": "text", "text": "Hello"},
				{"type": "thinking", "thinking": "Let me think...", "signature": "sig_real_123"},
				{"type": "text", "text": "World"}
			]`,
			allowDummyThought: false,
			expectedParts:     3,
			description:       "Claude模型应透传带 signature 的 thinking block（用于 Vertex 签名链路）",
		},
		{
			name: "Gemini model - use dummy signature",
			content: `[
				{"type": "text", "text": "Hello"},
				{"type": "thinking", "thinking": "Let me think...", "signature": ""},
				{"type": "text", "text": "World"}
			]`,
			allowDummyThought: true,
			expectedParts:     3, // 三个block都保留，thinking使用dummy signature
			description:       "Gemini模型应该为无signature的thinking block使用dummy signature",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolIDToName := make(map[string]string)
			parts, err := buildParts(json.RawMessage(tt.content), toolIDToName, tt.allowDummyThought, false)
			if tt.expectedError != "" {
				require.ErrorContains(t, err, tt.expectedError)
				return
			}

			if err != nil {
				t.Fatalf("buildParts() error = %v", err)
			}

			if len(parts) != tt.expectedParts {
				t.Errorf("%s: got %d parts, want %d parts", tt.description, len(parts), tt.expectedParts)
			}

			switch tt.name {
			case "Claude model - preserve thinking block with signature":
				if len(parts) != 3 {
					t.Fatalf("expected 3 parts, got %d", len(parts))
				}
				if !parts[1].Thought || parts[1].ThoughtSignature != "sig_real_123" {
					t.Fatalf("expected thought part with signature sig_real_123, got thought=%v signature=%q",
						parts[1].Thought, parts[1].ThoughtSignature)
				}
			case "Gemini model - use dummy signature":
				if len(parts) != 3 {
					t.Fatalf("expected 3 parts, got %d", len(parts))
				}
				if !parts[1].Thought || parts[1].ThoughtSignature != DummyThoughtSignature {
					t.Fatalf("expected dummy thought signature, got thought=%v signature=%q",
						parts[1].Thought, parts[1].ThoughtSignature)
				}
			}
		})
	}
}

func TestBuildParts_ToolUseSignatureHandling(t *testing.T) {
	content := `[
		{"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "ls"}, "signature": "sig_tool_abc"}
	]`

	t.Run("Gemini preserves provided tool_use signature", func(t *testing.T) {
		toolIDToName := make(map[string]string)
		parts, err := buildParts(json.RawMessage(content), toolIDToName, true, false)
		if err != nil {
			t.Fatalf("buildParts() error = %v", err)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil {
			t.Fatalf("expected 1 functionCall part, got %+v", parts)
		}
		if parts[0].ThoughtSignature != "sig_tool_abc" {
			t.Fatalf("expected preserved tool signature %q, got %q", "sig_tool_abc", parts[0].ThoughtSignature)
		}
	})

	t.Run("Gemini falls back to dummy tool_use signature when missing", func(t *testing.T) {
		contentNoSig := `[
			{"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "ls"}}
		]`
		toolIDToName := make(map[string]string)
		parts, err := buildParts(json.RawMessage(contentNoSig), toolIDToName, true, false)
		if err != nil {
			t.Fatalf("buildParts() error = %v", err)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil {
			t.Fatalf("expected 1 functionCall part, got %+v", parts)
		}
		if parts[0].ThoughtSignature != DummyThoughtSignature {
			t.Fatalf("expected dummy tool signature %q, got %q", DummyThoughtSignature, parts[0].ThoughtSignature)
		}
	})

	t.Run("Claude model - preserve valid signature for tool_use", func(t *testing.T) {
		toolIDToName := make(map[string]string)
		parts, err := buildParts(json.RawMessage(content), toolIDToName, false, false)
		if err != nil {
			t.Fatalf("buildParts() error = %v", err)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil {
			t.Fatalf("expected 1 functionCall part, got %+v", parts)
		}
		// Claude 模型应透传有效的 signature（Vertex/Google 需要完整签名链路）
		if parts[0].ThoughtSignature != "sig_tool_abc" {
			t.Fatalf("expected preserved tool signature %q, got %q", "sig_tool_abc", parts[0].ThoughtSignature)
		}
	})
}

// TestBuildTools_CustomTypeTools 测试custom类型工具转换
func TestBuildTools_CustomTypeTools(t *testing.T) {
	tests := []struct {
		name        string
		tools       []ClaudeTool
		expectedLen int
		description string
	}{
		{
			name: "Standard tool format",
			tools: []ClaudeTool{
				{
					Name:        "get_weather",
					Description: "Get weather information",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"location": map[string]any{"type": "string"},
						},
					},
				},
			},
			expectedLen: 1,
			description: "标准工具格式应该正常转换",
		},
		{
			name: "Custom type tool (MCP format)",
			tools: []ClaudeTool{
				{
					Type: "custom",
					Name: "mcp_tool",
					Custom: &ClaudeCustomToolSpec{
						Description: "MCP tool description",
						InputSchema: map[string]any{
							"type": "object",
							"properties": map[string]any{
								"param": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
			expectedLen: 1,
			description: "Custom类型工具应该从Custom字段读取description和input_schema",
		},
		{
			name: "Mixed standard and custom tools",
			tools: []ClaudeTool{
				{
					Name:        "standard_tool",
					Description: "Standard tool",
					InputSchema: map[string]any{"type": "object"},
				},
				{
					Type: "custom",
					Name: "custom_tool",
					Custom: &ClaudeCustomToolSpec{
						Description: "Custom tool",
						InputSchema: map[string]any{"type": "object"},
					},
				},
			},
			expectedLen: 1, // 返回一个GeminiToolDeclaration，包含2个function declarations
			description: "混合标准和custom工具应该都能正确转换",
		},
		{
			name: "Invalid custom tool - nil Custom field",
			tools: []ClaudeTool{
				{
					Type: "custom",
					Name: "invalid_custom",
					// Custom 为 nil
				},
			},
			expectedLen: 0, // 应该被跳过
			description: "Custom字段为nil的custom工具应该被跳过",
		},
		{
			name: "Invalid custom tool - nil InputSchema",
			tools: []ClaudeTool{
				{
					Type: "custom",
					Name: "invalid_custom",
					Custom: &ClaudeCustomToolSpec{
						Description: "Invalid",
						// InputSchema 为 nil
					},
				},
			},
			expectedLen: 0, // 应该被跳过
			description: "InputSchema为nil的custom工具应该被跳过",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildTools(tt.tools)

			if len(result) != tt.expectedLen {
				t.Errorf("%s: got %d tool declarations, want %d", tt.description, len(result), tt.expectedLen)
			}

			// 验证function declarations存在
			if len(result) > 0 && result[0].FunctionDeclarations != nil {
				if len(result[0].FunctionDeclarations) != len(tt.tools) {
					t.Errorf("%s: got %d function declarations, want %d",
						tt.description, len(result[0].FunctionDeclarations), len(tt.tools))
				}
			}
		})
	}
}

func TestBuildTools_DropsWebSearchWhenClientFunctionsPresent(t *testing.T) {
	tools := []ClaudeTool{
		{
			Name:        "get_weather",
			Description: "Get weather information",
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Type: "web_search_20250305",
			Name: "web_search",
		},
	}

	result := buildTools(tools)
	// Antigravity v1internal rejects mixed built-in + functionDeclarations (#6464).
	require.Len(t, result, 1)
	require.Len(t, result[0].FunctionDeclarations, 1)
	require.Equal(t, "get_weather", result[0].FunctionDeclarations[0].Name)
	require.Nil(t, result[0].GoogleSearch)
}

func TestBuildTools_KeepsWebSearchWhenNoClientFunctions(t *testing.T) {
	tools := []ClaudeTool{
		{
			Type: "web_search_20250305",
			Name: "web_search",
		},
	}

	result := buildTools(tools)
	require.Len(t, result, 1)
	require.NotNil(t, result[0].GoogleSearch)
	require.NotNil(t, result[0].GoogleSearch.EnhancedContent)
	require.NotNil(t, result[0].GoogleSearch.EnhancedContent.ImageSearch)
	require.Equal(t, 5, result[0].GoogleSearch.EnhancedContent.ImageSearch.MaxResultCount)
}

func TestBuildGenerationConfig_ThinkingDynamicBudget(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		thinking    *ThinkingConfig
		wantBudget  int
		wantPresent bool
	}{
		{
			name:        "enabled without budget defaults to dynamic (-1)",
			model:       "claude-opus-4-6-thinking",
			thinking:    &ThinkingConfig{Type: "enabled"},
			wantBudget:  -1,
			wantPresent: true,
		},
		{
			name:        "enabled with budget uses the provided value",
			model:       "claude-opus-4-6-thinking",
			thinking:    &ThinkingConfig{Type: "enabled", BudgetTokens: 1024},
			wantBudget:  1024,
			wantPresent: true,
		},
		{
			name:        "enabled with -1 budget uses dynamic (-1)",
			model:       "claude-opus-4-6-thinking",
			thinking:    &ThinkingConfig{Type: "enabled", BudgetTokens: -1},
			wantBudget:  -1,
			wantPresent: true,
		},
		{
			name:        "adaptive on opus4.6 preserves explicit budget",
			model:       "claude-opus-4-6-thinking",
			thinking:    &ThinkingConfig{Type: "adaptive", BudgetTokens: 20000},
			wantBudget:  20000,
			wantPresent: true,
		},
		{
			name:        "adaptive on non-opus model keeps default dynamic (-1)",
			model:       "claude-sonnet-4-5-thinking",
			thinking:    &ThinkingConfig{Type: "adaptive"},
			wantBudget:  -1,
			wantPresent: true,
		},
		{
			name:        "disabled does not emit thinkingConfig",
			model:       "claude-opus-4-6-thinking",
			thinking:    &ThinkingConfig{Type: "disabled", BudgetTokens: 1024},
			wantBudget:  0,
			wantPresent: false,
		},
		{
			name:        "nil thinking does not emit thinkingConfig",
			model:       "claude-opus-4-6-thinking",
			thinking:    nil,
			wantBudget:  0,
			wantPresent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &ClaudeRequest{
				Model:    tt.model,
				Thinking: tt.thinking,
			}
			cfg := buildGenerationConfig(req)
			if cfg == nil {
				t.Fatalf("expected non-nil generationConfig")
			}

			if tt.wantPresent {
				if cfg.ThinkingConfig == nil {
					t.Fatalf("expected thinkingConfig to be present")
				}
				if !cfg.ThinkingConfig.IncludeThoughts {
					t.Fatalf("expected includeThoughts=true")
				}
				if cfg.ThinkingConfig.ThinkingBudget == nil || *cfg.ThinkingConfig.ThinkingBudget != tt.wantBudget {
					t.Fatalf("expected thinkingBudget=%d, got %v", tt.wantBudget, cfg.ThinkingConfig.ThinkingBudget)
				}
				return
			}

			if cfg.ThinkingConfig != nil {
				t.Fatalf("expected thinkingConfig to be nil, got %+v", cfg.ThinkingConfig)
			}
		})
	}
}

func TestTransformClaudeToGemini_PreservesExplicitTokenLimits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		model      string
		thinking   *ThinkingConfig
		maxTokens  int
		wantMax    int
		wantBudget int
	}{
		{"opus46 small adaptive ceiling", "claude-opus-4-6-thinking", &ThinkingConfig{Type: "adaptive"}, 1000, 1000, -1},
		{"opus47 small adaptive ceiling", "claude-opus-4-7-thinking", &ThinkingConfig{Type: "adaptive"}, 1000, 1000, -1},
		{"opus48 small adaptive ceiling", "claude-opus-4-8-thinking", &ThinkingConfig{Type: "adaptive"}, 1000, 1000, -1},
		{"minimum adaptive ceiling", "claude-opus-4-8-thinking", &ThinkingConfig{Type: "adaptive"}, 1, 1, -1},
		{"adaptive explicit budget", "claude-opus-4-8-thinking", &ThinkingConfig{Type: "adaptive", BudgetTokens: 20000}, 1000, 1000, 20000},
		{"manual explicit budget", "claude-opus-4-6-thinking", &ThinkingConfig{Type: "enabled", BudgetTokens: 20000}, 1000, 1000, 20000},
		{"flash explicit budget", "gemini-2.5-flash", &ThinkingConfig{Type: "enabled", BudgetTokens: 30000}, 1000, 1000, 30000},
		{"opus46 large ceiling", "claude-opus-4-6-thinking", nil, 128000, 128000, 0},
		{"opus55 large ceiling", "claude-opus-5-5", nil, 128000, 128000, 0},
		{"gemini large ceiling", "gemini-2.5-flash", nil, 128000, 128000, 0},
		{"adaptive omitted ceiling", "claude-opus-4-8-thinking", &ThinkingConfig{Type: "adaptive"}, 0, 0, -1},
		{"omitted controls preserve upstream defaults", "claude-opus-4-8-thinking", nil, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &ClaudeRequest{
				Model: tc.model, MaxTokens: tc.maxTokens, Thinking: tc.thinking,
				Messages: []ClaudeMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
			}
			data, err := TransformClaudeToGeminiWithOptions(req, "project", tc.model, TransformOptions{})
			require.NoError(t, err)
			var wire V1InternalRequest
			require.NoError(t, json.Unmarshal(data, &wire))
			require.NotNil(t, wire.Request.GenerationConfig)
			require.Equal(t, tc.wantMax, wire.Request.GenerationConfig.MaxOutputTokens)
			if tc.thinking != nil {
				require.NotNil(t, wire.Request.GenerationConfig.ThinkingConfig)
				require.True(t, wire.Request.GenerationConfig.ThinkingConfig.IncludeThoughts)
				require.NotNil(t, wire.Request.GenerationConfig.ThinkingConfig.ThinkingBudget)
				require.Equal(t, tc.wantBudget, *wire.Request.GenerationConfig.ThinkingConfig.ThinkingBudget)
			}
			require.Equal(t, tc.maxTokens, req.MaxTokens, "conversion must preserve caller state")
		})
	}
}

func TestTransformClaudeToGeminiRejectsUnmappedThinkingControls(t *testing.T) {
	for _, tc := range []struct {
		name, model, controls, field string
	}{
		{"omitted display", "claude-opus-5-5", `"thinking":{"type":"adaptive","display":"omitted"}`, "thinking.display"},
		{"summarized display", "claude-opus-5-5", `"thinking":{"type":"adaptive","display":"summarized"}`, "thinking.display"},
		{"updates display", "claude-sonnet-5-5", `"thinking":{"type":"adaptive","display":"updates"}`, "thinking.display"},
		{"null display", "claude-opus-5-5", `"thinking":{"type":"adaptive","display":null}`, "thinking.display"},
		{"block binding", "claude-opus-5-5", `"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`, "thinking.block_binding"},
		{"null block binding", "claude-opus-5-5", `"thinking":{"type":"adaptive","block_binding":null}`, "thinking.block_binding"},
		{"between tools", "claude-sonnet-5-5", `"thinking":{"type":"between_tools"}`, "thinking.type=between_tools"},
		{"Claude disabled", "claude-opus-4-6-thinking", `"thinking":{"type":"disabled"}`, "thinking.type=disabled"},
		{"unknown mode", "claude-opus-4-6-thinking", `"thinking":{"type":"future-mode"}`, "thinking.type=future-mode"},
		{"missing mode", "claude-opus-4-6-thinking", `"thinking":{"budget_tokens":2048}`, "thinking.type"},
		{"enabled zero budget", "claude-opus-4-6-thinking", `"thinking":{"type":"enabled","budget_tokens":0}`, "thinking.budget_tokens"},
		{"adaptive null budget", "claude-opus-4-6-thinking", `"thinking":{"type":"adaptive","budget_tokens":null}`, "thinking.budget_tokens"},
		{"negative budget", "claude-opus-4-6-thinking", `"thinking":{"type":"enabled","budget_tokens":-512}`, "thinking.budget_tokens"},
		{"Claude low effort", "claude-opus-5-5", `"output_config":{"effort":"low"}`, "output_config.effort"},
		{"Claude xhigh effort", "claude-opus-5", `"output_config":{"effort":"xhigh"}`, "output_config.effort"},
		{"Claude empty effort", "claude-opus-5-5", `"output_config":{"effort":""}`, "output_config.effort"},
		{"Claude null effort", "anthropic/claude-opus-5-5", `"output_config":{"effort":null}`, "output_config.effort"},
		{"Gemini display", "gemini-4-carbon", `"thinking":{"type":"adaptive","display":"omitted"}`, "thinking.display"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req ClaudeRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"client-alias","max_tokens":1000,"messages":[{"role":"user","content":"hello"}],`+tc.controls+`}`), &req))
			_, err := TransformClaudeToGeminiWithOptions(&req, "project", tc.model, TransformOptions{})
			require.ErrorContains(t, err, "Claude-to-Gemini adapter")
			require.ErrorContains(t, err, tc.field)
		})
	}
}

func TestTransformClaudeToGeminiRejectsUnrepresentableThinkingHistory(t *testing.T) {
	for _, content := range []string{
		`[{"type":"redacted_thinking","data":"opaque-encrypted-history"}]`,
		`[{"type":"thinking","thinking":"private reasoning"}]`,
		`[{"type":"thinking","thinking":"private reasoning","signature":"skip_thought_signature_validator"}]`,
	} {
		t.Run(content, func(t *testing.T) {
			req := &ClaudeRequest{
				Model: "claude-opus-4-6", MaxTokens: 2048,
				Thinking: &ThinkingConfig{Type: "adaptive"},
				Messages: []ClaudeMessage{
					{Role: "assistant", Content: json.RawMessage(content)},
					{Role: "user", Content: json.RawMessage(`"continue"`)},
				},
			}
			original, err := json.Marshal(req)
			require.NoError(t, err)
			_, err = TransformClaudeToGeminiWithOptions(req, "project", req.Model, TransformOptions{})
			var unsupported *UnsupportedThinkingControlError
			require.ErrorAs(t, err, &unsupported)
			after, err := json.Marshal(req)
			require.NoError(t, err)
			require.Equal(t, string(original), string(after))
		})
	}
}

func TestTransformClaudeToGeminiWithOptions_PreservesBillingHeaderSystemBlock(t *testing.T) {
	tests := []struct {
		name   string
		system json.RawMessage
	}{
		{
			name:   "system array",
			system: json.RawMessage(`[{"type":"text","text":"x-anthropic-billing-header keep"}]`),
		},
		{
			name:   "system string",
			system: json.RawMessage(`"x-anthropic-billing-header keep"`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claudeReq := &ClaudeRequest{
				Model:  "claude-3-5-sonnet-latest",
				System: tt.system,
				Messages: []ClaudeMessage{
					{
						Role:    "user",
						Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
					},
				},
			}

			body, err := TransformClaudeToGeminiWithOptions(claudeReq, "project-1", "gemini-2.5-flash", DefaultTransformOptions())
			require.NoError(t, err)

			var req V1InternalRequest
			require.NoError(t, json.Unmarshal(body, &req))
			require.NotNil(t, req.Request.SystemInstruction)

			found := false
			for _, part := range req.Request.SystemInstruction.Parts {
				if strings.Contains(part.Text, "x-anthropic-billing-header keep") {
					found = true
					break
				}
			}

			require.True(t, found, "转换后的 systemInstruction 应保留 x-anthropic-billing-header 内容")
		})
	}
}

func TestTransformClaudeToGeminiWithOptions_MessageRoles(t *testing.T) {
	transform := func(t *testing.T, claudeReq *ClaudeRequest) V1InternalRequest {
		t.Helper()

		body, err := TransformClaudeToGeminiWithOptions(claudeReq, "project-1", "gemini-2.5-flash", DefaultTransformOptions())
		require.NoError(t, err)

		var req V1InternalRequest
		require.NoError(t, json.Unmarshal(body, &req))
		return req
	}

	systemText := func(content *GeminiContent) string {
		if content == nil {
			return ""
		}
		var texts []string
		for _, part := range content.Parts {
			texts = append(texts, part.Text)
		}
		return strings.Join(texts, "\n")
	}

	t.Run("message system role moves to system instruction", func(t *testing.T) {
		req := transform(t, &ClaudeRequest{
			Model: "claude-3-5-sonnet-latest",
			Messages: []ClaudeMessage{
				{
					Role:    "system",
					Content: json.RawMessage(`[{"type":"text","text":"skills context"}]`),
				},
				{
					Role:    "user",
					Content: json.RawMessage(`"hello"`),
				},
			},
		})

		require.Len(t, req.Request.Contents, 1)
		require.Equal(t, "user", req.Request.Contents[0].Role)
		require.Contains(t, systemText(req.Request.SystemInstruction), "skills context")
		for _, content := range req.Request.Contents {
			require.NotEqual(t, "system", content.Role)
		}
	})

	t.Run("assistant role still maps to model", func(t *testing.T) {
		req := transform(t, &ClaudeRequest{
			Model: "claude-3-5-sonnet-latest",
			Messages: []ClaudeMessage{
				{
					Role:    "assistant",
					Content: json.RawMessage(`"hello from assistant"`),
				},
			},
		})

		require.Len(t, req.Request.Contents, 1)
		require.Equal(t, "model", req.Request.Contents[0].Role)
		require.Equal(t, "hello from assistant", req.Request.Contents[0].Parts[0].Text)
	})

	t.Run("top level and message system instructions are merged", func(t *testing.T) {
		req := transform(t, &ClaudeRequest{
			Model:  "claude-3-5-sonnet-latest",
			System: json.RawMessage(`"top level system"`),
			Messages: []ClaudeMessage{
				{
					Role:    "system",
					Content: json.RawMessage(`"message system"`),
				},
				{
					Role:    "user",
					Content: json.RawMessage(`"hello"`),
				},
			},
		})

		mergedSystem := systemText(req.Request.SystemInstruction)
		require.Contains(t, mergedSystem, "top level system")
		require.Contains(t, mergedSystem, "message system")
		require.Less(t, strings.Index(mergedSystem, "top level system"), strings.Index(mergedSystem, "message system"))
		require.Len(t, req.Request.Contents, 1)
		require.Equal(t, "user", req.Request.Contents[0].Role)
	})

	t.Run("ordinary user assistant conversation is unchanged", func(t *testing.T) {
		req := transform(t, &ClaudeRequest{
			Model: "claude-3-5-sonnet-latest",
			Messages: []ClaudeMessage{
				{
					Role:    "user",
					Content: json.RawMessage(`"question"`),
				},
				{
					Role:    "assistant",
					Content: json.RawMessage(`"answer"`),
				},
			},
		})

		require.Len(t, req.Request.Contents, 2)
		require.Equal(t, "user", req.Request.Contents[0].Role)
		require.Equal(t, "question", req.Request.Contents[0].Parts[0].Text)
		require.Equal(t, "model", req.Request.Contents[1].Role)
		require.Equal(t, "answer", req.Request.Contents[1].Parts[0].Text)
	})
}

func TestTransformClaudeToGeminiWithOptions_PreservesWebSearchAlongsideFunctions(t *testing.T) {
	claudeReq := &ClaudeRequest{
		Model: "claude-3-5-sonnet-latest",
		Messages: []ClaudeMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
			},
		},
		Tools: []ClaudeTool{
			{
				Name:        "get_weather",
				Description: "Get weather information",
				InputSchema: map[string]any{"type": "object"},
			},
			{
				Type: "web_search_20250305",
				Name: "web_search",
			},
		},
	}

	body, err := TransformClaudeToGeminiWithOptions(claudeReq, "project-1", "claude-sonnet-4-6", DefaultTransformOptions())
	require.NoError(t, err)

	var req V1InternalRequest
	require.NoError(t, json.Unmarshal(body, &req))
	// Antigravity v1internal cannot mix googleSearch with functionDeclarations
	// (#6464). Prefer client tools so Codex-style sessions keep working.
	require.Equal(t, "agent", req.RequestType)
	require.Equal(t, "claude-sonnet-4-6", req.Model)
	require.Len(t, req.Request.Tools, 1)
	require.Len(t, req.Request.Tools[0].FunctionDeclarations, 1)
	require.Equal(t, "get_weather", req.Request.Tools[0].FunctionDeclarations[0].Name)
	require.Nil(t, req.Request.Tools[0].GoogleSearch)
}

func TestGeminiToolConfig_DropsBuiltinsWhenClientFunctionsPresent(t *testing.T) {
	functionTool := ClaudeTool{
		Name:        "get_weather",
		Description: "Get weather information",
		InputSchema: map[string]any{"type": "object"},
	}
	webSearchTool := ClaudeTool{
		Type: "web_search_20250305",
		Name: "web_search",
	}

	transform := func(t *testing.T, tools []ClaudeTool, mappedModel string) (V1InternalRequest, string) {
		t.Helper()
		body, err := TransformClaudeToGeminiWithOptions(&ClaudeRequest{
			Model: "claude-3-5-sonnet-latest",
			Messages: []ClaudeMessage{
				{
					Role:    "user",
					Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
				},
			},
			Tools: tools,
		}, "project-1", mappedModel, DefaultTransformOptions())
		require.NoError(t, err)

		var req V1InternalRequest
		require.NoError(t, json.Unmarshal(body, &req))
		return req, string(body)
	}

	t.Run("mixed builtin and function tools keep only client functions", func(t *testing.T) {
		req, raw := transform(t, []ClaudeTool{functionTool, webSearchTool}, "claude-sonnet-4-6")

		require.Equal(t, "agent", req.RequestType)
		require.Equal(t, "claude-sonnet-4-6", req.Model)
		require.Len(t, req.Request.Tools, 1)
		require.Len(t, req.Request.Tools[0].FunctionDeclarations, 1)
		require.Nil(t, req.Request.ToolConfig.IncludeServerSideToolInvocations)
		require.NotContains(t, raw, "googleSearch")
		require.NotContains(t, raw, "includeServerSideToolInvocations")
	})

	t.Run("function tools only leave the flag unset", func(t *testing.T) {
		req, raw := transform(t, []ClaudeTool{functionTool}, "gemini-2.5-flash")

		require.NotNil(t, req.Request.ToolConfig)
		require.Nil(t, req.Request.ToolConfig.IncludeServerSideToolInvocations)
		require.NotContains(t, raw, "includeServerSideToolInvocations")
	})

	t.Run("web search only keeps googleSearch and fallback model", func(t *testing.T) {
		req, raw := transform(t, []ClaudeTool{webSearchTool}, "claude-sonnet-4-6")

		require.Equal(t, "web_search", req.RequestType)
		require.Equal(t, "gemini-2.5-flash", req.Model)
		require.Len(t, req.Request.Tools, 1)
		require.NotNil(t, req.Request.Tools[0].GoogleSearch)
		require.Nil(t, req.Request.ToolConfig.IncludeServerSideToolInvocations)
		require.NotContains(t, raw, "includeServerSideToolInvocations")
	})
}

func TestBuildParts_DocumentBecomesInlineData(t *testing.T) {
	content := `[
		{"type":"text","text":"read this"},
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}
	]`
	parts, err := buildParts(json.RawMessage(content), map[string]string{}, true, false)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	require.NotNil(t, parts[1].InlineData)
	require.Equal(t, "application/pdf", parts[1].InlineData.MimeType)
	require.Equal(t, "JVBERi0=", parts[1].InlineData.Data)
}

// TestToolConfigAlwaysPresent ensures toolConfig is always emitted, including for
// reasoning models without any tools: upstream rejects requests that omit it.
func TestToolConfigAlwaysPresent(t *testing.T) {
	cases := []struct {
		name  string
		model string
		tools []ClaudeTool
	}{
		{name: "reasoning model without tools", model: "gemini-3.1-pro-high"},
		{name: "reasoning model with tools", model: "gemini-3.1-pro-high", tools: []ClaudeTool{{
			Name:        "web_search",
			Description: "Search the web",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		}}},
		{name: "non-reasoning model without tools", model: "gemini-3.1-pro"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claudeReq := &ClaudeRequest{
				Model:    tc.model,
				Messages: []ClaudeMessage{{Role: "user", Content: json.RawMessage(`"Hello"`)}},
				Tools:    tc.tools,
			}
			body, err := TransformClaudeToGeminiWithOptions(claudeReq, "project-1", tc.model, DefaultTransformOptions())
			require.NoError(t, err)

			var req V1InternalRequest
			require.NoError(t, json.Unmarshal(body, &req))
			require.NotNil(t, req.Request.ToolConfig, "toolConfig must be present")
			require.NotNil(t, req.Request.ToolConfig.FunctionCallingConfig)
			require.Equal(t, "VALIDATED", req.Request.ToolConfig.FunctionCallingConfig.Mode)
		})
	}
}

func TestTransformClaudeToGemini_ToolResultImagesReachUpstream(t *testing.T) {
	claudeReq := &ClaudeRequest{
		Model: "claude-sonnet-4-5",
		Messages: []ClaudeMessage{
			{
				Role: "assistant",
				Content: json.RawMessage(`[
					{"type":"tool_use","id":"toolu_img_1","name":"read_image","input":{"path":"colors.png"}}
				]`),
			},
			{
				Role: "user",
				Content: json.RawMessage(`[
					{
						"type":"tool_result",
						"tool_use_id":"toolu_img_1",
						"content":[
							{"type":"text","text":"loaded colors.png"},
							{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}
						]
					},
					{
						"type":"tool_result",
						"tool_use_id":"toolu_img_1",
						"content":[
							{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"d29ybGQ="}}
						]
					}
				]`),
			},
		},
	}

	body, err := TransformClaudeToGeminiWithOptions(claudeReq, "project-1", "claude-sonnet-4-5", DefaultTransformOptions())
	require.NoError(t, err)

	var req V1InternalRequest
	require.NoError(t, json.Unmarshal(body, &req))
	require.Len(t, req.Request.Contents, 2)

	userParts := req.Request.Contents[1].Parts
	require.Len(t, userParts, 4)

	require.NotNil(t, userParts[0].FunctionResponse)
	require.Equal(t, "read_image", userParts[0].FunctionResponse.Name)
	require.Equal(t, "toolu_img_1", userParts[0].FunctionResponse.ID)
	require.Equal(t, "loaded colors.png", userParts[0].FunctionResponse.Response["result"])

	require.NotNil(t, userParts[1].FunctionResponse)
	require.Equal(t, "read_image", userParts[1].FunctionResponse.Name)
	require.Equal(t, "Command executed successfully.", userParts[1].FunctionResponse.Response["result"])

	require.NotNil(t, userParts[2].InlineData)
	require.Equal(t, "image/png", userParts[2].InlineData.MimeType)
	require.Equal(t, "aGVsbG8=", userParts[2].InlineData.Data)

	require.NotNil(t, userParts[3].InlineData)
	require.Equal(t, "image/jpeg", userParts[3].InlineData.MimeType)
	require.Equal(t, "d29ybGQ=", userParts[3].InlineData.Data)
}

func TestBuildParts_ParallelResultsWithInterleavedNotice(t *testing.T) {
	for _, multimodal := range []bool{false, true} {
		t.Run(fmt.Sprintf("multimodal=%t", multimodal), func(t *testing.T) {
			content := json.RawMessage(`[
				{"type":"tool_result","tool_use_id":"image-1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]},
				{"type":"text","text":"Keep this notice."},
				{"type":"tool_result","tool_use_id":"image-2","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}
			]`)
			parts, err := buildParts(content, map[string]string{"image-1": "Read", "image-2": "Read"}, true, multimodal)
			require.NoError(t, err)
			for i, id := range []string{"image-1", "image-2"} {
				require.NotNil(t, parts[i].FunctionResponse)
				require.Equal(t, id, parts[i].FunctionResponse.ID)
			}
			require.Equal(t, "Keep this notice.", parts[2].Text)
			if multimodal {
				require.Len(t, parts, 3)
				require.Equal(t, "aGVsbG8=", parts[0].FunctionResponse.Parts[0].InlineData.Data)
				require.Equal(t, "JVBERi0=", parts[1].FunctionResponse.Parts[0].InlineData.Data)
			} else {
				require.Len(t, parts, 5)
				require.Equal(t, "aGVsbG8=", parts[3].InlineData.Data)
				require.Equal(t, "application/pdf", parts[4].InlineData.MimeType)
				require.Equal(t, "JVBERi0=", parts[4].InlineData.Data)
			}
		})
	}
}
