package repository

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/lib/pq"
)

// Callers hold the eligible user rows for the duration of the status transaction.
// Releasing an owned disable resets the strike window, including when another
// policy takes over while the account stays disabled.
func overrideRefusalDisables(ctx context.Context, exec sqlExecutor, userIDs []int64) error {
	_, err := exec.ExecContext(ctx, `WITH overridden AS (
  UPDATE refusal_penalties p SET overridden_at=statement_timestamp()
  FROM refusal_user_state s WHERE s.user_id=ANY($1) AND p.user_id=s.user_id AND p.kind='disable' AND p.id=s.disabled_by_penalty_id
    AND p.lifted_at IS NULL AND p.overridden_at IS NULL RETURNING p.id,p.user_id
 ) UPDATE refusal_user_state s SET disabled_by_penalty_id=NULL,
    strikes=0, strike_reset_at=statement_timestamp(), count_after=statement_timestamp()
 FROM overridden o WHERE s.user_id=o.user_id AND s.disabled_by_penalty_id=o.id`, pq.Array(userIDs))
	return err
}

func (r *refusalPenaltyRepository) recoverExpired(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `SELECT p.id,p.user_id FROM refusal_user_state s JOIN refusal_penalties p ON p.id=s.disabled_by_penalty_id
 WHERE p.ends_at<=NOW() AND p.overridden_at IS NULL AND p.lifted_at IS NULL ORDER BY p.ends_at LIMIT 500`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type due struct{ id, user int64 }
	var list []due
	for rows.Next() {
		var d due
		if err = rows.Scan(&d.id, &d.user); err != nil {
			return err
		}
		list = append(list, d)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.recoverOne(ctx, d.id, d.user); err != nil {
			r.recoveryFailures.Add(1)
			slog.Warn("Recover refusal disable", "penalty_id", d.id, "user_id", d.user, "error", err)
		}
	}
	return ctx.Err()
}

func (r *refusalPenaltyRepository) recoverOne(ctx context.Context, id, user int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", user); err != nil {
		return err
	}
	changed, err := restoreOwnedDisable(ctx, tx, user, id, true)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed {
		r.changed(ctx, user, true)
	}
	return nil
}

// All paths lock users first. Recheck both ownership and status in the UPDATE
// after acquiring the lock, including for manual lifts.
func restoreOwnedDisable(ctx context.Context, tx *sql.Tx, user, id int64, dueOnly bool) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE users u SET status='active', updated_at=clock_timestamp()
 FROM refusal_user_state s JOIN refusal_penalties p ON p.id=s.disabled_by_penalty_id
 WHERE u.id=$1 AND u.status='disabled' AND u.deleted_at IS NULL AND s.user_id=u.id AND p.id=$2
 AND p.user_id=u.id AND p.kind='disable' AND p.overridden_at IS NULL AND p.lifted_at IS NULL
 AND (NOT $3 OR p.ends_at<=clock_timestamp())`, user, id, dueOnly)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 && dueOnly {
		// Relinquish stale ownership if a different status was written externally.
		_, err = tx.ExecContext(ctx, `UPDATE refusal_penalties p SET overridden_at=clock_timestamp()
  FROM refusal_user_state s WHERE p.id=$2 AND s.user_id=$1 AND s.disabled_by_penalty_id=p.id AND p.ends_at<=NOW()
  AND p.overridden_at IS NULL AND p.lifted_at IS NULL`, user, id)
		if err != nil {
			return false, err
		}
	}
	// Release ownership and start a fresh window atomically. The original
	// events and penalty keep their historical strike numbers.
	result, err = tx.ExecContext(ctx, `UPDATE refusal_user_state SET disabled_by_penalty_id=NULL,
    strikes=0, strike_reset_at=statement_timestamp(), count_after=statement_timestamp()
    WHERE user_id=$1 AND disabled_by_penalty_id=$2 AND EXISTS (SELECT 1 FROM refusal_penalties WHERE id=$2 AND (NOT $3 OR ends_at<=clock_timestamp()))`, user, id, dueOnly)
	if err != nil {
		return false, err
	}
	n, err = result.RowsAffected()
	return n > 0, err
}

func (r *refusalPenaltyRepository) changed(ctx context.Context, user int64, auth bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if auth && r.auth != nil {
		r.auth.InvalidateAuthCacheByUserID(ctx, user)
	}
	if r.cache != nil {
		r.cache.changed(ctx, user)
	}
}
