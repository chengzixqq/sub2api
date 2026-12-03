package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *opsRepository) CountRefusalDisables(ctx context.Context, start, end time.Time, platform string, group *int64) (int64, error) {
	var count int64
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM refusal_events
 WHERE counted AND action='disable' AND created_at >= $1 AND created_at < $2
 AND ($3='' OR platform=$3) AND ($4::bigint IS NULL OR group_id=$4)`, start, end, platform, group).Scan(&count)
	return count, err
}

func (r *refusalPenaltyRepository) RefusalCounts(ctx context.Context) (service.RefusalMetrics, error) {
	m := service.RefusalMetrics{RecoveryFailures: r.recoveryFailures.Load(), ByCategory: map[string]service.RefusalCategoryCounts{}}
	tx, err := riskReadTx(ctx, r.db)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT category,count(*),count(*) FILTER(WHERE action='block'),count(*) FILTER(WHERE action='disable')
 FROM refusal_events GROUP BY category`)
	if err != nil {
		return m, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cat string
		var n service.RefusalCategoryCounts
		if err = rows.Scan(&cat, &n.Refusals, &n.Blocks, &n.Disables); err != nil {
			return m, err
		}
		m.ByCategory[cat] = n
	}
	if err = rows.Err(); err != nil {
		return m, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE kind='block'),count(*) FILTER(WHERE kind='disable') FROM refusal_penalties WHERE ends_at>NOW() AND lifted_at IS NULL AND overridden_at IS NULL`).Scan(&m.ActiveBlocks, &m.ActiveDisables)
	return m, err
}
