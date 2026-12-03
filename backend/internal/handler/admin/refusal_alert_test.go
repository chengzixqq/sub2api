package admin

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRefusalDisableAlertRule(t *testing.T) {
	repo := &opsRuleCaptureRepo{}
	rec := serveOps(newOpsRuleTestRouter(repo), http.MethodPost, "/alert-rules", map[string]any{
		"name": "Refusal disables", "metric_type": "refusal_disable_count", "operator": ">", "threshold": 1,
		"window_minutes": 5, "sustained_minutes": 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, repo.created)
	require.Equal(t, "refusal_disable_count", repo.created.MetricType)
}
