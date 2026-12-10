package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSContinuationPreservesUnavailableHistory(t *testing.T) {
	previousPingIdle := openAIWSIngressPreflightPingIdle
	openAIWSIngressPreflightPingIdle = 0
	t.Cleanup(func() { openAIWSIngressPreflightPingIdle = previousPingIdle })

	for _, tc := range []struct {
		name          string
		bridge        bool
		firstID       string
		secondID      string
		pingFailure   bool
		upstreamError bool
		toolOutput    bool
		changedConfig bool
	}{
		{name: "bridge unrelated anchor keeps its delta", bridge: true, secondID: "resp_external"},
		{name: "bridge external history cannot fail over as full replay", bridge: true, secondID: "resp_external", upstreamError: true},
		{name: "native preflight requires full text history", firstID: "resp_external", secondID: "resp_first", pingFailure: true},
		{name: "native preflight requires history beyond matching tool calls", firstID: "resp_external", secondID: "resp_first", pingFailure: true, toolOutput: true},
		{name: "native missing anchor requires full history", firstID: "resp_external", secondID: "resp_first", upstreamError: true},
		{name: "native strict mode preserves unrelated anchor", secondID: "resp_external"},
		{name: "native strict mode preserves external history on configuration change", firstID: "resp_external", secondID: "resp_first", changedConfig: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newOpenAIWSV2TestConfig()
			cfg.Security.URLAllowlist.Enabled = false
			cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = tc.bridge
			cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
			cfg.Gateway.OpenAIWS.IngressPreviousResponseRecoveryEnabled = true
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

			firstEvent := []byte(`{"type":"response.completed","response":{"id":"resp_first","model":"gpt-5.1","output":[{"type":"function_call","call_id":"call_first","name":"inspect","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1}}}`)
			secondEvent := []byte(`{"type":"response.completed","response":{"id":"resp_second","model":"gpt-5.1","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)
			secondUpstreamEvent := secondEvent
			if tc.upstreamError {
				secondUpstreamEvent = []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"missing anchor"}}`)
			}
			firstConn := &openAIWSCaptureConn{events: [][]byte{firstEvent, secondUpstreamEvent}}
			var upstreamConn openAIWSClientConn = firstConn
			if tc.pingFailure {
				upstreamConn = &openAIWSPreflightFailConn{events: [][]byte{firstEvent}}
			}
			replacementConn := &openAIWSCaptureConn{events: [][]byte{secondEvent}}
			dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{upstreamConn, replacementConn}}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(dialer)
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(firstEvent) + "\n\n"))},
				{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(secondEvent) + "\n\n"))},
			}}
			if tc.bridge && tc.upstreamError {
				upstream.responses[1] = newOpenAIRejectedFieldTestResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"limited"}}`)
			}
			svc := &OpenAIGatewayService{
				cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{},
				openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
				toolCorrector:    NewCodexToolCorrector(), openaiWSPool: pool,
			}
			account := &Account{
				ID: 751, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test"},
				Extra:       map[string]any{"responses_websockets_v2_enabled": true},
				Concurrency: 1, Status: StatusActive, Schedulable: true,
			}
			serverErrors := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					serverErrors <- err
					return
				}
				defer func() { _ = conn.CloseNow() }()
				ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				defer cancel()
				_, firstMessage, err := conn.Read(ctx)
				if err != nil {
					serverErrors <- err
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r.Clone(ctx)
				serverErrors <- svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, account, "sk-test", firstMessage, nil)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			firstAnchor := ""
			if tc.firstID != "" {
				firstAnchor = fmt.Sprintf(`,"previous_response_id":%q`, tc.firstID)
			}
			firstPayload := []byte(`{"type":"response.create","model":"gpt-5.1","store":true,"input":[{"type":"input_text","text":"first"}]` + firstAnchor + `}`)
			require.NoError(t, client.Write(ctx, coderws.MessageText, firstPayload))
			_, firstResult, err := client.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, "resp_first", gjson.GetBytes(firstResult, "response.id").String())

			secondInput := `[{"type":"input_text","text":"second"}]`
			if tc.toolOutput {
				secondInput = `[{"type":"function_call_output","call_id":"call_first","output":"done"}]`
			}
			changedConfig := ""
			if tc.changedConfig {
				changedConfig = `,"instructions":"updated instructions"`
			}
			secondPayload := []byte(fmt.Sprintf(`{"type":"response.create","model":"gpt-5.1","store":false,"previous_response_id":%q,"input":%s%s}`, tc.secondID, secondInput, changedConfig))
			require.NoError(t, client.Write(ctx, coderws.MessageText, secondPayload))
			_, secondResult, readErr := client.Read(ctx)
			wantError := tc.pingFailure || tc.upstreamError
			if wantError {
				_ = client.CloseNow()
			} else {
				require.NoError(t, readErr)
				require.Equal(t, "resp_second", gjson.GetBytes(secondResult, "response.id").String())
				require.NoError(t, client.Close(coderws.StatusNormalClosure, "done"))
			}
			select {
			case proxyErr := <-serverErrors:
				if wantError {
					require.Error(t, proxyErr)
				} else {
					require.NoError(t, proxyErr)
				}
				if tc.bridge && tc.upstreamError {
					retryPayload, retryCurrentTurn := OpenAIWSCurrentTurnRetryPayload(proxyErr)
					require.True(t, retryCurrentTurn)
					require.Empty(t, retryPayload, "external history cannot be reconstructed on a replacement account")
				}
			case <-ctx.Done():
				t.Fatal("websocket continuation proxy did not finish")
			}
			if tc.bridge {
				require.Equal(t, 0, dialer.DialCount())
				require.Len(t, upstream.bodies, 2)
				require.Equal(t, tc.firstID, gjson.GetBytes(upstream.bodies[0], "previous_response_id").String())
				require.Equal(t, tc.secondID, gjson.GetBytes(upstream.bodies[1], "previous_response_id").String())
				require.JSONEq(t, secondInput, gjson.GetBytes(upstream.bodies[1], "input").Raw)
			} else {
				require.Equal(t, 1, dialer.DialCount(), "incomplete history must retain its original continuation connection")
				if !tc.pingFailure {
					firstConn.mu.Lock()
					writes := append([]map[string]any(nil), firstConn.writes...)
					firstConn.mu.Unlock()
					require.Len(t, writes, 2)
					secondWrite := requestToJSONString(writes[1])
					require.Equal(t, tc.secondID, gjson.Get(secondWrite, "previous_response_id").String())
					require.JSONEq(t, secondInput, gjson.Get(secondWrite, "input").Raw)
				}
			}
		})
	}
}
