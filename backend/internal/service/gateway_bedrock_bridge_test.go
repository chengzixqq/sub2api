//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func forwardBedrockBridgeForTest(ctx context.Context, svc *GatewayService, c *gin.Context, account *Account, body []byte, endpoint string, parsed *ParsedRequest) (*ForwardResult, error) {
	if endpoint == "chat" {
		return svc.ForwardAsChatCompletions(ctx, c, account, body, parsed)
	}
	return svc.ForwardAsResponses(ctx, c, account, body, parsed)
}

func TestBedrockBridgesRouteAndDecode(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, auth := range []string{"apikey", "sigv4"} {
				for _, tc := range []struct{ name, chat, responses, want string }{
					{name: "omitted"},
					{name: "null", chat: `,"max_tokens":null,"max_completion_tokens":null`, responses: `,"max_output_tokens":null`},
					{name: "positive", chat: `,"max_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
					{name: "completion_precedence", chat: `,"max_tokens":4096,"max_completion_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
					{name: "null_completion_fallback", chat: `,"max_tokens":2048,"max_completion_tokens":null`, responses: `,"max_output_tokens":2048`, want: "2048"},
				} {
					t.Run(fmt.Sprintf("%s/stream=%t/%s/%s", endpoint, stream, auth, tc.name), func(t *testing.T) {
						account := newBedrockErrorTestAccount()
						account.Credentials["model_mapping"] = map[string]any{"client-alias": "claude-sonnet-4-5"}
						account.Credentials["auth_mode"] = auth
						account.Credentials["aws_access_key_id"] = "test-access-key"
						account.Credentials["aws_secret_access_key"] = "test-secret-key"
						account.Credentials["aws_session_token"] = "test-session-token"
						input := `"messages":[{"role":"user","content":"hello"}],"reasoning_effort":"high"` + tc.chat
						if endpoint == "responses" {
							input = `"input":"hello","reasoning":{"effort":"high"}` + tc.responses
						}
						body := []byte(fmt.Sprintf(`{"model":"client-alias","stream":%t,%s}`, stream, input))
						c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
						meter := StreamOutputMeterFor(c)
						defer meter.Release()
						resp := bedrockBridgeStreamResponse()
						tracked := &passthroughCloseTrackingReadCloser{Reader: resp.Body}
						resp.Body = tracked
						upstream := &httpUpstreamRecorder{resp: resp}
						svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
						accepted := 0
						result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, account, body, endpoint, &ParsedRequest{OnUpstreamAccepted: func() { accepted++ }})
						require.NotNil(t, upstream.lastReq)
						require.Equal(t, "https", upstream.lastReq.URL.Scheme)
						require.Equal(t, "bedrock-runtime.us-east-1.amazonaws.com", upstream.lastReq.URL.Host)
						require.Equal(t, "/model/us.anthropic.claude-sonnet-4-5-20250929-v1%3A0/invoke-with-response-stream", upstream.lastReq.URL.EscapedPath())
						require.Empty(t, upstream.lastReq.URL.RawQuery)
						if auth == "apikey" {
							require.Equal(t, "Bearer bedrock-key", upstream.lastReq.Header.Get("Authorization"))
							require.Empty(t, upstream.lastReq.Header.Get("X-Amz-Security-Token"))
						} else {
							require.Contains(t, upstream.lastReq.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test-access-key/")
							require.Contains(t, upstream.lastReq.Header.Get("Authorization"), "/us-east-1/bedrock/aws4_request")
							require.NotEmpty(t, upstream.lastReq.Header.Get("X-Amz-Date"))
							require.Equal(t, "test-session-token", upstream.lastReq.Header.Get("X-Amz-Security-Token"))
						}
						require.Empty(t, upstream.lastReq.Header.Get("X-Api-Key"))
						require.Equal(t, "bedrock-2023-05-31", gjson.GetBytes(upstream.lastBody, "anthropic_version").String())
						require.False(t, gjson.GetBytes(upstream.lastBody, "model").Exists())
						require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Exists())
						require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "max_tokens").Raw)
						require.Equal(t, "enabled", gjson.GetBytes(upstream.lastBody, "thinking.type").String())
						require.NotContains(t, string(upstream.lastBody), "test-secret-key")
						require.NoError(t, err, recorder.Body.String())
						require.NotNil(t, result)
						require.Equal(t, 1, accepted)
						require.Equal(t, "bedrock-bridge-request", result.RequestID)
						require.Equal(t, model, result.UpstreamModel)
						require.Equal(t, model, meter.sentModel)
						require.Equal(t, "client-alias", result.Model)
						require.Equal(t, stream, result.Stream)
						require.Equal(t, 93, result.Usage.InputTokens)
						require.Equal(t, 7, result.Usage.CacheReadInputTokens)
						require.Equal(t, 18, result.Usage.OutputTokens)
						require.True(t, tracked.closed)
						require.Contains(t, recorder.Body.String(), "pong")
						require.NotContains(t, recorder.Body.String(), "amazon-bedrock-invocationMetrics")
						usage := gjson.Get(recorder.Body.String(), "usage")
						if stream {
							require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
							terminalUsageCount := 0
							for _, line := range strings.Split(recorder.Body.String(), "\n") {
								if !strings.HasPrefix(line, "data: ") {
									continue
								}
								payload := strings.TrimPrefix(line, "data: ")
								if endpoint == "responses" && gjson.Get(payload, "type").String() == "response.completed" {
									usage = gjson.Get(payload, "response.usage")
									terminalUsageCount++
								} else if endpoint == "chat" && gjson.Get(payload, "usage").IsObject() {
									usage = gjson.Get(payload, "usage")
									terminalUsageCount++
								}
							}
							require.Equal(t, 1, terminalUsageCount)
						} else {
							require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
						}
						require.True(t, usage.IsObject(), recorder.Body.String())
						require.EqualValues(t, 118, usage.Get("total_tokens").Int())
						if endpoint == "chat" {
							require.EqualValues(t, 100, usage.Get("prompt_tokens").Int())
							require.EqualValues(t, 18, usage.Get("completion_tokens").Int())
							require.EqualValues(t, 7, usage.Get("prompt_tokens_details.cached_tokens").Int())
						} else {
							require.EqualValues(t, 100, usage.Get("input_tokens").Int())
							require.EqualValues(t, 18, usage.Get("output_tokens").Int())
							require.EqualValues(t, 7, usage.Get("input_tokens_details.cached_tokens").Int())
						}
					})
				}
			}
		}
	}
}

