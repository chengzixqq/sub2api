//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type refusalAlertRepository struct {
	OpsRepository
	count    int64
	err      error
	start    time.Time
	end      time.Time
	platform string
	group    *int64
}

func (r *refusalAlertRepository) CountRefusalDisables(_ context.Context, start, end time.Time, platform string, group *int64) (int64, error) {
	r.start, r.end, r.platform, r.group = start, end, platform, group
	return r.count, r.err
}

func (*refusalAlertRepository) GetDashboardOverview(context.Context, *OpsDashboardFilter) (*OpsDashboardOverview, error) {
	return nil, errors.New("dashboard query is unavailable")
}

func TestRefusalDisableAlertMetric(t *testing.T) {
	repo := &refusalAlertRepository{count: 3}
	svc := &OpsAlertEvaluatorService{opsRepo: repo}
	start, end := time.Now().Add(-time.Hour), time.Now()
	group := int64(42)
	rule := &OpsAlertRule{MetricType: "refusal_disable_count"}
	value, ok := svc.computeRuleMetric(t.Context(), rule, nil, start, end, PlatformAnthropic, &group)
	require.True(t, ok)
	require.Equal(t, float64(3), value)
	require.Equal(t, start, repo.start)
	require.Equal(t, end, repo.end)
	require.Equal(t, PlatformAnthropic, repo.platform)
	require.Equal(t, &group, repo.group)
	repo.err = errors.New("database unavailable")
	_, ok = svc.computeRuleMetric(t.Context(), rule, nil, start, end, "", nil)
	require.False(t, ok)
}
