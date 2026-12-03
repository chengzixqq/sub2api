//go:build unit

package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func nativeMessagesErrorContext() (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	return c, recorder
}

func nativeMessagesErrorAccount(passthrough bool) *Account {
	account := newAnthropicAPIKeyAccountForTest()
	account.Extra["anthropic_passthrough"] = passthrough
	account.Credentials["pool_mode"] = true
	account.Credentials["pool_mode_retry_status_codes"] = []any{float64(401), float64(403), float64(429), float64(500), float64(502), float64(504), float64(529)}
	return account
}

func nativeMessagesOpsEvent(t *testing.T, c *gin.Context, status int, errorType string, passthrough bool) {
	t.Helper()
	value, exists := c.Get(OpsUpstreamErrorsKey)
	require.True(t, exists, "the failed upstream attempt must have an Ops event")
	events, ok := value.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1, "one failed attempt must produce one event")
	raw, err := json.Marshal(events[0])
	require.NoError(t, err)
	require.EqualValues(t, status, gjson.GetBytes(raw, "upstream_status_code").Int())
	require.EqualValues(t, 200, gjson.GetBytes(raw, "upstream_http_status_code").Int())
	require.Equal(t, errorType, gjson.GetBytes(raw, "upstream_error_type").String())
	require.Equal(t, passthrough, events[0].Passthrough)
}

func TestNativeMessagesHTTP200ErrorsDeferRendering(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			for _, tc := range []struct {
				errorType string
				status    int
				retry     bool
			}{
				{"rate_limit_error", 429, true},
				{"overloaded_error", 529, true},
				{"api_error", 500, true},
				{"timeout_error", 504, true},
				{"authentication_error", 401, true},
				{"permission_error", 403, true},
				{"invalid_request_error", 400, false},
				{"request_too_large", 413, false},
				{"not_found_error", 404, false},
				{"billing_error", 402, false},
				{"conflict_error", 409, false},
				{"unrecognized_provider_error", 502, true},
				{"api_connection_error", 502, true},
			} {
				t.Run(fmt.Sprintf("passthrough=%t/stream=%t/%s", passthrough, streaming, tc.errorType), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					body := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"native failure"},"request_id":"req_native"}`, tc.errorType)
					wire := body
					if streaming {
						wire = "data: " + body + "\n\n"
					}
					upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"X-Request-Id": {"req_native"}}, Body: io.NopCloser(strings.NewReader(wire))}}
					svc := newForwardPartialUsageServiceForTest(upstream)
					request := fmt.Sprintf(`{"model":"claude-fable-5","stream":%t,"max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`, streaming)
					parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(request)), PlatformAnthropic)
					require.NoError(t, err)
					result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Nil(t, result)
					require.Equal(t, tc.status, failure.StatusCode)
					require.True(t, failure.SemanticError)
					require.Equal(t, tc.retry, failure.ShouldRetryNextAccount())
					require.Equal(t, tc.retry, failure.RetryableOnSameAccount)
					require.JSONEq(t, body, string(failure.ResponseBody))
					require.Empty(t, recorder.Body.String())
					require.False(t, c.Writer.Written())
					require.False(t, IsResponseCommitted(c))
					nativeMessagesOpsEvent(t, c, tc.status, tc.errorType, passthrough)
				})
			}
		}
	}
}

func TestNativeMessagesStreamErrorFrameBoundaries(t *testing.T) {
	const body = `{"type":"error","error":{"type":"rate_limit_error","message":"native failure"}}`
	for _, passthrough := range []bool{false, true} {
		for _, frame := range []string{
			"event: error\ndata: " + body + "\n\n",
			"data: " + body,
			"event: ping\ndata: " + body + "\n\n",
			" \tevent: ping\n \tdata: " + body + "\n\n",
			"id: upstream\nevent: error\ndata: {\ndata: \"type\":\"error\",\ndata: \"error\":{\"type\":\"rate_limit_error\",\"message\":\"native failure\"}}",
		} {
			t.Run(fmt.Sprintf("passthrough=%t/%q", passthrough, frame), func(t *testing.T) {
				c, recorder := nativeMessagesErrorContext()
				svc := newMinimalGatewayService()
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(frame))}
				var err error
				if passthrough {
					_, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
				} else {
					_, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
				}
				var streamError *sseStreamErrorEventError
				require.ErrorAs(t, err, &streamError)
				require.JSONEq(t, body, streamError.RawData)
				require.Empty(t, recorder.Body.String(), "no raw line from an error frame may reach the client")
				require.False(t, c.Writer.Written())
			})
		}
	}
}

func TestNativeMessagesStreamFailureBeforeAndAfterOutput(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, output := range []string{"", ": queue ping\n\n", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n"} {
			for _, readError := range []error{nil, io.ErrUnexpectedEOF, context.Canceled, context.DeadlineExceeded, &net.OpError{Op: "read", Err: context.DeadlineExceeded}} {
				t.Run(fmt.Sprintf("passthrough=%t/output=%q/error=%v", passthrough, output, readError), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					svc := newMinimalGatewayService()
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(output), err: readError}}
					var result *streamingResult
					var err error
					if passthrough {
						result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
					} else {
						result, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
					}
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.NotNil(t, result)
					require.False(t, result.clientDisconnect, "an active client's upstream deadline is an upstream failure")
					status, errorType := 502, "upstream_disconnected"
					if errors.Is(readError, context.DeadlineExceeded) {
						status, errorType = 504, "timeout_error"
					}
					require.Equal(t, status, failure.StatusCode)
					retry := output == "" && readError != nil
					require.Equal(t, retry, failure.ShouldRetryNextAccount())
					require.Equal(t, retry, failure.RetryableOnSameAccount)
					require.NotContains(t, recorder.Body.String(), `"type":"error"`, "handler owns the final wire error")
					if output == "" {
						require.False(t, c.Writer.Written())
					}
					if strings.Contains(output, "input_tokens") {
						require.Equal(t, 7, result.usage.InputTokens)
					}
					nativeMessagesOpsEvent(t, c, status, errorType, passthrough)
				})
			}
		}
	}
}

func TestNativeMessagesStreamFinalTerminalFrame(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, terminal := range []string{"data: {\"type\":\"message_stop\"}", "event: message_stop", "data: [DONE]"} {
			for _, readError := range []error{nil, io.ErrUnexpectedEOF} {
				t.Run(fmt.Sprintf("passthrough=%t/%s/readError=%v", passthrough, terminal, readError), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					svc := newMinimalGatewayService()
					wire := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n" + terminal
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(wire), err: readError}}
					var result *streamingResult
					var err error
					if passthrough {
						result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
					} else {
						result, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
					}
					require.NoError(t, err)
					require.Equal(t, 7, result.usage.InputTokens)
					require.Contains(t, recorder.Body.String(), terminal)
				})
			}
		}
	}
}

func TestNativeMessagesPassthroughPreservesSuccessfulFrameBytes(t *testing.T) {
	c, recorder := nativeMessagesErrorContext()
	svc := newMinimalGatewayService()
	wire := ": upstream\r\nid: 42\r\nevent: message_start\r\ndata: {\r\ndata: \"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\r\n\r\n" +
		"event: message_stop\r\ndata: {\"type\":\"message_stop\"}"
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire))}
	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
	require.NoError(t, err)
	require.Equal(t, wire, recorder.Body.String())
	require.Equal(t, 7, result.usage.InputTokens)
}

func TestNativeMessagesIdleFailureDefersRendering(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, output := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/output=%t", passthrough, output), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					svc := newMinimalGatewayService()
					svc.cfg.Gateway.StreamDataIntervalTimeout = 1
					reader, writer := io.Pipe()
					defer writer.Close()
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader}
					if output {
						go func() {
							_, _ = io.WriteString(writer, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n")
						}()
					}
					var result *streamingResult
					var err error
					if passthrough {
						result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
					} else {
						result, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
					}
					require.ErrorIs(t, err, ErrUpstreamIdleTimeout)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, 504, failure.StatusCode)
					require.False(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
					require.NotNil(t, result)
					require.NotContains(t, recorder.Body.String(), `"type":"error"`)
					nativeMessagesOpsEvent(t, c, 504, "timeout_error", passthrough)
				})
			})
		}
	}
}

func TestNativeMessagesCanceledStreamDoesNotRecordUpstreamFailure(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			c.Request = c.Request.WithContext(ctx)
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{err: context.Canceled}}
			svc := newMinimalGatewayService()
			var result *streamingResult
			var err error
			if passthrough {
				result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
			} else {
				result, err = svc.handleStreamingResponse(ctx, resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
			}
			require.ErrorIs(t, err, context.Canceled)
			var failure *UpstreamFailoverError
			require.False(t, errors.As(err, &failure))
			require.True(t, result.clientDisconnect)
			require.Empty(t, recorder.Body.String())
			_, exists := c.Get(OpsUpstreamErrorsKey)
			require.False(t, exists)
		})
	}
}

