package service

import (
	"context"
	"time"
)

type refusalDisableCounter interface {
	CountRefusalDisables(context.Context, time.Time, time.Time, string, *int64) (int64, error)
}

func (s *OpsAlertEvaluatorService) refusalDisableMetric(ctx context.Context, start, end time.Time, platform string, group *int64) (float64, bool) {
	repo, ok := s.opsRepo.(refusalDisableCounter)
	if !ok {
		return 0, false
	}
	n, err := repo.CountRefusalDisables(ctx, start, end, platform, group)
	return float64(n), err == nil
}
