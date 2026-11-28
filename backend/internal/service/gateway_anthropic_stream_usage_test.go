package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropicStreamRepeatedStartPreservesOutputUsage(t *testing.T) {
	svc := &GatewayService{}
	for name, parse := range map[string]func(string, *ClaudeUsage){
		"standard":    svc.parseSSEUsage,
		"passthrough": parseSSEUsagePassthrough,
	} {
		for _, anomalous := range []string{"0", "-3"} {
			t.Run(name+"/"+anomalous, func(t *testing.T) {
				var usage ClaudeUsage
				parse(`{"type":"message_start","message":{"usage":{"output_tokens":8}}}`, &usage)
				require.Equal(t, 8, usage.OutputTokens)
				parse(`{"type":"message_start","message":{"usage":{"output_tokens":`+anomalous+`}}}`, &usage)
				require.Equal(t, 8, usage.OutputTokens)
				parse(`{"type":"message_delta","usage":{"output_tokens":20}}`, &usage)
				require.Equal(t, 20, usage.OutputTokens)
			})
		}
	}
}

func TestAnthropicUpstreamPingWithoutUsageDoesNotMarkDelivery(t *testing.T) {
	for _, mode := range []string{"standard", "passthrough"} {
		t.Run(mode, func(t *testing.T) {
			svc := newToolNameSplitGatewayService()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"ping\"}\n\n" + tnErrorEvent))}
			var result *streamingResult
			var err error
			if mode == "passthrough" {
				result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "model")
			} else {
				result, err = svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "model", "model", false)
			}
			var eventError *sseStreamErrorEventError
			require.ErrorAs(t, err, &eventError)
			require.False(t, result.usage.hasObservedTokens())
			require.Nil(t, result.firstTokenMs)
			require.False(t, c.GetBool(GatewayUpstreamDeliveredKey))
		})
	}
}