func TestNativeMessagesHTTP200JSONErrorForStreamingRequest(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			body := "{\n\n\"type\":\"error\",\n\"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad field\"}\n}"
			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}}
			svc := newForwardPartialUsageServiceForTest(upstream)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-fable-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
			require.NoError(t, err)
			_, err = svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, 400, failure.StatusCode)
			require.JSONEq(t, body, string(failure.ResponseBody))
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestNativeMessagesHTTP200ErrorIgnoresUnrelatedUsageShape(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			body := `{"type":"error","error":{"type":"invalid_request_error","message":"bad field"},"usage":"unavailable"}`
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
			svc := newMinimalGatewayService()
			var err error
			if passthrough {
				_, err = svc.handleNonStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true))
			} else {
				_, err = svc.handleNonStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), "model", "model")
			}
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, 400, failure.StatusCode)
			require.False(t, failure.ShouldRetryNextAccount())
			require.JSONEq(t, body, string(failure.ResponseBody))
			require.Empty(t, recorder.Body.String())
			nativeMessagesOpsEvent(t, c, 400, "invalid_request_error", passthrough)
		})
	}
}

func TestNativeMessagesRulesUseSemanticStatusBeforeRendering(t *testing.T) {
	c, recorder := nativeMessagesErrorContext()
	rule := newNonFailoverPassthroughRule(400, "bad field", 422, "correct the field")
	rule.SkipMonitoring = true
	rules := &ErrorPassthroughService{}
	rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
	BindErrorPassthroughService(c, rules)
	body := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad field"}}`)
	svc := newMinimalGatewayService()
	failure := svc.nativeMessagesSemanticFailure(context.Background(), c, nativeMessagesErrorAccount(false), &http.Response{StatusCode: 200, Header: make(http.Header)}, body, "model", "http_error", false)
	require.Empty(t, recorder.Body.String())
	status, errorType, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, failure.StatusCode, failure.ResponseBody, 502, "upstream_error", "fallback")
	require.True(t, matched)
	require.Equal(t, 422, status)
	require.Equal(t, "upstream_error", errorType)
	require.Equal(t, "correct the field", message)
	require.True(t, currentOpsFailureSkipMonitoring(c))
}

func TestNativeMessagesRetryRespectsPoolStatusAndPriorOutput(t *testing.T) {
	for _, pool := range []bool{false, true} {
		for _, priorOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("pool=%t/output=%t", pool, priorOutput), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				if priorOutput {
					_, _ = c.Writer.WriteString(": queued\n\n")
				}
				account := nativeMessagesErrorAccount(false)
				account.Credentials["pool_mode"] = pool
				account.Credentials["pool_mode_retry_status_codes"] = []any{float64(429)}
				svc := newMinimalGatewayService()
				svc.rateLimitService = nil
				resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
				failure := svc.sseStreamErrorEventFailover(context.Background(), c, account, resp, `{"type":"error","error":{"type":"rate_limit_error","message":"limited"}}`, "model", priorOutput)
				require.Equal(t, pool && !priorOutput, failure.RetryableOnSameAccount)
				require.Equal(t, !priorOutput, failure.ShouldRetryNextAccount())
				connection := svc.nativeMessagesStreamFailure(c, account, resp, 502, "upstream_disconnected", "disconnected", io.ErrUnexpectedEOF)
				require.ErrorAs(t, connection, &failure)
				require.Equal(t, !priorOutput, failure.RetryableOnSameAccount)
				require.Equal(t, GatewayFailureReasonStreamReadError, failure.Reason)
			})
		}
	}
}

func TestNativeMessagesSemanticAccountCooldown(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, sse := range []bool{false, true} {
			for _, priorOutput := range []bool{false, true} {
				for _, tc := range []struct {
					errorType string
					status    int
				}{{"rate_limit_error", 429}, {"overloaded_error", 529}} {
					t.Run(fmt.Sprintf("passthrough=%t/sse=%t/output=%t/%s", passthrough, sse, priorOutput, tc.errorType), func(t *testing.T) {
						c, _ := nativeMessagesErrorContext()
						if priorOutput {
							_, _ = c.Writer.WriteString(": queued\n\n")
						}
						account := newAnthropicAPIKeyAccountForTest()
						account.Extra["anthropic_passthrough"] = passthrough
						body := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"busy"}}`, tc.errorType)
						if sse {
							body = "event: error\r\ndata: " + body
						}
						resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
						svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
						repo := &systemOnePolicyAccountRepo{}
						svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
						parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
						require.NoError(t, err)
						_, err = svc.Forward(context.Background(), c, account, parsed)
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, tc.status, failure.StatusCode)
						require.Zero(t, repo.rateLimitedCalls)
						wantOverloads := 0
						if tc.status == 529 {
							wantOverloads = 1
						}
						require.Equal(t, wantOverloads, repo.overloadedCalls)
					})
				}
			}
		}
	}
}

func TestNativeMessagesPassthroughTransportRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pool      bool
		code      int
		wantRetry bool
	}{
		{"ordinary account", false, 502, false},
		{"pool excludes 502", true, 429, false},
		{"pool includes 502", true, 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := nativeMessagesErrorContext()
			account := nativeMessagesErrorAccount(true)
			account.Credentials["pool_mode"] = tc.pool
			account.Credentials["pool_mode_retry_status_codes"] = []any{float64(tc.code)}
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{err: io.ErrUnexpectedEOF}}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
			require.NoError(t, err)
			_, err = svc.Forward(context.Background(), c, account, parsed)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.wantRetry, failure.ShouldRetryNextAccount())
			require.Equal(t, tc.wantRetry, failure.RetryableOnSameAccount)
			require.False(t, c.Writer.Written())
		})
	}
}

func TestNativeMessagesDeterministicDefaultRendering(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, status := range []int{400, 413} {
			t.Run(fmt.Sprintf("stream=%t/status=%d", streaming, status), func(t *testing.T) {
				c, recorder := nativeMessagesErrorContext()
				c.Set(redactUpstreamURLContextKey, true)
				policy := DefaultClaudeCustomizationSettings()
				policy.RequestIDMode = ClaudeRequestIDFill
				c.Set(claudeCustomizationRequestContextKey, claudeCustomizationRequestPolicy{policy: policy})
				headers := http.Header{"Request-Id": {"req_native"}}
				if streaming {
					prepareOfficialResponse(c, policy, headers, nil)
					c.Header("Content-Type", "text/event-stream")
					_, _ = c.Writer.WriteString(": queued\n\n")
				}
				body := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad field at https://private.example/v1/messages?key=secret","param":"messages"}}`)
				failure := &UpstreamFailoverError{StatusCode: status, SemanticError: true, ResponseBody: body, ResponseHeaders: headers}
				require.True(t, failure.WriteMessagesDeterministicDefault(c, streaming))
				require.Equal(t, map[bool]int{false: status, true: 200}[streaming], recorder.Code)
				require.True(t, IsResponseCommitted(c))
				require.NotContains(t, recorder.Body.String(), "private.example")
				require.NotContains(t, recorder.Body.String(), "key=secret")
				require.Contains(t, recorder.Body.String(), `"request_id":"req_native"`)
				if status == 400 {
					require.Contains(t, recorder.Body.String(), "bad field at https://***.***/v1/messages")
					if !streaming {
						require.Equal(t, "messages", gjson.GetBytes(recorder.Body.Bytes(), "error.param").String())
					}
				} else {
					require.Contains(t, recorder.Body.String(), "Request body is too large. Reduce the request size and try again.")
				}
			})
		}
	}
	c, recorder := nativeMessagesErrorContext()
	require.False(t, (&UpstreamFailoverError{StatusCode: 429}).WriteMessagesDeterministicDefault(c, false))
	require.Empty(t, recorder.Body.String())
}

