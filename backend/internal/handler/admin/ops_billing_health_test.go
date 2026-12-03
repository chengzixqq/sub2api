package admin

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBillingHealthAlertRuleValidation(t *testing.T) {
	for _, name := range []string{"billing_failure_count", "billing_retry_backlog", "billing_dead_letter_count", "user_rate_fallback_count", "ssrf_block_count"} {
		t.Run(name, func(t *testing.T) {
			repo := &opsRuleCaptureRepo{}
			r := newOpsRuleTestRouter(repo)
			payload := map[string]any{"name": "Operations threshold", "metric_type": name, "operator": ">", "threshold": 123, "window_minutes": 60}
			res := serveOps(r, http.MethodPost, "/alert-rules", payload)
			require.Equal(t, 200, res.Code, res.Body.String())
			require.Equal(t, name, repo.created.MetricType)
			payload["filters"] = map[string]any{"group_id": 1}
			res = serveOps(r, http.MethodPut, "/alert-rules/1", payload)
			require.Equal(t, 400, res.Code, res.Body.String())
		})
	}
}
