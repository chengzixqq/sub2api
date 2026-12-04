package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.RefusalDisableRepository = (*userRepository)(nil)

func (r *userRepository) RefusalDisableUntil(ctx context.Context, userID int64) (time.Time, error) {
	var until time.Time
	rows, err := r.sql.QueryContext(ctx, `SELECT p.ends_at
 FROM users u
 JOIN refusal_user_state s ON s.user_id=u.id
 JOIN refusal_penalties p ON p.id=s.disabled_by_penalty_id AND p.user_id=u.id
 WHERE u.id=$1 AND u.status='disabled' AND u.deleted_at IS NULL
 AND p.kind='disable' AND p.lifted_at IS NULL AND p.overridden_at IS NULL
 AND p.starts_at<=NOW() AND p.ends_at>NOW()`, userID)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return time.Time{}, rows.Err()
	}
	if err := rows.Scan(&until); err != nil {
		return time.Time{}, err
	}
	return until, rows.Err()
}