func TestNativeMessagesFinalErrorPreservesPartialUsageAndRecordsOneEvent(t *testing.T) {
	const prefix = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"cache_read_input_tokens\":3}}}\n\n"
	for _, passthrough := range []bool{false, true} {
		for _, readError := range []error{nil, io.ErrUnexpectedEOF} {
			for _, tc := range []struct {
				errorType string
				status    int
			}{{"rate_limit_error", 429}, {"overloaded_error", 529}, {"invalid_request_error", 400}} {
				t.Run(fmt.Sprintf("passthrough=%t/error=%v/%s", passthrough, readError, tc.errorType), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					body := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"native failure"}}`, tc.errorType)
					frame := "id: rejected\r\nevent: error\r\ndata: " + body
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(prefix + frame), err: readError}}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-fable-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
					require.NoError(t, err)
					result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, tc.status, failure.StatusCode)
					require.False(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
					require.NotNil(t, result)
					require.Equal(t, 7, result.Usage.InputTokens)
					require.Equal(t, 3, result.Usage.CacheReadInputTokens)
					require.NotContains(t, recorder.Body.String(), "rejected")
					require.NotContains(t, recorder.Body.String(), `"type":"error"`)
					if passthrough {
						require.Equal(t, prefix, recorder.Body.String())
					}
					nativeMessagesOpsEvent(t, c, tc.status, tc.errorType, passthrough)
				})
			}
		}
	}
}

func TestNativeMessagesCanceledErrorFrameDoesNotRecordUpstreamFailure(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			c.Request = c.Request.WithContext(ctx)
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"failed\"}}"))}
			svc := newMinimalGatewayService()
			var result *streamingResult
			var err error
			if passthrough {
				result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
			} else {
				result, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
			}
			require.Error(t, err)
			var failure *UpstreamFailoverError
			require.False(t, errors.As(err, &failure))
			require.True(t, result.clientDisconnect)
			require.Empty(t, recorder.Body.String())
			_, exists := c.Get(OpsUpstreamErrorsKey)
			require.False(t, exists)
		})
	}
}

func TestNativeMessagesPoolStatusExclusion(t *testing.T) {
	c, _ := nativeMessagesErrorContext()
	account := nativeMessagesErrorAccount(false)
	account.Credentials["pool_mode_retry_status_codes"] = []any{float64(429)}
	svc := newMinimalGatewayService()
	failure := svc.sseStreamErrorEventFailover(context.Background(), c, account, &http.Response{StatusCode: 200, Header: make(http.Header)}, `{"type":"error","error":{"type":"api_error","message":"failed"}}`, "model", false)
	require.Equal(t, 500, failure.StatusCode)
	require.True(t, failure.ShouldRetryNextAccount())
	require.False(t, failure.RetryableOnSameAccount)
}

func TestNativeMessagesReviewQueuePingKeepsSemanticFailover(t *testing.T) {
	for _, pool := range []bool{false, true} {
		for _, passthrough := range []bool{false, true} {
			for _, streaming := range []bool{false, true} {
				for _, emitted := range []bool{false, true} {
					if emitted && !streaming {
						continue
					}
					t.Run(fmt.Sprintf("pool=%t/passthrough=%t/stream=%t/output=%t", pool, passthrough, streaming, emitted), func(t *testing.T) {
						c, recorder := nativeMessagesErrorContext()
						_, _ = c.Writer.WriteString(": queue ping\n\n")
						c.Writer.Flush()
						body := `{"type":"error","error":{"type":"overloaded_error","message":"raw upstream text"}}`
						if streaming {
							body = "event: error\ndata: " + body + "\n\n"
						}
						if emitted {
							body = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n" + body
						}
						resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
						svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
						repo := &systemOnePolicyAccountRepo{}
						svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
						parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, streaming))), PlatformAnthropic)
						require.NoError(t, err)
						account := nativeMessagesErrorAccount(passthrough)
						account.Credentials["pool_mode"] = pool
						result, err := svc.Forward(context.Background(), c, account, parsed)
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, !emitted, failure.ShouldRetryNextAccount())
						require.Equal(t, pool && !emitted, failure.RetryableOnSameAccount)
						if emitted {
							require.Zero(t, repo.overloadedCalls)
							require.Equal(t, 12, result.Usage.InputTokens)
						} else {
							require.Equal(t, map[bool]int{false: 1, true: 0}[pool], repo.overloadedCalls)
							require.Equal(t, ": queue ping\n\n", recorder.Body.String())
						}
					})
				}
			}
		}
	}
}

func TestNativeMessagesReviewTruncatedFrameNeverReachesClient(t *testing.T) {
	const prefix = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"cache_read_input_tokens\":3}}}\n\n"
	const truncated = "event: content_block_delta\ndata: {\"type\":\"content_block_del"
	for _, passthrough := range []bool{false, true} {
		for _, output := range []string{"", prefix} {
			for _, readError := range []error{nil, io.ErrUnexpectedEOF} {
				t.Run(fmt.Sprintf("passthrough=%t/prefix=%t/error=%v", passthrough, output != "", readError), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(output + truncated), err: readError}}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
					require.NoError(t, err)
					result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
					require.Error(t, err)
					require.NotContains(t, recorder.Body.String(), truncated)
					require.NotContains(t, recorder.Body.String(), "content_block_delta")
					if output == "" {
						require.Empty(t, recorder.Body.String())
					} else {
						require.Equal(t, 12, result.Usage.InputTokens)
						require.Equal(t, 3, result.Usage.CacheReadInputTokens)
						require.True(t, strings.HasSuffix(recorder.Body.String(), "\n\n"))
					}
				})
			}
		}
	}
}

func TestNativeMessagesReviewFinalUsageFrameHasErrorBoundary(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, readError := range []error{nil, io.ErrUnexpectedEOF} {
			for _, ending := range []string{"", "\n", "\r\n"} {
				t.Run(fmt.Sprintf("passthrough=%t/error=%v/ending=%q", passthrough, readError, ending), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					wire := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}" + ending
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(wire), err: readError}}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
					require.NoError(t, err)
					result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
					require.Error(t, err)
					require.Equal(t, 5, result.Usage.OutputTokens)
					require.True(t, strings.HasSuffix(recorder.Body.String(), "\n\n"), recorder.Body.String())
					if passthrough {
						require.True(t, strings.HasPrefix(recorder.Body.String(), wire), recorder.Body.String())
					}
				})
			}
		}
	}
}

func TestNativeMessagesReviewPreOutputProtocolFailuresStop(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, invalid := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/invalid=%t", passthrough, invalid), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				wire := strings.Repeat("x", 128*1024)
				if invalid {
					wire = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire)), Request: httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)}
				svc := newMinimalGatewayService()
				svc.cfg.Gateway.MaxLineSize = 64 * 1024
				var err error
				if passthrough {
					_, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
				} else {
					_, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
				}
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
			})
		}
	}
}

func TestNativeMessagesReviewAccountHTTP400SkipsSemanticDefault(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			body := `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`
			resp := &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			repo := &systemOnePolicyAccountRepo{}
			svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
			require.NoError(t, err)
			account := nativeMessagesErrorAccount(passthrough)
			account.Credentials["pool_mode"] = false
			_, err = svc.Forward(context.Background(), c, account, parsed)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.ShouldRetryNextAccount())
			require.False(t, failure.SemanticError)
			require.Equal(t, 1, repo.errorCalls)
			require.False(t, failure.WriteMessagesDeterministicDefault(c, false))
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestNativeMessagesReviewBufferedErrorKeepsAllUsage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, ending := range []string{"\n", "\r\n", "\r"} {
			t.Run(fmt.Sprintf("passthrough=%t/ending=%q", passthrough, ending), func(t *testing.T) {
				c, recorder := nativeMessagesErrorContext()
				wire := "data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-upstream\",\"usage\":{\"speed\":\"standard\",\"input_tokens\":12,\"output_tokens\":1,\"cache_read_input_tokens\":3,\"cache_creation_input_tokens\":9,\"cache_creation\":{\"ephemeral_5m_input_tokens\":4,\"ephemeral_1h_input_tokens\":5}}}}\n\n" +
					"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n" +
					"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"raw text\"}}"
				wire = strings.ReplaceAll(wire, "\n", ending)
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
				require.NoError(t, err)
				result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.SemanticError)
				require.NotNil(t, result)
				require.False(t, result.Stream)
				require.Equal(t, "claude-upstream", result.UpstreamResponseModel)
				require.Equal(t, "standard", result.UpstreamResponseServiceTier)
				require.False(t, failure.ShouldRetryNextAccount(), "a new attempt would clear the observed usage in the settlement guard")
				require.False(t, failure.RetryableOnSameAccount)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 7, result.Usage.OutputTokens)
				require.Equal(t, 3, result.Usage.CacheReadInputTokens)
				require.Equal(t, 9, result.Usage.CacheCreationInputTokens)
				require.Equal(t, 4, result.Usage.CacheCreation5mTokens)
				require.Equal(t, 5, result.Usage.CacheCreation1hTokens)
				require.Empty(t, recorder.Body.String())
			})
		}
	}
}

func TestNativeMessagesBufferedUsageSurvivesIncompleteResponse(t *testing.T) {
	const start = "data: " + `{"type":"message_start","message":{"model":"claude-upstream","usage":{"input_tokens":12}}}`
	const half = "data: " + `{"type":"message_delta","usage":{"output_tokens":999`
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			wire    string
			readErr error
		}{
			{"final usage frame", start, nil},
			{"half frame", start + "\n\n" + half, nil},
			{"read error", start + "\n\n" + half, io.ErrUnexpectedEOF},
		} {
			t.Run(fmt.Sprintf("passthrough=%t/%s", passthrough, tc.name), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: &streamReadCloser{payload: []byte(tc.wire), err: tc.readErr}}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
				require.NoError(t, err)
				result, err := svc.Forward(context.Background(), c, nativeMessagesErrorAccount(passthrough), parsed)
				require.Error(t, err)
				require.NotNil(t, result)
				require.False(t, result.Stream)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens, "truncated JSON must not contribute to billing")
				require.Equal(t, "claude-upstream", result.UpstreamResponseModel)
				var failure *UpstreamFailoverError
				if tc.readErr != nil {
					require.ErrorIs(t, err, tc.readErr)
					require.False(t, errors.As(err, &failure))
				} else {
					require.ErrorAs(t, err, &failure)
					require.False(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
				}
			})
		}
	}
}

func TestNativeMessagesReviewInitialOutputUsageSurvivesError(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, _ := nativeMessagesErrorContext()
			wire := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n"
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(wire), err: io.ErrUnexpectedEOF}}
			svc := newMinimalGatewayService()
			var result *streamingResult
			var err error
			if passthrough {
				result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, nativeMessagesErrorAccount(true), time.Now(), "model")
			} else {
				result, err = svc.handleStreamingResponse(context.Background(), resp, c, nativeMessagesErrorAccount(false), time.Now(), "model", "model", false)
			}
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, 1, result.usage.OutputTokens)
		})
	}
}

func forwardNativeMessagesSSE(t *testing.T, c *gin.Context, passthrough, stream bool, wire string) (*ForwardResult, *UpstreamFailoverError) {
	t.Helper()
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"req_upstream"}}, Body: io.NopCloser(strings.NewReader(wire))}
	svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
	result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	return result, failure
}

func forwardNativeMessagesRequest(t *testing.T, c *gin.Context, svc *GatewayService, account *Account, stream bool) (*ForwardResult, error) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, stream)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	return svc.Forward(c.Request.Context(), c, account, parsed)
}

func TestNativeMessagesPassthroughSSEErrorDefault(t *testing.T) {
	const prefix = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n"
	for _, errorType := range []string{"overloaded_error", "invalid_request_error", "rate_limit_error"} {
		for _, stream := range []bool{false, true} {
			for _, started := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/prior_frame=%t", errorType, stream, started), func(t *testing.T) {
					c, rec := nativeMessagesErrorContext()
					frame := ": provider\r\nid: 42\r\nretry: 500\r\nevent: error\r\ndata: {\"type\":\"error\",\r\n" +
						fmt.Sprintf(`data: "error":{"details":null,"type":%q,"message":"provider failure"},"request_id":"req_UpstreamOwnId"}`, errorType) + "\r\n\r\n"
					wire := frame
					if started {
						wire = prefix + wire
					}
					result, failure := forwardNativeMessagesSSE(t, c, true, stream, wire)
					if started {
						require.NotNil(t, result)
						require.Equal(t, 12, result.Usage.InputTokens)
					}
					require.NotContains(t, rec.Body.String(), "provider failure")
					if errorType == "rate_limit_error" {
						if !started {
							require.True(t, failure.ShouldRetryNextAccount())
							require.True(t, failure.RetryableOnSameAccount)
						}
						// The handler matches this status and body before invoking the default.
						rules := &ErrorPassthroughService{}
						rules.setLocalCache([]*model.ErrorPassthroughRule{newNonFailoverPassthroughRule(429, "provider failure", 418, "custom limit")})
						require.NotNil(t, rules.MatchRule(PlatformAnthropic, failure.StatusCode, failure.ResponseBody))
					}
					require.True(t, failure.WriteMessagesDeterministicDefault(c, c.Writer.Written()))
					require.True(t, IsResponseCommitted(c))
					if stream {
						require.Equal(t, 200, rec.Code)
						require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
						require.Equal(t, wire, rec.Body.String())
					} else {
						require.Equal(t, 502, rec.Code)
						require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
						require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"Upstream service temporarily unavailable"}}`, rec.Body.String())
					}
				})
			}
		}
	}
}

