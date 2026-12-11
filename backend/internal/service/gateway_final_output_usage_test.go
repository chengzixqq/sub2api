//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeFinalOutputUsageWithCacheTTLAndCompaction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []struct {
		name, accountMode string
		beta, compaction  bool
	}{
		{"plain", "", false, false},
		{"account TTL 5m", "account/5m", false, false},
		{"account TTL 1h", "account/1h", false, false},
		{"global TTL", "global", false, false},
		{"beta", "", true, false},
		{"beta with compaction", "", true, true},
		{"TTL with compaction", "account/1h", true, true},
	} {
		for _, startTokens := range []int{3, 5} {
			for _, final := range []struct {
				name, field string
				want        int
			}{
				{"corrected", `"output_tokens":1`, 1},
				{"larger", `"output_tokens":8`, 8},
				{"missing", `"input_tokens":2`, 5},
				{"null", `"output_tokens":null`, 5},
				{"zero", `"output_tokens":0`, 5},
				{"negative", `"output_tokens":-1`, 5},
			} {
				t.Run(fmt.Sprintf("%s/start=%d/%s", mode.name, startTokens, final.name), func(t *testing.T) {
					account := &Account{ID: 701}
					service := newMinimalGatewayService()
					if mode.accountMode != "" {
						var settings *SettingService
						account, settings, _ = cacheTTLOverrideBoundaryAccount(t, mode.accountMode)
						service.settingService = settings
					}
					iterations := ""
					if mode.compaction {
						iterations = `,"iterations":[{"type":"compaction","input_tokens":10,"output_tokens":2}]`
					}
					stream := fmt.Sprintf("event: message_start\ndata: "+`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":%d,"cache_creation_input_tokens":4}}}`+"\n\n", startTokens)
					stream += "event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{` + final.field + iterations + `}}` + "\n\n"
					stream += "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"

					recorder := httptest.NewRecorder()
					ctx, _ := gin.CreateTestContext(recorder)
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
					if mode.beta {
						ctx.Request.Header.Set("Anthropic-Beta", "compact-2026-01-12")
					}
					response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
					result, err := service.handleStreamingResponse(context.Background(), response, ctx, account, time.Now(), "claude-sonnet-4", "claude-sonnet-4", false)
					require.NoError(t, err)
					wantOutput := final.want
					if wantOutput == 5 && startTokens == 3 {
						wantOutput = 3
					}
					require.Equal(t, wantOutput, result.usage.OutputTokens)
					require.Equal(t, 2, result.usage.InputTokens)
					require.Equal(t, 4, result.usage.CacheCreationInputTokens)
					require.Equal(t, "max_tokens", result.usage.StopReason)
					if mode.compaction {
						require.True(t, result.usage.HasCompactionUsage())
						bill := (&ForwardResult{Usage: *result.usage}).withCompactionUsage(context.Background())
						require.Equal(t, wantOutput+2, bill.Usage.OutputTokens)
					}
					if final.name == "corrected" {
						var terminal gjson.Result
						for _, line := range strings.Split(recorder.Body.String(), "\n") {
							if data, ok := extractAnthropicSSEDataLine(line); ok && gjson.Get(data, "delta.stop_reason").String() == "max_tokens" {
								terminal = gjson.Parse(data)
							}
						}
						require.Equal(t, int64(1), terminal.Get("usage.output_tokens").Int())
						log := recordCompactionUsage(t, *result.usage, true, false, "")
						billedOutput := 1
						if mode.compaction {
							billedOutput += 2
						}
						require.Equal(t, billedOutput, log.OutputTokens)
					}
				})
			}
		}
	}
}