func TestBedrockBridgesMapModelBeforeThinkingConversion(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, mapped := range []string{"claude-opus-4-7", "us.anthropic.claude-opus-4-7-v1"} {
			t.Run(endpoint+"/"+mapped, func(t *testing.T) {
				account := newBedrockErrorTestAccount()
				account.Credentials["aws_region"] = "eu-west-1"
				account.Credentials["model_mapping"] = map[string]any{"client-alias": mapped}
				body := []byte(`{"model":"client-alias","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"high"}`)
				if endpoint == "responses" {
					body = []byte(`{"model":"client-alias","input":"hello","reasoning":{"effort":"high"}}`)
				}
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
				meter := StreamOutputMeterFor(c)
				defer meter.Release()
				upstream := &httpUpstreamRecorder{resp: bedrockBridgeStreamResponse()}
				svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
				result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, account, body, endpoint, nil)
				require.NoError(t, err, recorder.Body.String())
				require.Equal(t, "bedrock-runtime.eu-west-1.amazonaws.com", upstream.lastReq.URL.Host)
				require.Equal(t, "/model/eu.anthropic.claude-opus-4-7-v1/invoke-with-response-stream", upstream.lastReq.URL.Path)
				require.Equal(t, "adaptive", gjson.GetBytes(upstream.lastBody, "thinking.type").String())
				require.False(t, gjson.GetBytes(upstream.lastBody, "thinking.budget_tokens").Exists())
				require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
				require.Equal(t, "eu.anthropic.claude-opus-4-7-v1", result.UpstreamModel)
				require.Equal(t, result.UpstreamModel, meter.sentModel)
			})
		}
	}
}