func TestNativeMessagesMissingTerminalDefault(t *testing.T) {
	const prefix = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n"
	const truncated = "event: content_block_delta\ndata: {\"type\":\"content_block_del"
	const errorBody = `{"type":"error","error":{"type":"api_error","message":"Upstream request failed"}}`
	for _, passthrough := range []bool{false, true} {
		for _, wire := range []string{"", prefix, prefix + truncated} {
			t.Run(fmt.Sprintf("passthrough=%t/wire_len=%d", passthrough, len(wire)), func(t *testing.T) {
				c, rec := nativeMessagesErrorContext()
				result, failure := forwardNativeMessagesSSE(t, c, passthrough, true, wire)
				require.False(t, failure.ShouldRetryNextAccount(), "empty EOF must stop before account switching")
				require.False(t, failure.RetryableOnSameAccount, "empty EOF must not trigger same-account retry or temporary unscheduling")
				if wire == "" {
					require.Nil(t, result)
				} else {
					require.NotNil(t, result)
					require.Equal(t, 12, result.Usage.InputTokens)
					require.Contains(t, rec.Body.String(), "event: message_start")
					require.NotContains(t, rec.Body.String(), "content_block_del")
				}
				previous := rec.Body.String()
				require.True(t, failure.WriteMessagesDeterministicDefault(c, c.Writer.Written()))
				if passthrough || wire != "" {
					require.Equal(t, 200, rec.Code)
					require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
					require.Equal(t, previous+"event: error\ndata: "+errorBody+"\n\n", rec.Body.String())
				} else {
					require.Equal(t, 502, rec.Code)
					require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
					require.JSONEq(t, errorBody, rec.Body.String())
				}
			})
		}
	}
}

func TestNativeMessagesReviewTransportRetryAndPassthroughDefault(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, pool := range []bool{false, true} {
			for _, queuePing := range []bool{false, true} {
				for _, output := range []bool{false, true} {
					t.Run(fmt.Sprintf("passthrough=%t/pool=%t/queue=%t/output=%t", passthrough, pool, queuePing, output), func(t *testing.T) {
						c, _ := nativeMessagesErrorContext()
						if queuePing {
							_, _ = c.Writer.WriteString(": queued\n\n")
						}
						wire := ""
						if output {
							wire = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n"
						}
						resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: &streamReadCloser{payload: []byte(wire), err: io.ErrUnexpectedEOF}}
						svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
						parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
						require.NoError(t, err)
						account := nativeMessagesErrorAccount(passthrough)
						account.Credentials["pool_mode"] = pool
						_, err = svc.Forward(context.Background(), c, account, parsed)
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.False(t, failure.SemanticError)
						if passthrough {
							require.Equal(t, 502, failure.ClientStatusCode)
							require.Equal(t, "Upstream request failed", failure.ClientMessage)
						}
						retry := !output && (!passthrough || pool)
						require.Equal(t, retry, failure.ShouldRetryNextAccount())
						require.Equal(t, retry, failure.RetryableOnSameAccount)
					})
				}
			}
		}
	}
}

func TestNativeMessagesFirstInvalidRequestFrameReturnsJSON(t *testing.T) {
	c, rec := nativeMessagesErrorContext()
	const body = `{"type":"error","error":{"type":"invalid_request_error","message":"bad field","param":"messages"}}`
	_, failure := forwardNativeMessagesSSE(t, c, false, true, "event: error\ndata: "+body+"\n\n")
	require.False(t, c.Writer.Written())
	require.True(t, failure.WriteMessagesDeterministicDefault(c, false))
	require.Equal(t, 400, rec.Code)
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	require.JSONEq(t, body, rec.Body.String())
}

func TestNativeMessagesEmptyHTTP429UsesConfiguredRule(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, keepCode := range []bool{false, true} {
				t.Run(fmt.Sprintf("passthrough=%t/stream=%t/keep_code=%t", passthrough, stream, keepCode), func(t *testing.T) {
					c, rec := nativeMessagesErrorContext()
					rule := newNonFailoverPassthroughRule(429, "", 418, "客户定制限流文案")
					rule.Keywords = nil
					rule.Platforms = []string{PlatformAnthropic}
					rule.PassthroughCode = keepCode
					rule.SkipMonitoring = true
					keywordRule := newNonFailoverPassthroughRule(429, "rate_limit_error", 503, "requires upstream text")
					keywordRule.Priority = 0
					rules := &ErrorPassthroughService{}
					rules.setLocalCache([]*model.ErrorPassthroughRule{keywordRule, rule})
					BindErrorPassthroughService(c, rules)

					resp := anthropicHTTPErrorOpsResponse(http.StatusTooManyRequests, "")
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					repo := &systemOnePolicyAccountRepo{}
					svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
					account := newAnthropicAPIKeyAccountForTest()
					account.Extra["anthropic_passthrough"] = passthrough
					_, err := forwardNativeMessagesRequest(t, c, svc, account, stream)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, 429, failure.StatusCode)
					require.Empty(t, failure.ResponseBody)
					require.False(t, failure.SemanticError)
					require.True(t, failure.ShouldRetryNextAccount())
					require.Equal(t, 1, repo.rateLimitedCalls)
					require.False(t, c.Writer.Written())
					require.False(t, c.GetBool(OpsSkipPassthroughKey))

					require.True(t, failure.WriteMessagesDeterministicDefault(c, false))
					wantStatus := 418
					if keepCode {
						wantStatus = 429
					}
					require.Equal(t, wantStatus, rec.Code)
					require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
					require.JSONEq(t, `{"type":"error","error":{"type":"upstream_error","message":"客户定制限流文案"}}`, rec.Body.String())
					require.True(t, c.GetBool(OpsSkipPassthroughKey))
					if stream {
						queued, queuedRec := nativeMessagesErrorContext()
						BindErrorPassthroughService(queued, rules)
						queued.Header("Content-Type", "text/event-stream")
						_, err := queued.Writer.WriteString(": queued\n\n")
						require.NoError(t, err)
						require.True(t, failure.WriteMessagesDeterministicDefault(queued, true))
						require.Equal(t, 200, queuedRec.Code)
						require.Equal(t, ": queued\n\nevent: error\ndata: "+rec.Body.String()+"\n\n", queuedRec.Body.String())
					}
				})
			}
		}
	}
}

