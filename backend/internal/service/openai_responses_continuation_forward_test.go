//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIResponsesLegacyContinuationForwardNative(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"gpt-5.4","messages":[{"role":"user","content":"continue"}],"previous_response_id":"resp_previous","max_output_tokens":32,"max_completion_tokens":64,"max_tokens":128,"stream":%t}`, stream))
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			responseBody := `{"id":"resp_next","object":"response","model":"gpt-5.4","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}],"status":"completed"}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`
			contentType := "application/json"
			if stream {
				responseBody = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + responseBody + "}\n\n"
				contentType = "text/event-stream"
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{contentType}},
				Body:       io.NopCloser(strings.NewReader(responseBody)),
			}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			account := rawChatCompletionsTestAccount()
			account.Extra = map[string]any{"use_responses_api": true}

			result, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/v1/responses", upstream.lastReq.URL.Path)
			require.Equal(t, "resp_previous", gjson.GetBytes(upstream.lastBody, "previous_response_id").String())
			require.Equal(t, "user", gjson.GetBytes(upstream.lastBody, "input.0.role").String())
			require.Equal(t, "continue", gjson.GetBytes(upstream.lastBody, "input.0.content").String())
			require.False(t, gjson.GetBytes(upstream.lastBody, "messages").Exists())
			require.Equal(t, int64(32), gjson.GetBytes(upstream.lastBody, "max_output_tokens").Int())
			require.False(t, gjson.GetBytes(upstream.lastBody, "max_completion_tokens").Exists())
			require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
			require.Equal(t, stream, gjson.GetBytes(upstream.lastBody, "stream").Bool())
			require.Equal(t, stream, result.Stream)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "continued")
		})
	}
}

func TestOpenAIResponsesLegacyContinuationForwardChatFallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, managed := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/managed=%t", stream, managed), func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":"gpt-5.4","messages":[{"role":"user","content":"continue"}],"previous_response_id":"resp_previous","stream":%t}`, stream))
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				upstream := &httpUpstreamRecorder{err: errors.New("unexpected upstream request")}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				if managed {
					svc.accountRepo = &stubOpenAIAccountRepo{}
				}

				result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
				require.Empty(t, upstream.requests)
				require.Error(t, err)
				require.Nil(t, result)
				if managed {
					var failover *UpstreamFailoverError
					require.ErrorAs(t, err, &failover)
					require.Equal(t, GatewayFailureStageRequestCompatibility, failover.Stage)
					require.Equal(t, GatewayFailureScopeRequest, failover.Scope)
					require.Equal(t, OpenAIHTTPContinuationUnsupportedReason, failover.Reason)
					require.Equal(t, NextAccountRetry, failover.NextAccountAction)
					require.Equal(t, http.StatusBadRequest, failover.ClientStatusCode)
					require.Contains(t, failover.ClientMessage, "previous_response_id")
					require.False(t, c.Writer.Written())
				} else {
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
					require.Contains(t, rec.Body.String(), "previous_response_id")
				}
			})
		}
	}
}

func TestGatewayForwardAsResponsesRejectsContinuation(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, managed := range []bool{false, true} {
				t.Run(fmt.Sprintf("legacy=%t/stream=%t/managed=%t", legacy, stream, managed), func(t *testing.T) {
					input := `"input":"continue"`
					if legacy {
						input = `"messages":[{"role":"user","content":"continue"}]`
					}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5",%s,"previous_response_id":" resp_previous ","stream":%t}`, input, stream))
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
					upstream := &httpUpstreamRecorder{err: errors.New("unexpected upstream request")}
					svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
					if managed {
						svc.accountRepo = &stubOpenAIAccountRepo{}
					}

					result, err := svc.ForwardAsResponses(context.Background(), c, newAnthropicAPIKeyAccountForTest(), body, nil)
					require.Empty(t, upstream.requests)
					require.Error(t, err)
					require.Nil(t, result)
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.code").String())
					require.Contains(t, rec.Body.String(), "previous_response_id")
					require.True(t, IsResponseCommitted(c))
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover))
				})
			}
		}
	}
}

func TestGatewayForwardAsResponsesAllowsRootRequests(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, anchor := range []string{"", `,"previous_response_id":""`, `,"previous_response_id":null`, `,"previous_response_id":"  "`} {
				t.Run(fmt.Sprintf("legacy=%t/stream=%t/anchor=%s", legacy, stream, anchor), func(t *testing.T) {
					input := `"input":"hello"`
					if legacy {
						input = `"messages":[{"role":"user","content":"hello"}]`
					}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5",%s,"stream":%t%s}`, input, stream, anchor))
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
					upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
					svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

					result, err := svc.ForwardAsResponses(context.Background(), c, newAnthropicAPIKeyAccountForTest(), body, nil)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.requests, 1)
					require.Equal(t, "/v1/messages", upstream.lastReq.URL.Path)
					require.Equal(t, "user", gjson.GetBytes(upstream.lastBody, "messages.0.role").String())
					require.Equal(t, "hello", gjson.GetBytes(upstream.lastBody, "messages.0.content").String())
					require.True(t, gjson.GetBytes(upstream.lastBody, "stream").Bool())
					require.Equal(t, stream, result.Stream)
					require.Equal(t, http.StatusOK, rec.Code)
					require.Contains(t, rec.Body.String(), "pong")
				})
			}
		}
	}
}