func TestBedrockBridgesRejectBrokenEventStream(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, failure := range []string{"exception", "crc", "missing_stop", "trailing_exception", "trailing_crc", "trailing_error"} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", endpoint, stream, failure), func(t *testing.T) {
					var frames bytes.Buffer
					frames.Write(bedrockChunkFrame(`{"type":"message_start","message":{"id":"msg_partial","type":"message","role":"assistant","content":[],"usage":{"input_tokens":20,"output_tokens":1}}}`))
					frames.Write(bedrockChunkFrame(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
					frames.Write(bedrockChunkFrame(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial content"}}`))
					frames.Write(bedrockChunkFrame(`{"type":"content_block_stop","index":0}`))
					frames.Write(bedrockChunkFrame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`))
					if strings.HasPrefix(failure, "trailing_") {
						frames.Write(bedrockChunkFrame(`{"type":"message_stop"}`))
					}
					switch failure {
					case "exception", "trailing_exception":
						frames.Write(buildBedrockEventStreamFrame(map[string]string{":exception-type": "internalServerException", ":message-type": "exception"}, []byte(`{"message":"Overloaded"}`)))
					case "crc", "trailing_crc":
						broken := bedrockChunkFrame(`{"type":"message_stop"}`)
						broken[len(broken)-1] ^= 1
						frames.Write(broken)
					case "trailing_error":
						frames.Write(bedrockChunkFrame(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
					}
					resp := bedrockBridgeStreamResponse()
					tracked := &passthroughCloseTrackingReadCloser{Reader: &frames}
					resp.Body = tracked
					upstream := &httpUpstreamRecorder{resp: resp}
					svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
					c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
					result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
					require.Error(t, err)
					require.NotNil(t, result)
					require.Equal(t, 20, result.Usage.InputTokens)
					require.Equal(t, 8, result.Usage.OutputTokens)
					require.Equal(t, "bedrock-bridge-request", result.RequestID)
					require.True(t, tracked.closed)
					require.Len(t, upstream.requests, 1)
					if stream {
						require.Contains(t, recorder.Body.String(), "partial content")
						if endpoint == "responses" {
							require.True(t, WriteAnthropicCompatResponsesStreamError(c, http.StatusBadGateway, "upstream_error", "upstream failed"))
							require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: response.failed\n"))
						}
					}
					requireBedrockBridgeNoSuccess(t, endpoint, stream, recorder.Body.String())
				})
			}
		}
	}
}

func requireBedrockBridgeNoSuccess(t *testing.T, endpoint string, stream bool, body string) {
	t.Helper()
	if !stream {
		require.Empty(t, body)
		return
	}
	require.NotContains(t, body, "[DONE]")
	if endpoint == "responses" {
		require.NotContains(t, body, "event: response.completed\n")
		require.NotContains(t, body, "event: response.incomplete\n")
		return
	}
	for _, line := range strings.Split(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		require.False(t, gjson.Get(payload, "usage").IsObject(), payload)
		for _, choice := range gjson.Get(payload, "choices").Array() {
			require.Empty(t, choice.Get("finish_reason").String(), payload)
		}
	}
}

func TestBedrockBridgesPreserveErrorUsage(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, compaction := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/compaction=%t", endpoint, stream, compaction), func(t *testing.T) {
					var frames bytes.Buffer
					input := 20
					iterations := ""
					if compaction {
						input = 25
						iterations = `,"iterations":[{"type":"message","input_tokens":25,"output_tokens":1},{"type":"compaction","input_tokens":50,"output_tokens":7,"cache_read_input_tokens":3}]`
					}
					frames.Write(bedrockChunkFrame(fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_error_usage","type":"message","role":"assistant","content":[],"usage":{"input_tokens":%d,"output_tokens":1%s}}}`, input, iterations)))
					if compaction {
						frames.Write(bedrockChunkFrame(`{"type":"message_delta","amazon-bedrock-invocationMetrics":{"inputTokenCount":75,"outputTokenCount":8}}`))
					}
					frames.Write(bedrockChunkFrame(fmt.Sprintf(`{"type":"error","error":{"type":"rate_limit_error","message":"provider limit","usage":{"input_tokens":%d,"output_tokens":8,"cache_read_input_tokens":4}}}`, input)))
					resp := bedrockBridgeStreamResponse()
					tracked := &passthroughCloseTrackingReadCloser{Reader: &frames}
					resp.Body = tracked
					upstream := &httpUpstreamRecorder{resp: resp}
					svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
					c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
					result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
					require.False(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
					require.NotNil(t, result)
					require.Equal(t, input, result.Usage.InputTokens)
					require.Equal(t, 8, result.Usage.OutputTokens)
					require.Equal(t, 4, result.Usage.CacheReadInputTokens)
					require.True(t, tracked.closed)
					require.Len(t, upstream.requests, 1)
					requireBedrockBridgeNoSuccess(t, endpoint, stream, recorder.Body.String())
					if compaction {
						require.True(t, result.Usage.HasCompactionUsage())
						log := recordCompactionUsage(t, result.Usage, stream, false, "")
						require.Equal(t, 75, log.InputTokens)
						require.Equal(t, 15, log.OutputTokens)
						require.Equal(t, 7, log.CacheReadTokens)
					}
				})
			}
		}
	}
}

