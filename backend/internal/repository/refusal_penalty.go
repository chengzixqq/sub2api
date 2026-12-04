package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type refusalPenaltyRepository struct {
	db               *sql.DB
	cache            *refusalBlockCache
	auth             service.APIKeyAuthCacheInvalidator
	recoveryFailures atomic.Uint64
}

func newRefusalPenaltyRepository(db *sql.DB) *refusalPenaltyRepository {
	return &refusalPenaltyRepository{db: db}
}

// Observe serializes decisions for each user across all application instances.
func (r *refusalPenaltyRepository) Observe(ctx context.Context, event service.RefusalEventInput, cfg service.RefusalPenaltyConfig) error {
	// Previously saved settings can exceed the current exempt ID limits.
	readValidation := cfg
	readValidation.ExemptUserIDs = nil
	if err := readValidation.Validate(); err != nil {
		return err
	}
	if event.UserID <= 0 || event.APIKeyID <= 0 || event.RequestID == "" {
		return errors.New("invalid refusal event identity")
	}
	event.NormalizeMetadata()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var role, status string
	if err = tx.QueryRowContext(ctx, `SELECT role, status FROM users WHERE id=$1 FOR UPDATE`, event.UserID).Scan(&role, &status); err != nil {
		return err
	}
	var eventID int64
	var now time.Time
	err = tx.QueryRowContext(ctx, `INSERT INTO refusal_events
		(created_at,user_id, api_key_id, group_id, channel_id, platform, account_id, model, request_id, category, explanation, inbound_endpoint, client_ip, user_agent)
		VALUES (clock_timestamp(),$1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,''),$11,$12,$13)
		ON CONFLICT (request_id, api_key_id) DO NOTHING RETURNING id,created_at`,
		event.UserID, event.APIKeyID, event.GroupID, event.ChannelID, event.Platform, event.AccountID, event.Model,
		event.RequestID, event.Category, event.Explanation, event.InboundEndpoint, event.ClientIP, event.UserAgent).Scan(&eventID, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO refusal_user_state (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, event.UserID); err != nil {
		return err
	}
	var strikes int
	var countAfter sql.NullTime
	if err = tx.QueryRowContext(ctx, `SELECT count_after FROM refusal_user_state WHERE user_id=$1 FOR UPDATE`, event.UserID).Scan(&countAfter); err != nil {
		return err
	}
	reason := ""
	switch {
	case !cfg.Enabled:
		reason = "feature_disabled"
	case !cfg.GroupEnabled(event.GroupID):
		reason = "group_not_enabled"
	case !cfg.CategoryEnabled(event.Category):
		reason = "category_disabled"
	case role == service.RoleAdmin:
		reason = "admin"
	case slices.Contains(cfg.ExemptUserIDs, event.UserID):
		reason = "exempt"
	default:
		var active bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS (
            SELECT 1 FROM refusal_penalties WHERE user_id=$1 AND (
                starts_at >= $2::timestamptz OR (
                    lifted_at IS NULL AND overridden_at IS NULL AND ends_at>clock_timestamp()
                    AND (scope_type='all'
                        OR (scope_type='group' AND scope_id=$3)
                        OR (scope_type='channel' AND scope_id=$4)
                        OR (scope_type='platform' AND scope_platform=$5))
                )
            ))`, event.UserID, nullableRequestStart(event.RequestStarted), event.GroupID, event.ChannelID, event.Platform).Scan(&active); err != nil {
			return err
		}
		if active || status != service.StatusActive {
			reason = "penalty_active"
		}
	}
	if reason != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE refusal_events SET not_counted_reason=$2 WHERE id=$1`, eventID, reason); err != nil {
			return err
		}
		return tx.Commit()
	}
	since := now.Add(-time.Duration(cfg.CountWindowHours) * time.Hour)
	if countAfter.Valid && countAfter.Time.After(since) {
		since = countAfter.Time
	}
	var oldest sql.NullTime
	if err = tx.QueryRowContext(ctx, `SELECT count(*), min(created_at) FROM refusal_events WHERE user_id=$1 AND counted AND created_at>$2`, event.UserID, since).Scan(&strikes, &oldest); err != nil {
		return err
	}
	strikes++
	resetAt := now.Add(time.Duration(cfg.CountWindowHours) * time.Hour)
	if oldest.Valid {
		resetAt = oldest.Time.Add(time.Duration(cfg.CountWindowHours) * time.Hour)
	}
	kind, duration := cfg.ActionForStrike(strikes)
	if kind == "disable" {
		event.ScopeType = "all"
		event.ScopeID = nil
	}
	var penaltyID int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO refusal_penalties (user_id, kind, scope_type, scope_id, scope_platform, strike_no, starts_at, ends_at, trigger_event_id)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8,$9) RETURNING id`, event.UserID, kind, event.ScopeType, event.ScopeID, event.Platform, strikes, now, now.Add(duration), eventID).Scan(&penaltyID); err != nil {
		return fmt.Errorf("create refusal penalty: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE refusal_events SET counted=TRUE, strike_no=$2, action=$3, penalty_id=$4 WHERE id=$1`, eventID, strikes, kind, penaltyID); err != nil {
		return err
	}
	if kind == "disable" {
		if _, err = tx.ExecContext(ctx, `UPDATE users SET status='disabled', updated_at=NOW() WHERE id=$1`, event.UserID); err != nil {
			return err
		}
		if err = revokeMCPGrants(ctx, tx, event.UserID, false, now); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE refusal_user_state SET strikes=$2, strike_reset_at=$3, disabled_by_penalty_id=$4 WHERE user_id=$1`, event.UserID, strikes, resetAt, nullableDisable(kind, penaltyID)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.changed(ctx, event.UserID, kind == "disable")
	return nil
}

func nullableRequestStart(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func nullableDisable(kind string, id int64) any {
	if kind == "disable" {
		return id
	}
	return nil
}