func TestNativeMessagesStreamingPassthroughNonSSEBody(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body, want string }{
		{"message", "application/json", `{"type":"message","content":[]}`, "{\"type\":\"message\",\"content\":[]}\n"},
		{"pretty", "application/json; charset=utf-8", "{\n\n  \"type\": \"message\"\n}\n", "{\n\n  \"type\": \"message\"\n}\n"},
		{"unrecognized_error", "application/json", `{"type":"error","error":"detail"}`, "{\"type\":\"error\",\"error\":\"detail\"}\n"},
		{"typed_message_with_error", "application/json", `{"type":"message","error":{"type":"rate_limit_error"}}`, "{\"type\":\"message\",\"error\":{\"type\":\"rate_limit_error\"}}\n"},
		{"malformed", "application/json", `{"type":"mess`, "{\"type\":\"mess\n"},
		{"html", "text/html", "<html>\n\nbody</html>", "<html>\n\nbody</html>\n"},
		{"crlf", "text/plain", "first\r\nsecond\r\n", "first\nsecond\n"},
		{"text_with_blank_line_at_eof", "text/plain", "provider response\n\n", "provider response\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := nativeMessagesErrorContext()
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(true), true)
			require.Nil(t, result, "an unframed response carries no observed SSE usage")
			require.ErrorIs(t, err, errNativeMessagesMissingTerminal)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "a delivered non-SSE body must not be replaced or retried")
			require.Equal(t, 200, rec.Code)
			require.Equal(t, tc.contentType, rec.Result().Header.Get("Content-Type"))
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

func TestNativeMessagesStreamingPassthroughPlainContentTypeStillDetectsStreamFailures(t *testing.T) {
	const errorFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"limited\"}}"
	for _, tc := range []struct {
		name, body, contentType string
		readErr                 error
		wantStatus              int
		semantic                bool
	}{
		{"empty_body", "", "application/json", nil, 502, false},
		{"interrupted_json", `{"type":"mess`, "application/json", io.ErrUnexpectedEOF, 502, false},
		{"sse_error_in_json_response", errorFrame, "application/json", nil, 429, true},
		{"partial_sse_in_text_response", "event: content_block_delta\ndata: {", "text/plain", nil, 502, false},
		{"ambiguous_without_header", "provider text", "", nil, 502, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := nativeMessagesErrorContext()
			resp := &http.Response{
				StatusCode: 200, Header: http.Header{"Content-Type": {tc.contentType}},
				Body: &streamReadCloser{payload: []byte(tc.body), err: tc.readErr},
			}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			_, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(true), true)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.wantStatus, failure.StatusCode)
			require.Equal(t, tc.semantic, failure.SemanticError)
			require.Empty(t, rec.Body.String())
		})
	}
}

func TestNativeMessagesStreamingPassthroughDelayedJSONHasNoKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rec := nativeMessagesErrorContext()
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			_, _ = io.WriteString(writer, "{")
			time.Sleep(2 * time.Second)
			_, _ = io.WriteString(writer, `"type":"message"}`)
		}()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: reader}
		svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
		svc.cfg.Gateway.StreamKeepaliveInterval = 1
		_, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(true), true)
		require.ErrorIs(t, err, errNativeMessagesMissingTerminal)
		require.Equal(t, "{\"type\":\"message\"}\n", rec.Body.String())
	})
}

func TestNativeMessagesUntypedRateLimitJSONPreservesUsageAndRuleInput(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, withUsage := range []bool{false, true} {
				t.Run(fmt.Sprintf("passthrough=%t/stream=%t/usage=%t", passthrough, stream, withUsage), func(t *testing.T) {
					c, recorder := nativeMessagesErrorContext()
					body := `{"error":{"type":"rate_limit_error","message":"native limited"}}`
					if withUsage {
						body = `{"error":{"type":"rate_limit_error","message":"native limited"},"usage":{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}}`
					}
					if stream {
						body = "\r\n" + body
					}
					bodyReader := io.MultiReader(strings.NewReader(body[:2]), strings.NewReader(body[2:]))
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bodyReader)}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, 429, failure.StatusCode)
					require.True(t, failure.SemanticError)
					require.JSONEq(t, body, string(failure.ResponseBody))
					require.Empty(t, recorder.Body.String())
					require.Equal(t, !withUsage, failure.ShouldRetryNextAccount())
					require.Equal(t, !withUsage, failure.RetryableOnSameAccount)
					if withUsage {
						require.NotNil(t, result)
						require.Equal(t, 12, result.Usage.InputTokens)
						require.Equal(t, 3, result.Usage.OutputTokens)
						require.Equal(t, 4, result.Usage.CacheReadInputTokens)
						require.Equal(t, 5, result.Usage.CacheCreationInputTokens)
						require.Equal(t, 2, result.Usage.CacheCreation5mTokens)
						require.Equal(t, 3, result.Usage.CacheCreation1hTokens)
					} else {
						require.Nil(t, result)
					}
					nativeMessagesOpsEvent(t, c, 429, "rate_limit_error", passthrough)
					rule := newNonFailoverPassthroughRule(429, "native limited", 418, "custom limit")
					rules := &ErrorPassthroughService{}
					rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
					BindErrorPassthroughService(c, rules)
					status, _, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, failure.StatusCode, failure.ResponseBody, 502, "upstream_error", "fallback")
					require.True(t, matched)
					require.Equal(t, 418, status)
					require.Equal(t, "custom limit", message)
				})
			}
		}
	}
}

func TestNativeMessagesErrorFrameMergesObservedUsage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/stream=%t", passthrough, stream), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n" +
					"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"limited\"},\"usage\":{\"output_tokens\":3}}\n\n"
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, 429, failure.StatusCode)
				require.False(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
				require.NotNil(t, result)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
			})
		}
	}
}

func TestNativeMessagesTypedErrorJSONPreservesUsage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/stream=%t", passthrough, stream), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				body := `{"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":{"input_tokens":12,"output_tokens":3}}`
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
				require.NotNil(t, result)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
			})
		}
	}
}

