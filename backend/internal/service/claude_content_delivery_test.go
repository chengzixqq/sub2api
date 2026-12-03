//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaudePreludeRejectionIsUnbilledAcrossFourPaths(t *testing.T) {
	for _, route := range []string{"native", "passthrough", "chat", "responses"} {
		for _, rejection := range []struct {
			kind   string
			status int
		}{{"rate_limit_error", 429}, {"authentication_error", 401}, {"permission_error", 403}} {
			t.Run(fmt.Sprintf("%s/%d", route, rejection.status), func(t *testing.T) {
				c, _ := nativeMessagesErrorContext()
				StreamOutputMeterFor(c)
				prefix := "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{}}}` + "\n\n"
				wire := prefix + fmt.Sprintf("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":%q,\"message\":\"rejected\"}}\n\n", rejection.kind)
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}
				svc := newForwardPartialUsageServiceForTest(&anthropicHTTPUpstreamRecorder{resp: resp})
				account := nativeMessagesErrorAccount(route == "passthrough")
				var result *ForwardResult
				var err error
				switch route {
				case "chat":
					result, err = svc.ForwardAsChatCompletions(t.Context(), c, account, []byte(`{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
				case "responses":
					result, err = svc.ForwardAsResponses(t.Context(), c, account, []byte(`{"model":"claude-sonnet-4-5","stream":true,"input":"hi"}`), nil)
				default:
					result, err = forwardNativeMessagesRequest(t, c, svc, account, true)
				}
				require.Error(t, err)
				require.False(t, c.GetBool(GatewayUpstreamDeliveredKey))
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				snap := StreamOutputMeterFor(c).Snapshot()
				in := FailureBillingInput{Err: failure, UpstreamAccepted: snap.Accepted, TerminalUsageSeen: snap.TerminalUsageSeen, EstimatedPromptTokens: 100}
				if result != nil {
					in.Usage = result.Usage
				}
				decision := DecideFailureBilling(in)
				if rejection.status == 429 {
					require.True(t, decision.Billable)
					require.Equal(t, 100, decision.Usage.InputTokens)
					require.Equal(t, 1, decision.Usage.OutputTokens)
					require.Equal(t, BillingProvenanceFailedEstimated, decision.Provenance)
				} else {
					require.False(t, decision.Billable)
				}
			})
		}
	}
}
