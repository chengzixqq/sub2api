package repository

import (
	"context"
	"database/sql"
	"errors"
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
 WHERE p.user_id=s.user_id AND p.kind='disable' AND p.overridden_at IS NULL AND p.lifted_at IS NULL ORDER BY p.ends_at LIMIT 500`)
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

// All paths lock users first. Recheck both ownership and status
// after acquiring the lock, including for manual lifts.
func restoreOwnedDisable(ctx context.Context, tx *sql.Tx, user, id int64, transition bool) (bool, error) {
	var endsAt time.Time
	var status string
	var deleted bool
	err := tx.QueryRowContext(ctx, `SELECT p.ends_at,u.status,u.deleted_at IS NOT NULL
 FROM refusal_user_state s JOIN refusal_penalties p ON p.id=s.disabled_by_penalty_id
 JOIN users u ON u.id=s.user_id
 WHERE u.id=$1 AND p.id=$2 AND p.user_id=u.id
 AND p.kind='disable' AND p.overridden_at IS NULL AND p.lifted_at IS NULL
 FOR UPDATE OF s,p`, user, id).Scan(&endsAt, &status, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status == "disabled" || deleted {
		if !deleted {
			if _, err = tx.ExecContext(ctx, `UPDATE users SET status='active',updated_at=clock_timestamp() WHERE id=$1`, user); err != nil {
				return false, err
			}
		}
		// The API suspension survives account restoration. Counting resumes at
		// its expiry, including when this worker runs before that expiry.
		_, err = tx.ExecContext(ctx, `UPDATE refusal_user_state SET disabled_by_penalty_id=NULL,
            count_after=$3,strike_reset_at=$3 WHERE user_id=$1 AND disabled_by_penalty_id=$2`, user, id, endsAt)
	} else {
		if transition {
			if _, err = tx.ExecContext(ctx, `UPDATE refusal_penalties SET overridden_at=clock_timestamp() WHERE id=$1`, id); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE refusal_user_state SET disabled_by_penalty_id=NULL,
            strikes=0,count_after=statement_timestamp(),strike_reset_at=statement_timestamp()
            WHERE user_id=$1 AND disabled_by_penalty_id=$2`, user, id)
	}
	return err == nil, err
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