func TestNativeMessagesErrorFrameRetainsLargestObservedUsage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, usage                                 string
				input, output, read, creation, ttl5m, ttl1h int
			}{
				{"smaller", `{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}`, 100, 60, 20, 30, 10, 20},
				{"larger", `{"input_tokens":120,"output_tokens":70,"cache_read_input_tokens":25,"cache_creation_input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":25}}`, 120, 70, 25, 40, 15, 25},
				{"mixed", `{"input_tokens":12,"output_tokens":70,"cache_read_input_tokens":4,"cache_creation_input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":25}}`, 100, 70, 20, 40, 15, 25},
			} {
				t.Run(fmt.Sprintf("passthrough=%t/stream=%t/%s", passthrough, stream, tc.name), func(t *testing.T) {
					c, _ := nativeMessagesErrorContext()
					errorBody := `{"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":` + tc.usage + `}`
					body := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":60,"cache_read_input_tokens":20,"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20}}}}` + "\n\n" +
						"event: error\ndata: " + errorBody + "\n\n"
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, 429, failure.StatusCode)
					require.JSONEq(t, errorBody, string(failure.ResponseBody))
					require.False(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
					require.NotNil(t, result)
					require.Equal(t, tc.input, result.Usage.InputTokens)
					require.Equal(t, tc.output, result.Usage.OutputTokens)
					require.Equal(t, tc.read, result.Usage.CacheReadInputTokens)
					require.Equal(t, tc.creation, result.Usage.CacheCreationInputTokens)
					require.Equal(t, tc.ttl5m, result.Usage.CacheCreation5mTokens)
					require.Equal(t, tc.ttl1h, result.Usage.CacheCreation1hTokens)
				})
			}
		}
	}
}

func TestNativeMessagesErrorFrameRetainsDerivedCacheCreationTotal(t *testing.T) {
	usage := &ClaudeUsage{
		CacheCreationInputTokens: 30, CacheCreation5mTokens: 10, CacheCreation1hTokens: 20,
		cacheCreationInputTokensFromDetails: true,
	}
	(&GatewayService{}).mergeNativeMessagesErrorUsage(`{"type":"error","usage":{"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":3}}}`, usage)
	require.Equal(t, 30, usage.CacheCreationInputTokens)
	require.Equal(t, 10, usage.CacheCreation5mTokens)
	require.Equal(t, 20, usage.CacheCreation1hTokens)
}

func TestNativeMessagesEmptyTypeRateLimitJSON(t *testing.T) {
	for _, typeField := range []string{`"type":null,`, `"type":"",`} {
		for _, passthrough := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				for _, withUsage := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/passthrough=%t/stream=%t/usage=%t", typeField, passthrough, stream, withUsage), func(t *testing.T) {
						c, recorder := nativeMessagesErrorContext()
						body := `{` + typeField + `"error":{"type":"rate_limit_error","message":"native limited"}`
						if withUsage {
							body += `,"usage":{"input_tokens":12,"output_tokens":3}`
						}
						body += `}`
						resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
						svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
						result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, 429, failure.StatusCode)
						require.True(t, failure.SemanticError)
						require.JSONEq(t, body, string(failure.ResponseBody))
						require.Empty(t, recorder.Body.String())
						require.Equal(t, !withUsage, failure.ShouldRetryNextAccount())
						require.Equal(t, !withUsage, failure.RetryableOnSameAccount)
						if withUsage {
							require.NotNil(t, result)
							require.Equal(t, 12, result.Usage.InputTokens)
							require.Equal(t, 3, result.Usage.OutputTokens)
						} else {
							require.Nil(t, result)
						}
						nativeMessagesOpsEvent(t, c, 429, "rate_limit_error", passthrough)
						rule := newNonFailoverPassthroughRule(429, "native limited", 418, "custom limit")
						rules := &ErrorPassthroughService{}
						rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
						BindErrorPassthroughService(c, rules)
						status, _, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, failure.StatusCode, failure.ResponseBody, 502, "upstream_error", "fallback")
						require.True(t, matched)
						require.Equal(t, 418, status)
						require.Equal(t, "custom limit", message)
					})
				}
			}
		}
	}
}

func TestNativeMessagesEmptyTypeRateLimitClassification(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"type":null,"error":{"type":"rate_limit_error"}}`, true},
		{`{"type":"","error":{"type":"rate_limit_error"}}`, true},
		{`{"type":"message","content":[],"error":{"type":"rate_limit_error"}}`, false},
		{`{"type":null,"content":[]}`, false},
		{`{"type":"","content":[]}`, false},
		{`{"type":null,"error":{"type":"api_error"}}`, false},
		{`{"type":"","error":{"type":"api_error"}}`, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			require.Equal(t, tc.want, nativeMessagesErrorBody([]byte(tc.body)))
		})
	}
}

func TestNativeMessagesSuccessfulTypedMessageWithErrorField(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/stream=%t", passthrough, stream), func(t *testing.T) {
				c, recorder := nativeMessagesErrorContext()
				body := `{"type":"message","content":[],"error":{"type":"rate_limit_error"},"usage":{"input_tokens":12,"output_tokens":3}}`
				contentType := "application/json"
				if stream {
					contentType = "text/event-stream"
					body = "event: message_start\ndata: " + `{"type":"message_start","error":{"type":"rate_limit_error"},"message":{"usage":{"input_tokens":12}}}` + "\n\n" +
						"event: message_delta\ndata: " + `{"type":"message_delta","usage":{"output_tokens":3}}` + "\n\n" +
						"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
				}
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
				require.Equal(t, 200, recorder.Code)
				require.Contains(t, recorder.Body.String(), "rate_limit_error")
			})
		}
	}
}

func TestNativeMessagesErrorNestedUsage(t *testing.T) {
	const usage = `{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}`
	for _, tc := range []struct{ name, body string }{
		{"root", `{"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":` + usage + `}`},
		{"message", `{"type":"error","error":{"type":"rate_limit_error","message":"limited"},"message":{"usage":` + usage + `}}`},
		{"error", `{"type":"error","error":{"type":"rate_limit_error","message":"limited","usage":` + usage + `}}`},
	} {
		for _, passthrough := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				for _, sse := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/passthrough=%t/stream=%t/sse=%t", tc.name, passthrough, stream, sse), func(t *testing.T) {
						c, _ := nativeMessagesErrorContext()
						body, contentType := tc.body, "application/json"
						if sse {
							body, contentType = "event: error\ndata: "+body+"\n\n", "text/event-stream"
						}
						resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}
						svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
						result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, 429, failure.StatusCode)
						require.JSONEq(t, tc.body, string(failure.ResponseBody))
						require.False(t, failure.ShouldRetryNextAccount())
						require.False(t, failure.RetryableOnSameAccount)
						require.NotNil(t, result)
						require.Equal(t, 12, result.Usage.InputTokens)
						require.Equal(t, 3, result.Usage.OutputTokens)
						require.Equal(t, 4, result.Usage.CacheReadInputTokens)
						require.Equal(t, 5, result.Usage.CacheCreationInputTokens)
						require.Equal(t, 2, result.Usage.CacheCreation5mTokens)
						require.Equal(t, 3, result.Usage.CacheCreation1hTokens)
						rule := newNonFailoverPassthroughRule(429, "limited", 418, "custom limit")
						rules := &ErrorPassthroughService{}
						rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
						BindErrorPassthroughService(c, rules)
						status, _, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, failure.StatusCode, failure.ResponseBody, 502, "upstream_error", "fallback")
						require.True(t, matched)
						require.Equal(t, 418, status)
						require.Equal(t, "custom limit", message)
					})
				}
			}
		}
	}
}

func TestNativeMessagesDisconnectedErrorFramePreservesUsage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/canceled=%t", passthrough, canceled), func(t *testing.T) {
				c, recorder := nativeMessagesErrorContext()
				if canceled {
					ctx, cancel := context.WithCancel(c.Request.Context())
					cancel()
					c.Request = c.Request.WithContext(ctx)
				} else {
					c.Writer = &failWriteResponseWriter{ResponseWriter: c.Writer}
				}
				body := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":12}}}` + "\n\n" +
					"event: error\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","message":"limited","usage":{"output_tokens":3}}}` + "\n\n"
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
				require.Error(t, err)
				var failure *UpstreamFailoverError
				require.False(t, errors.As(err, &failure))
				require.NotNil(t, result)
				require.True(t, result.ClientDisconnect)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
				require.NotContains(t, recorder.Body.String(), "event: error")
				_, exists := c.Get(OpsUpstreamErrorsKey)
				require.False(t, exists)
			})
		}
	}
}

func TestNativeMessagesErrorUsageKeepsExplicitCacheAggregate(t *testing.T) {
	usage := &ClaudeUsage{CacheCreationInputTokens: 200, CacheCreation5mTokens: 50, CacheCreation1hTokens: 150, cacheCreationInputTokensFromDetails: true}
	(&GatewayService{}).mergeNativeMessagesErrorUsage(`{"type":"error","usage":{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":25,"ephemeral_1h_input_tokens":75}}}`, usage)
	require.Equal(t, 200, usage.CacheCreationInputTokens)
	require.True(t, usage.cacheCreationInputTokensPresent)
	require.False(t, usage.cacheCreationInputTokensFromDetails)
	fiveMinute, oneHour := normalizeCacheCreationBreakdown(usage.billingUsageTokens())
	require.Equal(t, 200, fiveMinute+oneHour)
}

func TestNativeMessagesErrorUsageRetainsPreviousExplicitCacheAggregate(t *testing.T) {
	usage := &ClaudeUsage{CacheCreationInputTokens: 200, cacheCreationInputTokensPresent: true}
	(&GatewayService{}).mergeNativeMessagesErrorUsage(`{"type":"error","usage":{"cache_creation_input_tokens":100}}`, usage)
	require.Equal(t, 200, usage.CacheCreationInputTokens)
	require.True(t, usage.cacheCreationInputTokensPresent)
	require.False(t, usage.cacheCreationInputTokensFromDetails)
}

func TestNativeMessagesErrorUsageMergesMultipleLocations(t *testing.T) {
	usage := &ClaudeUsage{}
	data := `{"type":"error","usage":{"input_tokens":12,"cache_creation_input_tokens":100},"message":{"usage":{"output_tokens":3,"cache_creation":{"ephemeral_5m_input_tokens":150}}},"error":{"usage":{"output_tokens":2,"prompt_cache_hit_tokens":4}}}`
	(&GatewayService{}).mergeNativeMessagesErrorUsage(data, usage)
	require.Equal(t, 12, usage.InputTokens)
	require.Equal(t, 3, usage.OutputTokens)
	require.Equal(t, 4, usage.CacheReadInputTokens)
	require.Equal(t, 150, usage.CacheCreationInputTokens)
	require.Equal(t, 150, usage.CacheCreation5mTokens)
	fiveMinute, oneHour := normalizeCacheCreationBreakdown(usage.billingUsageTokens())
	require.Equal(t, 150, fiveMinute+oneHour)
}

func TestNativeMessagesErrorUsageNormalizesPromptAcrossLocations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		previous  ClaudeUsage
		body      string
		wantInput int
		wantRead  int
		wantWrite int
	}{
		{"total before hit", ClaudeUsage{}, `{"usage":{"prompt_tokens":100},"message":{"usage":{"prompt_cache_hit_tokens":90}}}`, 10, 90, 0},
		{"hit before total", ClaudeUsage{}, `{"usage":{"cached_tokens":90},"error":{"usage":{"prompt_tokens":100}}}`, 10, 90, 0},
		{"nested cache alias", ClaudeUsage{}, `{"usage":{"prompt_tokens":100},"error":{"usage":{"prompt_tokens_details":{"cached_tokens":90}}}}`, 10, 90, 0},
		{"cache creation", ClaudeUsage{}, `{"usage":{"prompt_tokens":100},"message":{"usage":{"cache_read_input_tokens":70}},"error":{"usage":{"cache_creation_input_tokens":20}}}`, 10, 70, 20},
		{"explicit input alongside total", ClaudeUsage{}, `{"usage":{"input_tokens":100},"message":{"usage":{"prompt_tokens":100}},"error":{"usage":{"cached_tokens":90}}}`, 10, 90, 0},
		{"explicit input after total", ClaudeUsage{}, `{"usage":{"prompt_tokens":100},"message":{"usage":{"cached_tokens":90}},"error":{"usage":{"input_tokens":100}}}`, 10, 90, 0},
		{"prior derived input", ClaudeUsage{InputTokens: 100, promptTotalTokens: 100, promptTotalPresent: true}, `{"error":{"usage":{"cached_tokens":90}}}`, 10, 90, 0},
		{"prior prompt total does not decrease", ClaudeUsage{InputTokens: 100, promptTotalTokens: 100, promptTotalPresent: true}, `{"usage":{"prompt_tokens":80},"error":{"usage":{"cached_tokens":90}}}`, 10, 90, 0},
		{"prior explicit input", ClaudeUsage{InputTokens: 25}, `{"usage":{"prompt_tokens":100},"error":{"usage":{"cached_tokens":90}}}`, 25, 90, 0},
		{"explicit cache miss", ClaudeUsage{}, `{"usage":{"prompt_tokens":100},"message":{"usage":{"prompt_cache_miss_tokens":25}},"error":{"usage":{"cached_tokens":90}}}`, 25, 90, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := tc.previous
			(&GatewayService{}).mergeNativeMessagesErrorUsage(tc.body, &usage)
			require.Equal(t, tc.wantInput, usage.InputTokens)
			require.Equal(t, tc.wantRead, usage.CacheReadInputTokens)
			require.Equal(t, tc.wantWrite, usage.CacheCreationInputTokens)
		})
	}
}

