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

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudePreludeIsAcceptedBeforeContentDelivery(t *testing.T) {
	const prelude = "data: {\"type\":\"ping\"}\n\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\n\n"
	for _, route := range []string{"standard", "passthrough", "antigravity", "bedrock"} {
		t.Run(route, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			meter := StreamOutputMeterFor(c)
			t.Cleanup(meter.Release)
			beginUpstreamResponseModelObservation(c)
			resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(prelude))}
			s := newToolNameSplitGatewayService()
			switch route {
			case "standard":
				_, _ = s.handleStreamingResponse(t.Context(), resp, c, &Account{}, time.Now(), "m", "m", false)
			case "passthrough":
				_, _ = s.handleStreamingResponseAnthropicAPIKeyPassthrough(t.Context(), resp, c, &Account{}, time.Now(), "m")
			case "antigravity":
				ag := newAntigravityCompatService(config.GatewayConfig{}, nil)
				ag.streamUpstreamResponse(c, resp, time.Now())
			case "bedrock":
				raw := bedrockChunkFrame(`{"type":"message_start","message":{"content":[]}}`)
				resp.Body = io.NopCloser(bytes.NewReader(raw))
				_, _ = s.handleBedrockStreamingResponse(t.Context(), resp, c, &Account{}, time.Now(), "m")
			}
			require.True(t, meter.Snapshot().Accepted)
			require.Zero(t, meter.Snapshot().ContentEvents)
			require.False(t, c.GetBool(GatewayUpstreamDeliveredKey))
		})
	}
}

func TestInterruptedStreamForwardBilling(t *testing.T) {
	const content = "Please meet me at the station entrance at seven."
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/claude":
			fmt.Fprint(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":17,"output_tokens":1}}}`+"\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", content)
		case "/accepted":
			fmt.Fprint(w, "event: response.created\ndata: "+`{"type":"response.created","response":{"status":"in_progress"}}`+"\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid credential"}}`)
		}
	}))
	defer upstream.Close()
	for _, route := range []string{"/claude", "/accepted", "/auth"} {
		t.Run(route[1:], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", upstream.URL+route, nil)
			require.NoError(t, err)
			resp, err := upstream.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/", nil)
			meter := StreamOutputMeterFor(c)
			t.Cleanup(meter.Release)
			beginUpstreamResponseModelObservation(c)
			in := FailureBillingInput{EstimatedPromptTokens: 25}
			switch route {
			case "/claude":
				s := &GatewayService{cfg: &config.Config{}, rateLimitService: &RateLimitService{}}
				result, forwardErr := s.handleStreamingResponse(ctx, resp, c, &Account{ID: 1}, time.Now(), "claude-sonnet-4", "claude-sonnet-4", false)
				require.Error(t, forwardErr)
				require.NotNil(t, result)
				in.Usage = *result.usage
			case "/accepted":
				s := newOpenAIUpstreamDeliveredService()
				s.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
				_, forwardErr := s.handleStreamingResponse(ctx, resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "gpt-5", "gpt-5")
				require.Error(t, forwardErr)
			default:
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				svc.rateLimitService = NewRateLimitService(&systemOnePolicyAccountRepo{}, nil, svc.cfg, nil, nil)
				result, forwardErr := forwardNativeMessagesRequest(t, c, svc, nativeMessagesErrorAccount(true), true)
				require.Nil(t, result)
				require.ErrorAs(t, forwardErr, &in.Err)
				require.Equal(t, http.StatusUnauthorized, in.Err.StatusCode)
			}
			snap := meter.Snapshot()
			in.UpstreamAccepted, in.TerminalUsageSeen, in.MeteredOutputTokens = snap.Accepted, snap.TerminalUsageSeen, snap.MeteredOutputTokens
			in.OutputStarted = c.GetBool(GatewayUpstreamDeliveredKey)
			decision := DecideFailureBilling(in)
			switch route {
			case "/claude":
				n, err := claudetok.CountText(content, claudetok.FamilyV3)
				require.NoError(t, err)
				require.Equal(t, n, decision.Usage.OutputTokens)
				require.Equal(t, 17, decision.Usage.InputTokens)
				require.Equal(t, "partial_usage_metered_output", decision.Reason)
			case "/accepted":
				require.Zero(t, snap.ContentEvents)
				require.Zero(t, snap.MeteredOutputTokens)
				require.Equal(t, "accepted_no_output", decision.Reason)
				require.Equal(t, 25, decision.Usage.InputTokens)
				require.Equal(t, 1, decision.Usage.OutputTokens)
			case "/auth":
				require.False(t, decision.Billable)
			}
		})
	}
}
