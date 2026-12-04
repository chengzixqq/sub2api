package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const refusalEventDetails = `
 SELECT e.id,e.created_at,e.user_id,coalesce(u.email,'') user_email,coalesce(u.username,'') username,
 e.api_key_id,coalesce(k.name,'') api_key_name,e.group_id,g.name group_name,e.channel_id,c.name channel_name,
 e.platform,e.account_id,e.model,e.request_id,e.category,e.explanation,e.inbound_endpoint,e.client_ip,e.user_agent,
 e.counted,e.strike_no,e.action,e.penalty_id,e.not_counted_reason
 FROM refusal_events e LEFT JOIN users u ON u.id=e.user_id LEFT JOIN api_keys k ON k.id=e.api_key_id
 LEFT JOIN groups g ON g.id=e.group_id LEFT JOIN channels c ON c.id=e.channel_id`

const refusalPenaltyDetails = `
 SELECT p.id,p.user_id,coalesce(u.email,'') user_email,coalesce(u.username,'') username,p.kind,p.scope_type,p.scope_id,
 CASE p.scope_type WHEN 'group' THEN g.name WHEN 'channel' THEN c.name WHEN 'platform' THEN p.scope_platform END scope_name,
 p.strike_no,p.starts_at,p.ends_at,p.lifted_at,p.lifted_by,a.email lifted_by_email,p.lift_note,
 CASE WHEN p.overridden_at IS NOT NULL THEN 'overridden' WHEN p.lifted_at IS NOT NULL THEN 'lifted'
 WHEN p.ends_at<=NOW() THEN 'expired' ELSE 'active' END status,p.trigger_event_id,e.category trigger_category
 FROM refusal_penalties p LEFT JOIN users u ON u.id=p.user_id LEFT JOIN users a ON a.id=p.lifted_by
 LEFT JOIN groups g ON p.scope_type='group' AND g.id=p.scope_id LEFT JOIN channels c ON p.scope_type='channel' AND c.id=p.scope_id
 LEFT JOIN refusal_events e ON e.id=p.trigger_event_id`

var errPenaltyNotFound = infraerrors.NotFound("PENALTY_NOT_FOUND", "Penalty not found")
var errPenaltyInactive = infraerrors.Conflict("PENALTY_INACTIVE", "Penalty is no longer active")

func riskReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

type riskFilter struct {
	clauses []string
	args    []any
}

func (f *riskFilter) add(column, op string, value any) {
	f.args = append(f.args, value)
	f.clauses = append(f.clauses, fmt.Sprintf("%s %s $%d", column, op, len(f.args)))
}
func (r *refusalPenaltyRepository) ListRefusalEvents(ctx context.Context, input service.RefusalEventFilter, page, size int) (service.RiskPage, error) {
	var f riskFilter
	if input.UserID > 0 {
		f.add("user_id", "=", input.UserID)
	}
	if input.GroupID > 0 {
		f.add("group_id", "=", input.GroupID)
	}
	if input.ChannelID > 0 {
		f.add("channel_id", "=", input.ChannelID)
	}
	if input.Category != "" {
		f.add("category", "=", input.Category)
	}
	if input.From != nil {
		f.add("created_at", ">=", *input.From)
	}
	if input.To != nil {
		f.add("created_at", "<=", *input.To)
	}
	return r.riskPage(ctx, refusalEventDetails, f, page, size)
}

func (r *refusalPenaltyRepository) ListRefusalPenalties(ctx context.Context, input service.RefusalPenaltyFilter, page, size int) (service.RiskPage, error) {
	var f riskFilter
	if input.UserID > 0 {
		f.add("user_id", "=", input.UserID)
	}
	if input.Kind != "" {
		f.add("kind", "=", input.Kind)
	}
	if input.State == "active" {
		f.add("status", "=", "active")
	}
	return r.riskPage(ctx, refusalPenaltyDetails, f, page, size)
}

func (r *refusalPenaltyRepository) riskPage(ctx context.Context, view string, f riskFilter, page, size int) (service.RiskPage, error) {
	result := service.RiskPage{Items: []json.RawMessage{}}
	tx, err := riskReadTx(ctx, r.db)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	from := " FROM (" + view + ") d"
	if len(f.clauses) > 0 {
		from += " WHERE " + strings.Join(f.clauses, " AND ")
	}
	if err = tx.QueryRowContext(ctx, "SELECT count(*)"+from, f.args...).Scan(&result.Total); err != nil {
		return result, err
	}
	if int64(page-1) > result.Total/int64(size) {
		return result, nil
	}
	paging := fmt.Sprintf(" ORDER BY id DESC LIMIT $%d OFFSET $%d", len(f.args)+1, len(f.args)+2)
	rows, err := tx.QueryContext(ctx, "SELECT row_to_json(d)"+from+paging, append(f.args, size, int64(page-1)*int64(size))...)
	if err != nil {
		return result, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item json.RawMessage
		if err = rows.Scan(&item); err != nil {
			return result, err
		}
		result.Items = append(result.Items, item)
	}
	return result, rows.Err()
}

func (r *refusalPenaltyRepository) LiftRefusalPenalty(ctx context.Context, id, actor int64, note string) (*service.RefusalLiftResult, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return nil, err
	}
	var user int64
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM refusal_penalties WHERE id=$1", id).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPenaltyNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", user); err != nil {
		return nil, err
	}
	var kind string
	err = tx.QueryRowContext(ctx, `SELECT kind FROM refusal_penalties WHERE id=$1 AND lifted_at IS NULL AND overridden_at IS NULL AND ends_at>clock_timestamp() FOR UPDATE`, id).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPenaltyInactive
	}
	if err != nil {
		return nil, err
	}
	result := &service.RefusalLiftResult{Kind: kind}
	var restored bool
	if kind == "disable" {
		if restored, err = restoreOwnedDisable(ctx, tx, user, id, false); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `WITH cutoff AS (SELECT clock_timestamp() AS at)
 INSERT INTO refusal_user_state(user_id,count_after,strike_reset_at) SELECT $1,at,at FROM cutoff
 ON CONFLICT(user_id) DO UPDATE SET strikes=0,count_after=excluded.count_after,strike_reset_at=excluded.strike_reset_at`, user); err != nil {
			return nil, err
		}
		result.StrikesReset = true
	}
	if _, err = tx.ExecContext(ctx, `UPDATE refusal_penalties SET lifted_at=clock_timestamp(),lifted_by=$2,lift_note=$3 WHERE id=$1`, id, actor, note); err != nil {
		return nil, err
	}
	if err = tx.QueryRowContext(ctx, "SELECT row_to_json(d) FROM ("+refusalPenaltyDetails+") d WHERE id=$1", id).Scan(&result.Penalty); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	r.changed(ctx, user, restored)
	return result, nil
}

func (r *refusalPenaltyRepository) ResetRefusalStrikes(ctx context.Context, user int64) (time.Time, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var at time.Time
	var lockedID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, user).Scan(&lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return at, service.ErrUserNotFound
	}
	if err != nil {
		return at, err
	}
	err = tx.QueryRowContext(ctx, `WITH cutoff AS (SELECT clock_timestamp() AS at)
 INSERT INTO refusal_user_state(user_id,count_after,strike_reset_at) SELECT $1,at,at FROM cutoff
 ON CONFLICT(user_id) DO UPDATE SET strikes=0,count_after=excluded.count_after,strike_reset_at=excluded.strike_reset_at
 RETURNING count_after`, lockedID).Scan(&at)
	if err != nil {
		return at, err
	}
	return at.UTC(), tx.Commit()
}