func TestNativeMessagesErrorPromptUsageThroughForward(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/stream=%t", passthrough, stream), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				body := `{"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":{"prompt_tokens":100},"message":{"usage":{"prompt_cache_hit_tokens":90}}}`
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), stream)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.ShouldRetryNextAccount())
				require.NotNil(t, result)
				require.Equal(t, 10, result.Usage.InputTokens)
				require.Equal(t, 90, result.Usage.CacheReadInputTokens)
			})
		}
	}
}

func TestNativeMessagesErrorPromptUsageAfterStreamUsage(t *testing.T) {
	for _, tc := range []struct {
		name, startUsage, middleEvents, errorUsage string
		wantInput                                  int
	}{
		{"prior prompt total", `{"prompt_tokens":100}`, "", `{"cached_tokens":90}`, 10},
		{"start input may be total", `{"input_tokens":100}`, "", `{"prompt_tokens":100,"cached_tokens":90}`, 10},
		{"start input and ordinary prompt", `{"input_tokens":100}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"prompt_tokens":100}}` + "\n\n", `{"cached_tokens":90}`, 10},
		{"delta input before error prompt", `{}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"input_tokens":25}}` + "\n\n", `{"prompt_tokens":100,"cached_tokens":90}`, 25},
		{"delta input before ordinary prompt", `{}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"input_tokens":25}}` + "\n\n" + "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"prompt_tokens":100}}` + "\n\n", `{"cached_tokens":90}`, 25},
		{"delta input after prompt", `{"prompt_tokens":100}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"input_tokens":25}}` + "\n\n", `{"cached_tokens":90}`, 25},
		{"cache miss before ordinary prompt", `{}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"prompt_cache_miss_tokens":25}}` + "\n\n" + "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"prompt_tokens":100}}` + "\n\n", `{"cached_tokens":90}`, 25},
		{"later billed read accounts for the earlier miss", `{}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"input_tokens":100,"prompt_cache_miss_tokens":25}}` + "\n\n", `{"prompt_tokens":100,"cached_tokens":90}`, 25},
		{"delta input with prompt may be total", `{}`, "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"input_tokens":100,"prompt_tokens":100}}` + "\n\n", `{"cached_tokens":90}`, 10},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", tc.name, passthrough), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				body := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":` + tc.startUsage + `}}` + "\n\n" +
					tc.middleEvents +
					"event: error\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","usage":` + tc.errorUsage + `}}` + "\n\n"
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.NotNil(t, result)
				require.Equal(t, tc.wantInput, result.Usage.InputTokens)
				require.Equal(t, 90, result.Usage.CacheReadInputTokens)
			})
		}
	}
}

func TestNativeMessagesErrorUsageKeepsEarlierExplicitInputAcrossErrors(t *testing.T) {
	usage := &ClaudeUsage{InputTokens: 25}
	svc := &GatewayService{}
	svc.mergeNativeMessagesErrorUsage(`{"usage":{"prompt_tokens":100}}`, usage)
	svc.mergeNativeMessagesErrorUsage(`{"error":{"usage":{"cached_tokens":90}}}`, usage)
	require.Equal(t, 25, usage.InputTokens)
	require.Equal(t, 90, usage.CacheReadInputTokens)
}

func TestNativeMessagesErrorUsagePreservesIterations(t *testing.T) {
	const iterationUsage = `{"input_tokens":10,"iterations":[{"type":"message","input_tokens":10,"output_tokens":1},{"type":"compaction","input_tokens":3,"output_tokens":2}]}`
	for _, tc := range []struct{ name, body string }{
		{"root", `{"type":"error","usage":` + iterationUsage + `}`},
		{"message", `{"type":"error","message":{"usage":` + iterationUsage + `}}`},
		{"error", `{"type":"error","error":{"usage":` + iterationUsage + `}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &ClaudeUsage{}
			(&GatewayService{}).mergeNativeMessagesErrorUsage(tc.body, usage)
			require.NotNil(t, usage.IterationUsage)
			require.True(t, usage.IterationUsage.Present)
			require.False(t, usage.IterationUsage.Invalid)
			require.False(t, usage.IterationUsage.Terminal)
			require.True(t, usage.HasCompactionUsage())
			settlement := (&ForwardResult{Usage: *usage}).withCompactionUsage(context.Background())
			require.Equal(t, 13, settlement.Usage.InputTokens)
			require.Equal(t, 2, settlement.Usage.OutputTokens)
		})
	}
}