func TestBedrockBridgesRejectMalformedChunks(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, afterStop := range []bool{false, true} {
				for _, tc := range []struct{ name, payload string }{
					{"invalid_base64", `{"bytes":"%%%"}`},
					{"missing_bytes", `{}`},
					{"empty_bytes", `{"bytes":""}`},
					{"null_bytes", `{"bytes":null}`},
					{"non_string_bytes", `{"bytes":12}`},
					{"invalid_wrapper_json", `{"bytes":"e30="`},
					{"invalid_event_json", `{"bytes":"ew=="}`},
					{"non_object_event", `{"bytes":"bnVsbA=="}`},
				} {
					t.Run(fmt.Sprintf("%s/stream=%t/after_stop=%t/%s", endpoint, stream, afterStop, tc.name), func(t *testing.T) {
						var frames bytes.Buffer
						frames.Write(bedrockChunkFrame(`{"type":"message_start","message":{"id":"msg_bad_chunk","type":"message","role":"assistant","content":[],"usage":{"input_tokens":20,"output_tokens":1,"cache_read_input_tokens":4}}}`))
						frames.Write(bedrockChunkFrame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`))
						if afterStop {
							frames.Write(bedrockChunkFrame(`{"type":"message_stop"}`))
						}
						frames.Write(buildBedrockEventStreamFrame(map[string]string{":event-type": "chunk", ":message-type": "event"}, []byte(tc.payload)))
						frames.Write(bedrockChunkFrame(`{"type":"message_stop"}`))
						resp := bedrockBridgeStreamResponse()
						tracked := &passthroughCloseTrackingReadCloser{Reader: &frames}
						resp.Body = tracked
						upstream := &httpUpstreamRecorder{resp: resp}
						svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
						body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
						c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
						result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
						require.ErrorContains(t, err, "bedrock stream chunk")
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.False(t, failure.ShouldRetryNextAccount())
						require.NotNil(t, result)
						require.Equal(t, 20, result.Usage.InputTokens)
						require.Equal(t, 8, result.Usage.OutputTokens)
						require.Equal(t, 4, result.Usage.CacheReadInputTokens)
						require.True(t, tracked.closed)
						require.Len(t, upstream.requests, 1)
						requireBedrockBridgeNoSuccess(t, endpoint, stream, recorder.Body.String())
					})
				}
			}
		}
	}
}

func TestBedrockBridgesStreamContentBeforeEOF(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			writer := &ccPingResponseWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan string, 32)}
			c, _ := gin.CreateTestContext(writer)
			body := []byte(`{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, bytes.NewReader(body))
			reader, upstreamWriter := io.Pipe()
			t.Cleanup(func() {
				_ = upstreamWriter.Close()
				_ = reader.Close()
			})
			resp := bedrockBridgeStreamResponse()
			resp.Body = reader
			upstream := &httpUpstreamRecorder{resp: resp}
			svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
			finished := make(chan compatStreamOutcome, 1)
			go func() {
				result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
				finished <- compatStreamOutcome{result: result, err: err}
			}()
			var frames bytes.Buffer
			for _, event := range []string{
				`{"type":"message_start","message":{"id":"msg_incremental","type":"message","role":"assistant","content":[],"usage":{"input_tokens":20,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"incremental content"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
				`{"type":"message_stop"}`,
			} {
				frames.Write(bedrockChunkFrame(event))
			}
			_, err := upstreamWriter.Write(frames.Bytes())
			require.NoError(t, err)
			contentSeen := false
			deadline := time.After(5 * time.Second)
			for !contentSeen {
				select {
				case snapshot := <-writer.flushed:
					requireBedrockBridgeNoSuccess(t, endpoint, true, snapshot)
					contentSeen = strings.Contains(snapshot, "incremental content")
				case <-deadline:
					t.Fatal("content did not flush before upstream EOF")
				}
			}
			deadline = time.After(100 * time.Millisecond)
		awaitEOF:
			for {
				select {
				case snapshot := <-writer.flushed:
					requireBedrockBridgeNoSuccess(t, endpoint, true, snapshot)
				case <-deadline:
					break awaitEOF
				}
			}
			require.NoError(t, upstreamWriter.Close())
			select {
			case got := <-finished:
				require.NoError(t, got.err)
				require.NotNil(t, got.result)
				require.Equal(t, 20, got.result.Usage.InputTokens)
				require.Equal(t, 8, got.result.Usage.OutputTokens)
			case <-time.After(5 * time.Second):
				t.Fatal("stream did not finish after upstream EOF")
			}
			if endpoint == "responses" {
				require.Equal(t, 1, strings.Count(writer.Body.String(), "event: response.completed\n"))
			} else {
				require.Equal(t, 1, strings.Count(writer.Body.String(), `"finish_reason":"stop"`))
				require.Equal(t, 1, strings.Count(writer.Body.String(), "data: [DONE]\n\n"))
			}
		})
	}
}

func TestBedrockStreamRejectsMalformedChunkKeepsUsage(t *testing.T) {
	for _, payload := range []string{`{"bytes":"%%%"}`, `{}`, `{"bytes":"ew=="}`} {
		t.Run(payload, func(t *testing.T) {
			var frames bytes.Buffer
			frames.Write(bedrockChunkFrame(`{"type":"message_start","message":{"usage":{"input_tokens":20,"output_tokens":1,"cache_read_input_tokens":4}}}`))
			frames.Write(bedrockChunkFrame(`{"type":"message_delta","usage":{"output_tokens":8}}`))
			frames.Write(buildBedrockEventStreamFrame(map[string]string{":event-type": "chunk", ":message-type": "event"}, []byte(payload)))
			frames.Write(bedrockChunkFrame(`{"type":"message_stop"}`))
			resp := bedrockBridgeStreamResponse()
			resp.Body = io.NopCloser(&frames)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/messages", nil)
			result, err := newMinimalGatewayService().handleBedrockStreamingResponse(t.Context(), resp, c, newBedrockErrorTestAccount(), time.Now(), "claude-sonnet-4-5")
			require.ErrorContains(t, err, "bedrock stream chunk")
			require.NotNil(t, result)
			require.Equal(t, 20, result.usage.InputTokens)
			require.Equal(t, 8, result.usage.OutputTokens)
			require.Equal(t, 4, result.usage.CacheReadInputTokens)
			require.NotContains(t, recorder.Body.String(), "event: message_stop\n")
		})
	}
}

func TestBedrockBridgesHTTPFailoverPolicies(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, tc := range []struct {
			name, message string
			status        int
		}{
			{"unavailable", "temporary failure", http.StatusServiceUnavailable},
			{"throttled", "Too many tokens, please wait", http.StatusTooManyRequests},
			{"blocked", "Operation not allowed", http.StatusBadRequest},
			{"use_case_missing", "Model use case details have not been submitted for this account.", http.StatusNotFound},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				tracked := &passthroughCloseTrackingReadCloser{Reader: strings.NewReader(fmt.Sprintf(`{"message":%q}`, tc.message))}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: tc.status, Header: http.Header{"X-Amzn-Requestid": []string{"aws-failed"}}, Body: tracked}}
				repo := &bedrockErrorRepoStub{}
				cfg := messagesClampTestConfig()
				svc := &GatewayService{cfg: cfg, httpUpstream: upstream, rateLimitService: &RateLimitService{accountRepo: repo, cfg: cfg}}
				account := newBedrockErrorTestAccount()
				account.Credentials["model_mapping"] = map[string]any{"scheduled-alias": "claude-sonnet-4-5"}
				body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}],"input":"hello"}`)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
				ctx := WithGatewaySchedulingModel(t.Context(), "scheduled-alias")
				_, err := forwardBedrockBridgeForTest(ctx, svc, c, account, body, endpoint, nil)
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, tc.status, failover.StatusCode)
				require.True(t, failover.ShouldRetryNextAccount())
				require.True(t, tracked.closed)
				require.Empty(t, recorder.Body.String())
				require.Len(t, upstream.requests, 1)
				require.Equal(t, "bedrock-runtime.us-east-1.amazonaws.com", upstream.lastReq.URL.Host)
				require.Equal(t, "Bearer bedrock-key", upstream.lastReq.Header.Get("Authorization"))
				require.Equal(t, "aws-failed", upstream.resp.Header.Get("x-request-id"))
				if tc.status == http.StatusTooManyRequests {
					require.Len(t, repo.modelRateLimitCalls, 1)
					require.Equal(t, "claude-sonnet-4-5", repo.modelRateLimitCalls[0].scope)
					require.Empty(t, repo.rateLimitedAt)
				}
				if tc.name == "blocked" || tc.name == "use_case_missing" {
					require.Equal(t, 1, repo.errorCalls)
				}
			})
		}
	}
}