func TestClaudeFinalOutputUsage(t *testing.T) {
	parsers := messageStartUsageParsers()
	parsers["antigravity"] = func(event string, usage *ClaudeUsage) {
		(&AntigravityGatewayService{}).extractSSEUsage("data: "+event, usage)
	}
	parsers["typed"] = func(event string, usage *ClaudeUsage) {
		observeClaudeIterationEvent(event, usage)
		var typed apicompat.AnthropicStreamEvent
		require.NoError(t, json.Unmarshal([]byte(event), &typed))
		if typed.Message != nil {
			mergeAnthropicUsage(usage, typed.Message.Usage, typed.Type)
		}
		if typed.Usage != nil {
			mergeAnthropicUsage(usage, *typed.Usage, typed.Type)
		}
	}
	for name, parse := range parsers {
		for _, tc := range []struct {
			name, final string
			want        int
		}{
			{"corrected final count", `"output_tokens":1`, 1},
			{"larger final count", `"output_tokens":8`, 8},
			{"missing final count", `"input_tokens":2`, 5},
			{"null final count", `"output_tokens":null`, 5},
			{"zero final count", `"output_tokens":0`, 5},
			{"negative final count", `"output_tokens":-1`, 5},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				var usage ClaudeUsage
				parse(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":5}}}`, &usage)
				parse(`{"type":"message_delta","usage":{"output_tokens":3}}`, &usage)
				require.Equal(t, 5, usage.OutputTokens)
				parse(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{`+tc.final+`}}`, &usage)
				parse(`{"type":"message_stop"}`, &usage)
				require.Equal(t, tc.want, usage.OutputTokens)
				require.Equal(t, 2, usage.InputTokens)
				require.Equal(t, "max_tokens", usage.StopReason)
			})
		}
	}
}

func TestClaudeBridgesUseFinalOutputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, startTokens := range []int{3, 5} {
		for _, adapter := range []string{"responses", "chat", "native responses", "native chat"} {
			for _, streaming := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/%s/stream=%t", startTokens, adapter, streaming), func(t *testing.T) {
					const model = "claude-opus-5-5"
					stream := fmt.Sprintf("event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_budget","type":"message","role":"assistant","model":%q,"content":[],"usage":{"input_tokens":2,"output_tokens":%d}}}`+"\n\n", model, startTokens)
					stream += "event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n"
					stream += "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Here's a warm"}}` + "\n\n"
					stream += "event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n"
					stream += "event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":1}}` + "\n\n"
					stream += "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
					recorder := httptest.NewRecorder()
					ctx, _ := gin.CreateTestContext(recorder)
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					response := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
					var output int
					var err error
					switch adapter {
					case "responses":
						var result *ForwardResult
						service := &GatewayService{}
						if streaming {
							result, err = service.handleResponsesStreamingResponse(response, ctx, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						} else {
							result, err = service.handleResponsesBufferedStreamingResponse(response, ctx, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						}
						require.NotNil(t, result)
						output = result.Usage.OutputTokens
					case "chat":
						var result *ForwardResult
						service := &GatewayService{}
						if streaming {
							result, err = service.handleCCStreamingFromAnthropic(response, ctx, model, model, nil, time.Now())
						} else {
							result, err = service.handleCCBufferedFromAnthropic(response, ctx, model, model, nil, time.Now())
						}
						require.NotNil(t, result)
						output = result.Usage.OutputTokens
					case "native responses":
						var result *OpenAIForwardResult
						service := &OpenAIGatewayService{}
						if streaming {
							result, err = service.handleResponsesStreamingFromNativeAnthropic(response, ctx, model, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						} else {
							result, err = service.handleResponsesBufferedFromNativeAnthropic(response, ctx, model, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						}
						require.NotNil(t, result)
						output = result.Usage.OutputTokens
					case "native chat":
						var result *OpenAIForwardResult
						service := &OpenAIGatewayService{}
						if streaming {
							result, err = service.handleCCStreamingFromNativeAnthropic(response, ctx, model, model, model, nil, time.Now())
						} else {
							result, err = service.handleCCBufferedFromNativeAnthropic(response, ctx, model, model, model, nil, time.Now())
						}
						require.NotNil(t, result)
						output = result.Usage.OutputTokens
					}
					require.NoError(t, err)
					require.Equal(t, 1, output)
					require.Equal(t, http.StatusOK, recorder.Code)
					require.Contains(t, recorder.Body.String(), "Here's a warm")
					usagePath := "usage.output_tokens"
					if strings.HasSuffix(adapter, "chat") {
						usagePath = "usage.completion_tokens"
					}
					body := recorder.Body.String()
					if streaming {
						for _, line := range strings.Split(body, "\n") {
							payload := strings.TrimPrefix(line, "data: ")
							if gjson.Get(payload, "type").Str == "response.incomplete" {
								body = gjson.Get(payload, "response").Raw
								break
							}
							if gjson.Get(payload, "usage.completion_tokens").Exists() {
								body = payload
							}
						}
					}
					require.Equal(t, int64(1), gjson.Get(body, usagePath).Int(), body)
				})
			}
		}
	}
}
