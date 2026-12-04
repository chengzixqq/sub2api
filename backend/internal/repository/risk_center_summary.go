package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The cutoff for a manual reset or an expired disable always takes
// precedence over older events still inside the sliding window.
const currentStrikePredicate = `e.counted AND e.created_at > GREATEST(
 NOW() - $2 * interval '1 minute', COALESCE(s.count_after,'-infinity'::timestamptz))`

func (r *refusalPenaltyRepository) RefusalOverview(ctx context.Context, period string, window int) (json.RawMessage, error) {
	tx, err := riskReadTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hours, bucket := 24, "hour"
	if period == "7d" {
		hours, bucket = 168, "day"
	}
	var data json.RawMessage
	err = tx.QueryRowContext(ctx, `
 WITH refusal_penalty_details AS (`+refusalPenaltyDetails+`), recent AS (
  SELECT user_id,category,counted,date_trunc($3,created_at) AS bucket
  FROM refusal_events WHERE created_at>=NOW()-$1 * interval '1 hour'
 ), totals AS (SELECT category,count(*) AS count FROM recent GROUP BY category),
 buckets AS (SELECT bucket,category,count(*) n FROM recent GROUP BY bucket,category),
 trend AS (
  SELECT t.bucket_start, COALESCE(jsonb_object_agg(b.category,b.n) FILTER(WHERE b.category IS NOT NULL),'{}') AS by_category
  FROM generate_series(date_trunc($3,NOW()-$1 * interval '1 hour'),date_trunc($3,NOW()),('1 '||$3)::interval) t(bucket_start)
  LEFT JOIN buckets b ON b.bucket=t.bucket_start GROUP BY t.bucket_start
 ), top_counts AS (SELECT user_id,count(*) refusals FROM recent GROUP BY user_id ORDER BY refusals DESC,user_id LIMIT 10),
 top_users AS (
  SELECT t.user_id,COALESCE(u.email,'') email,COALESCE(u.username,'') username,t.refusals,
   (SELECT count(*) FROM refusal_events e WHERE e.user_id=t.user_id AND `+currentStrikePredicate+`) current_strikes,
   (SELECT row_to_json(b) FROM (SELECT id,kind,scope_type,scope_id,scope_name,ends_at FROM refusal_penalty_details
     WHERE user_id=t.user_id AND status='active' ORDER BY ends_at DESC LIMIT 1) b) active_penalty
  FROM top_counts t LEFT JOIN users u ON u.id=t.user_id LEFT JOIN refusal_user_state s ON s.user_id=t.user_id
 )
 SELECT json_build_object(
 'range',$4::text,'active_blocks',count(DISTINCT user_id) FILTER(WHERE kind='block'),
 'active_disables',count(DISTINCT user_id) FILTER(WHERE kind='disable'),
 'refusals_total',(SELECT count(*) FROM recent),'counted_total',(SELECT count(*) FROM recent WHERE counted),
 'by_category',(SELECT COALESCE(json_agg(t ORDER BY category),'[]') FROM totals t),
 'trend',(SELECT json_agg(t ORDER BY bucket_start) FROM trend t),
 'top_users',(SELECT COALESCE(json_agg(t ORDER BY refusals DESC,user_id),'[]') FROM top_users t))
 FROM refusal_penalties WHERE ends_at>NOW() AND lifted_at IS NULL AND overridden_at IS NULL`, hours, window, bucket, period).Scan(&data)
	return data, err
}

func (r *refusalPenaltyRepository) RefusalProfile(ctx context.Context, user int64, cfg service.RefusalPenaltyConfig) (json.RawMessage, error) {
	tx, err := riskReadTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	policy := cfg.PolicyForUser(user)
	var strikes int
	var reset *time.Time
	err = tx.QueryRowContext(ctx, `SELECT count(e.id),COALESCE(min(e.created_at)+$2 * interval '1 minute',s.count_after)
 FROM users u LEFT JOIN refusal_user_state s ON s.user_id=u.id
 LEFT JOIN refusal_events e ON e.user_id=u.id AND `+currentStrikePredicate+`
 WHERE u.id=$1 AND u.deleted_at IS NULL GROUP BY u.id,s.count_after`, user, policy.CountWindowMinutes).Scan(&strikes, &reset)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	kind, duration := policy.ActionForStrike(strikes + 1)
	durationMinutes := int(duration / time.Minute)
	var hours *int
	if kind == "disable" {
		n := (durationMinutes + 59) / 60
		hours = &n
	}
	policyJSON, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	// Older databases can lack the optional moderation log source. Preserve
	// the profile shape and still surface errors reading an installed source.
	var hasModeration bool
	if err = tx.QueryRowContext(ctx, "SELECT to_regclass('content_moderation_logs') IS NOT NULL").Scan(&hasModeration); err != nil {
		return nil, err
	}
	moderationRows := "SELECT id,created_at,flagged,auto_banned,highest_category,action FROM content_moderation_logs WHERE user_id=$1"
	if !hasModeration {
		moderationRows = "SELECT NULL::bigint AS id,NULL::timestamptz AS created_at,false AS flagged,false AS auto_banned,NULL::text AS highest_category,NULL::text AS action WHERE false"
	}
	var data json.RawMessage
	err = tx.QueryRowContext(ctx, `
 WITH moderation AS NOT MATERIALIZED (`+moderationRows+`), refusal_penalty_details AS (`+refusalPenaltyDetails+`), refusal_event_details AS (`+refusalEventDetails+`), profile AS (SELECT id,email,username,status,role FROM users WHERE id=$1),
 history AS (SELECT * FROM refusal_penalty_details WHERE user_id=$1 ORDER BY id DESC LIMIT 50),
 active AS (SELECT * FROM refusal_penalty_details WHERE user_id=$1 AND status='active'),
 events AS (SELECT * FROM refusal_event_details WHERE user_id=$1 ORDER BY id DESC LIMIT 50),
 flagged AS (SELECT id,created_at,highest_category AS category,action FROM moderation WHERE flagged ORDER BY id DESC LIMIT 50)
 SELECT json_build_object(
 'user',row_to_json(u),'current_strikes',$2::int,'window_minutes',$3::int,'window_hours',CEIL($3::numeric/60)::int,'policy',$8::json,'strike_reset_at',$4::timestamptz,
 'next_action',json_build_object('kind',$5::text,'duration_minutes',$6::int,'hours',$7::int),
 'active_penalties',(SELECT coalesce(json_agg(a ORDER BY id DESC),'[]') FROM active a),
 'recent_events',(SELECT coalesce(json_agg(e ORDER BY id DESC),'[]') FROM events e),
 'penalty_history',(SELECT coalesce(json_agg(h ORDER BY id DESC),'[]') FROM history h),
 'content_moderation',json_build_object(
  'flagged_count_window',(SELECT count(*) FROM moderation WHERE flagged AND created_at>=NOW()-$3*interval '1 minute'),
  'auto_banned',u.status='disabled' AND EXISTS (SELECT 1 FROM moderation WHERE auto_banned)
   AND NOT EXISTS (SELECT 1 FROM refusal_user_state WHERE user_id=$1 AND disabled_by_penalty_id IS NOT NULL),
  'recent_flagged',(SELECT coalesce(json_agg(f ORDER BY id DESC),'[]') FROM flagged f))) FROM profile u`, user, strikes, policy.CountWindowMinutes, reset, kind, durationMinutes, hours, string(policyJSON)).Scan(&data)
	return data, err
}