func TestNativeMessagesErrorUsagePreservesIterationEventMarkers(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		advisor       bool
	}{
		{"advisor", `[{"type":"advisor_tool_result"}]`, true},
		{"no advisor", `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &ClaudeUsage{}
			data := `{"type":"message","stop_reason":"end_turn","content":` + tc.content + `,"usage":{"input_tokens":10,"iterations":[{"type":"message","input_tokens":10,"output_tokens":1}]}}`
			(&GatewayService{}).mergeNativeMessagesErrorUsage(data, usage)
			require.NotNil(t, usage.IterationUsage)
			require.True(t, usage.IterationUsage.Terminal)
			require.Equal(t, tc.advisor, usage.IterationUsage.AdvisorSeen)
			require.False(t, usage.IterationUsage.Invalid)
			require.Len(t, usage.IterationUsage.Iterations, 1)
		})
	}
}

func TestNativeMessagesStreamingJSONTransportLimits(t *testing.T) {
	const maxLine = 64 << 10
	largeBody := "{\r\n" + strings.Repeat(strings.Repeat(" ", 40000)+"\r\n", 7) + "\r\n" + `"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":{"input_tokens":25}` + "\r\n}"
	smallBody := "{\r\n\r\n" + `"type":"error","error":{"type":"rate_limit_error","message":"limited"},"usage":{"input_tokens":25}` + "\r\n}"
	for _, tc := range []struct {
		name, body string
		maxBytes   int64
		maxLines   int
		tooLarge   bool
	}{
		{"multiline exceeds single line limit", largeBody, int64(len(largeBody)), 11, false},
		{"byte limit exactly reached", smallBody, int64(len(smallBody)), 4, false},
		{"final line with CRLF", smallBody + "\r\n", int64(len(smallBody) + 2), 4, false},
		{"byte limit exceeded", smallBody, int64(len(smallBody) - 1), 4, true},
		{"line limit exceeded including blank", smallBody, int64(len(smallBody)), 3, true},
		{"single line exceeds limit", "{" + strings.Repeat(" ", maxLine) + `"type":"error"}`, 2 * maxLine, 4, true},
		{"leading blank lines across reads", "\r\n \r\n" + smallBody, int64(len(smallBody) + 5), 6, false},
		{"leading blank lines count toward limit", "\r\n \r\n" + smallBody, int64(len(smallBody) + 5), 5, true},
		{"leading blank lines exceed byte limit", "\r\n \r\n" + smallBody, int64(len(smallBody) + 4), 6, true},
	} {
		for _, passthrough := range []bool{false, true} {
			for _, forward := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/passthrough=%t/forward=%t", tc.name, passthrough, forward), func(t *testing.T) {
					c, rec := nativeMessagesErrorContext()
					bodyReader := io.MultiReader(strings.NewReader(tc.body[:2]), strings.NewReader(tc.body[2:]))
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bodyReader), Request: httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					svc.cfg.Gateway.MaxLineSize = maxLine
					svc.cfg.Gateway.SSEEventMaxBytes = tc.maxBytes
					svc.cfg.Gateway.SSEEventMaxLines = tc.maxLines
					account := nativeMessagesErrorAccount(passthrough)
					var err error
					var result *ForwardResult
					if forward {
						result, err = forwardNativeMessagesRequest(t, c, svc, account, true)
					} else if passthrough {
						_, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, account, time.Now(), "model")
					} else {
						_, err = svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "model", "model", false)
					}
					if tc.tooLarge {
						require.ErrorIs(t, err, bufio.ErrTooLong)
					} else if forward {
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, 429, failure.StatusCode)
						require.Equal(t, tc.body, string(failure.ResponseBody))
						require.NotNil(t, result)
						require.Equal(t, 25, result.Usage.InputTokens)
					} else {
						var streamError *sseStreamErrorEventError
						require.ErrorAs(t, err, &streamError)
						require.Equal(t, tc.body, streamError.RawData)
					}
					require.Empty(t, rec.Body.String())
				})
			}
		}
	}
}

func TestNativeMessagesStreamingJSONReadError(t *testing.T) {
	complete := "\r\n{\r\n\r\n" + `"error":{"type":"rate_limit_error","message":"limited"},"usage":{"input_tokens":25}` + "\r\n}"
	for _, passthrough := range []bool{false, true} {
		for _, body := range []string{complete, complete[:len(complete)-1]} {
			t.Run(fmt.Sprintf("passthrough=%t/complete=%t", passthrough, body == complete), func(t *testing.T) {
				c, rec := nativeMessagesErrorContext()
				bodyReader := io.MultiReader(strings.NewReader(body[:2]), &streamReadCloser{payload: []byte(body[2:]), err: io.ErrUnexpectedEOF})
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bodyReader)}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				if body == complete {
					require.Equal(t, 429, failure.StatusCode)
					require.Equal(t, body, string(failure.ResponseBody))
					require.NotNil(t, result)
					require.Equal(t, 25, result.Usage.InputTokens)
				} else {
					require.Equal(t, 502, failure.StatusCode)
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				}
				require.Empty(t, rec.Body.String())
			})
		}
	}
}

func TestNativeMessagesStreamSplitLeadingWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, suffix string
		want                 []string
		tooLarge             bool
	}{
		{"sse replays whitespace", "\r\n \r\n", "data: hello\r\n\r\n", []string{"\r\n", " \r\n", "data: hello\r\n", "\r\n"}, false},
		{"whitespace at eof", "\r\n", " \r\n", []string{"\r\n", " \r\n"}, false},
		{"excessive whitespace", strings.Repeat("\n", 65), "data: hello\n\n", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := bufio.NewScanner(io.MultiReader(strings.NewReader(tc.prefix), strings.NewReader(tc.suffix)))
			scanner.Buffer(make([]byte, 64), 64)
			jsonBody := false
			preambleToken := false
			scanner.Split(nativeMessagesStreamSplit(nil, 64, scanSSELinesPreservingEndings, &jsonBody, &preambleToken))
			var got []string
			for scanner.Scan() {
				if preambleToken {
					ok, err := nativeMessagesReplayPreamble(scanner.Bytes(), scanSSELinesPreservingEndings, func(line string) bool {
						got = append(got, line)
						return true
					})
					require.NoError(t, err)
					require.True(t, ok)
					continue
				}
				got = append(got, scanner.Text())
			}
			if tc.tooLarge {
				require.ErrorIs(t, scanner.Err(), bufio.ErrTooLong)
			} else {
				require.NoError(t, scanner.Err())
				require.Equal(t, tc.want, got)
			}
			require.False(t, jsonBody)
		})
	}
}

func TestNativeMessagesCanceledStreamingJSONWithLeadingWhitespace(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, recorder := nativeMessagesErrorContext()
			ctx, cancel := context.WithCancel(c.Request.Context())
			cancel()
			c.Request = c.Request.WithContext(ctx)
			body := `{"error":{"type":"rate_limit_error","message":"limited"},"usage":{"input_tokens":25}}`
			reader := io.MultiReader(strings.NewReader("\r\n"), strings.NewReader(body))
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(reader)}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
			require.Error(t, err)
			var failure *UpstreamFailoverError
			require.False(t, errors.As(err, &failure))
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.Equal(t, 25, result.Usage.InputTokens)
			require.Empty(t, recorder.Body.String())
			_, exists := c.Get(OpsUpstreamErrorsKey)
			require.False(t, exists)
		})
	}
}

func TestNativeMessagesStreamingManyBlankLinesAtEOF(t *testing.T) {
	for _, wire := range []string{strings.Repeat("\n", 101), strings.Repeat("\r\n", 101), strings.Repeat(" \r\n\n", 51)} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("wire=%q/passthrough=%t", wire[:2], passthrough), func(t *testing.T) {
				c, rec := nativeMessagesErrorContext()
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				_, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
				require.ErrorIs(t, err, errNativeMessagesMissingTerminal)
				if passthrough {
					require.Equal(t, wire, rec.Body.String())
				} else {
					require.Empty(t, rec.Body.String())
				}
			})
		}
	}
}

func TestNativeMessagesStreamingManyLeadingBlankLinesBeforeSSE(t *testing.T) {
	prefix := strings.Repeat("\r\n", 101)
	terminal := "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			c, rec := nativeMessagesErrorContext()
			reader := io.MultiReader(strings.NewReader(prefix), strings.NewReader(terminal))
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader)}
			svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
			_, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
			require.NoError(t, err)
			if passthrough {
				require.Equal(t, prefix+terminal, rec.Body.String())
			}
		})
	}
}

func TestNativeMessagesStreamingSSETransportLimitSplitCRLF(t *testing.T) {
	body := `{"type":"error","error":{"type":"rate_limit_error","message":"` + strings.Repeat("x", 256) + ` limited"},"usage":{"input_tokens":25}}`
	event := "event: error\r\ndata: " + body + "\r\n"
	for _, tc := range []struct {
		name, prefix, boundary string
		maxBytes               int64
		maxLines               int
		tooLarge               bool
	}{
		{"byte limit exact with leading lines", strings.Repeat("\r\n", 101), "\r\n", int64(len(event)), 200, false},
		{"byte limit exceeded", "", "\r\n", int64(len(event) - 1), 2, true},
		{"line limit exact", "", "\r\n", int64(len(event)), 2, false},
		{"line limit exceeded", "", "\r\n", int64(len(event)), 1, true},
		{"consecutive CR exact limit", "", "\r\r\n", int64(len(event)), 2, false},
		{"consecutive CR one spare byte", "", "\r\r\n", int64(len(event) + 1), 2, false},
	} {
		for _, passthrough := range []bool{false, true} {
			for _, oneByte := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/passthrough=%t/oneByte=%t", tc.name, passthrough, oneByte), func(t *testing.T) {
					c, rec := nativeMessagesErrorContext()
					var reader io.Reader = strings.NewReader(tc.prefix + event + tc.boundary)
					if oneByte {
						reader = iotest.OneByteReader(reader)
					}
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader)}
					svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
					svc.cfg.Gateway.SSEEventMaxBytes = tc.maxBytes
					svc.cfg.Gateway.SSEEventMaxLines = tc.maxLines
					result, err := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(passthrough), true)
					if tc.tooLarge {
						require.ErrorIs(t, err, bufio.ErrTooLong)
						return
					}
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, 429, failure.StatusCode)
					require.Equal(t, body, string(failure.ResponseBody))
					require.NotNil(t, result)
					require.Equal(t, 25, result.Usage.InputTokens)
					rules := &ErrorPassthroughService{}
					rules.setLocalCache([]*model.ErrorPassthroughRule{newNonFailoverPassthroughRule(429, "limited", 418, "custom limit")})
					BindErrorPassthroughService(c, rules)
					status, _, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, failure.StatusCode, failure.ResponseBody, 502, "upstream_error", "fallback")
					require.True(t, matched)
					require.Equal(t, 418, status)
					require.Equal(t, "custom limit", message)
					if !passthrough || tc.prefix == "" {
						require.Empty(t, rec.Body.String())
					}
				})
			}
		}
	}
}