func TestBedrockBridgesDrainAfterClientCancellation(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", endpoint, stream), func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
				c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				c.Request = c.Request.WithContext(ctx)
				resp := bedrockBridgeStreamResponse()
				data, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				reader, writer := io.Pipe()
				resp.Body = reader
				defer reader.Close()
				go func() {
					defer writer.Close()
					_, _ = writer.Write(data)
				}()
				upstream := &httpUpstreamRecorder{resp: resp}
				svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
				result, err := forwardBedrockBridgeForTest(ctx, svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.True(t, result.ClientDisconnect)
				require.Equal(t, 93, result.Usage.InputTokens)
				require.Equal(t, 18, result.Usage.OutputTokens)
				require.NoError(t, upstream.lastReq.Context().Err())
			})
		}
	}
}

func TestBedrockBridgesPreserveCompactionUsage(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", endpoint, stream), func(t *testing.T) {
				var frames bytes.Buffer
				for _, event := range []string{
					`{"type":"message_start","message":{"id":"msg_compact","type":"message","role":"assistant","content":[],"usage":{"input_tokens":25,"output_tokens":5,"iterations":[{"type":"message","input_tokens":25,"output_tokens":5},{"type":"compaction","input_tokens":50,"output_tokens":7}]}}}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"amazon-bedrock-invocationMetrics":{"inputTokenCount":75,"outputTokenCount":12}}`,
					`{"type":"message_stop"}`,
				} {
					frames.Write(bedrockChunkFrame(event))
				}
				resp := bedrockBridgeStreamResponse()
				resp.Body = io.NopCloser(&frames)
				upstream := &httpUpstreamRecorder{resp: resp}
				svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
				body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
				c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
				result, err := forwardBedrockBridgeForTest(t.Context(), svc, c, newBedrockErrorTestAccount(), body, endpoint, nil)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 25, result.Usage.InputTokens)
				require.Equal(t, 5, result.Usage.OutputTokens)
				require.True(t, result.Usage.HasCompactionUsage())
				log := recordCompactionUsage(t, result.Usage, stream, false, "")
				require.Equal(t, 75, log.InputTokens)
				require.Equal(t, 12, log.OutputTokens)
			})
		}
	}
}

