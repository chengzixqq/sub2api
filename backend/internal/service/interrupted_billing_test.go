//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInterruptedStreamBillingDecisions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		in            FailureBillingInput
		reason        string
		input, output int
		onlyReason    string
		onlyOutput    int
	}{
		{"accepted_rate_limit", FailureBillingInput{UpstreamAccepted: true, Err: &UpstreamFailoverError{StatusCode: 429}}, "accepted_no_output", 25, 1, "estimated_disabled", 0},
		{"metered_auth_exemption", FailureBillingInput{UpstreamAccepted: true, MeteredOutputTokens: 3, Err: &UpstreamFailoverError{StatusCode: 401}}, "credential_failure", 0, 0, "credential_failure", 0},
		{"metered_request_exemption", FailureBillingInput{UpstreamAccepted: true, MeteredOutputTokens: 3, Err: &UpstreamFailoverError{Scope: GatewayFailureScopeRequest}}, "request_rejected", 0, 0, "request_rejected", 0},
		{"empty", FailureBillingInput{}, "no_output_no_usage", 0, 0, "no_output_no_usage", 0},
		{"accepted", FailureBillingInput{UpstreamAccepted: true}, "accepted_no_output", 25, 1, "estimated_disabled", 0},
		{"content", FailureBillingInput{OutputStarted: true, MeteredOutputTokens: 15}, "interrupted_stream", 25, 15, "estimated_disabled", 0},
		{"late_auth", FailureBillingInput{OutputStarted: true, Err: &UpstreamFailoverError{StatusCode: 401, Stage: GatewayFailureStageAccountAuth}}, "interrupted_stream", 25, 1, "estimated_disabled", 0},
		{"late_request", FailureBillingInput{OutputStarted: true, Err: &UpstreamFailoverError{Scope: GatewayFailureScopeRequest}}, "interrupted_stream", 25, 1, "estimated_disabled", 0},
		{"partial", FailureBillingInput{Usage: ClaudeUsage{InputTokens: 12, OutputTokens: 1}, MeteredOutputTokens: 16}, "partial_usage_metered_output", 12, 16, "upstream_usage", 1},
		{"reported_partial", FailureBillingInput{UpstreamAccepted: true, ReportedPartialOutput: 11}, "partial_usage_metered_output", 25, 11, "upstream_usage", 11},
		{"partial_no_input", FailureBillingInput{UpstreamAccepted: true, Usage: ClaudeUsage{OutputTokens: 12}}, "partial_usage_estimated_input", 25, 12, "upstream_usage", 12},
		{"larger_report", FailureBillingInput{Usage: ClaudeUsage{InputTokens: 12, OutputTokens: 19}, MeteredOutputTokens: 16}, "upstream_usage", 12, 19, "upstream_usage", 19},
		{"terminal_zero_empty", FailureBillingInput{TerminalUsageSeen: true, UpstreamAccepted: true}, "terminal_zero_usage", 0, 0, "terminal_zero_usage", 0},
		{"terminal_zero_with_content", FailureBillingInput{TerminalUsageSeen: true, UpstreamAccepted: true, OutputStarted: true, MeteredOutputTokens: 8}, "interrupted_stream", 25, 8, "estimated_disabled", 0},
		{"terminal", FailureBillingInput{TerminalUsageSeen: true, Usage: ClaudeUsage{InputTokens: 12, OutputTokens: 1}, MeteredOutputTokens: 16}, "upstream_usage", 12, 1, "upstream_usage", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			in.EstimatedPromptTokens = 25
			d := DecideFailureBilling(in)
			require.Equal(t, tc.reason, d.Reason)
			require.Equal(t, tc.input, d.Usage.InputTokens)
			require.Equal(t, tc.output, d.Usage.OutputTokens)
			in.UpstreamUsageOnly = true
			d = DecideFailureBilling(in)
			require.Equal(t, tc.onlyReason, d.Reason)
			require.Equal(t, tc.onlyOutput, d.Usage.OutputTokens)
			if d.Billable {
				require.Equal(t, BillingProvenanceFailedUpstream, d.Provenance)
			}
		})
	}
}