func TestVertexAnthropicBridgesUseVertexRoute(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			account := &Account{ID: 78, Platform: PlatformAnthropic, Type: AccountTypeServiceAccount, Credentials: map[string]any{
				"service_account_json": map[string]any{"project_id": "vertex-proj", "client_email": "svc@vertex-proj.iam.gserviceaccount.com", "private_key": "cached-key"},
				"location":             "us-central1",
			}}
			upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
			svc := &GatewayService{
				cfg: messagesClampTestConfig(), httpUpstream: upstream,
				claudeTokenProvider: NewClaudeTokenProvider(nil, &fakeGeminiTokenCache{token: "vertex-token"}, nil),
			}
			body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"input":"hello"}`)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
			_, err := forwardBedrockBridgeForTest(t.Context(), svc, c, account, body, endpoint, nil)
			require.NoError(t, err, recorder.Body.String())
			require.Equal(t, "us-central1-aiplatform.googleapis.com", upstream.lastReq.URL.Host)
			require.Equal(t, "/v1/projects/vertex-proj/locations/us-central1/publishers/anthropic/models/claude-sonnet-4-6:streamRawPredict", upstream.lastReq.URL.Path)
			require.Equal(t, "Bearer vertex-token", getHeaderRaw(upstream.lastReq.Header, "authorization"))
			require.Equal(t, vertexAnthropicVersion, gjson.GetBytes(upstream.lastBody, "anthropic_version").String())
			require.False(t, gjson.GetBytes(upstream.lastBody, "model").Exists())
			require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
		})
	}
}
