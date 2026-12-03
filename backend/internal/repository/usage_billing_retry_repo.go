package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type billingRetryRepository struct {
	db     *sql.DB
	client *dbent.Client
}

func NewBillingRetryQueue(db *sql.DB, client *dbent.Client) service.BillingRetryQueue {
	return &billingRetryRepository{db: db, client: client}
}

func (r *billingRetryRepository) Enqueue(ctx context.Context, e service.BillingRetryEntry) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
 INSERT INTO usage_billing_retry_queue
 (request_id,api_key_id,user_id,account_id,request_fingerprint,actual_cost,payload_version,payload,state,error_class,last_error,origin_instance,created_at,non_connection_since)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::varchar,$11,$12,$13::timestamptz,CASE WHEN $10='unavailable' THEN NULL ELSE $13::timestamptz END)
 ON CONFLICT (request_id,api_key_id) DO NOTHING`, e.RequestID, e.APIKeyID, e.UserID, e.AccountID, e.Fingerprint, e.ActualCost, e.Version, string(e.Payload), e.State, e.Class, e.LastError, e.Origin, e.CreatedAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

const billingRetryColumns = `q.id,q.request_id,q.request_fingerprint,q.api_key_id,q.user_id,q.account_id,q.actual_cost,q.payload_version,q.state,q.error_class,
 COALESCE(q.last_error,''),COALESCE(q.degraded,''),q.attempts,q.created_at,q.available_at,q.non_connection_since`

func scanBillingRetryItems(rows *sql.Rows, withPayload bool) ([]service.BillingRetryItem, error) {
	defer func() { _ = rows.Close() }()
	items := make([]service.BillingRetryItem, 0)
	for rows.Next() {
		var item service.BillingRetryItem
		dest := []any{&item.ID, &item.RequestID, &item.Fingerprint, &item.APIKeyID, &item.UserID, &item.AccountID, &item.ActualCost, &item.Version, &item.State, &item.Class, &item.LastError, &item.Degraded, &item.Attempts, &item.CreatedAt, &item.AvailableAt, &item.NonConnectionSince}
		if withPayload {
			dest = append(dest, &item.Payload)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *billingRetryRepository) Claim(ctx context.Context, owner string, limit int, lease time.Duration) ([]service.BillingRetryItem, error) {
	rows, err := r.db.QueryContext(ctx, `
 WITH ready AS (SELECT id FROM usage_billing_retry_queue WHERE state=0 AND available_at<=now()
 ORDER BY available_at,id LIMIT $1 FOR UPDATE SKIP LOCKED)
 UPDATE usage_billing_retry_queue q
 SET claimed_at=now(),claimed_by=$2,available_at=now()+$3*interval '1 millisecond',attempts=attempts+1
 FROM ready WHERE q.id=ready.id RETURNING `+billingRetryColumns+`,q.payload`, limit, owner, lease.Milliseconds())
	if err != nil {
		return nil, err
	}
	return scanBillingRetryItems(rows, true)
}

func changedBillingRetry(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *billingRetryRepository) Finish(ctx context.Context, id int64, owner string) error {
	return changedBillingRetry(r.db.ExecContext(ctx, "DELETE FROM usage_billing_retry_queue WHERE id=$1 AND claimed_by=$2 AND state=0", id, owner))
}

func (r *billingRetryRepository) Reschedule(ctx context.Context, item service.BillingRetryItem, owner string, delay time.Duration) error {
	return changedBillingRetry(r.db.ExecContext(ctx, `
 UPDATE usage_billing_retry_queue SET state=$3,error_class=$4::varchar,last_error=$5,degraded=NULLIF($6,''),
 available_at=now()+$7*interval '1 millisecond',claimed_by=NULL,claimed_at=NULL,
 non_connection_since=CASE WHEN $4 IN ('unavailable','version') THEN NULL ELSE COALESCE(non_connection_since,now()) END
 WHERE id=$1 AND claimed_by=$2 AND state=0`, item.ID, owner, item.State, item.Class, item.LastError, item.Degraded, delay.Milliseconds()))
}

func (r *billingRetryRepository) Stats(ctx context.Context) (service.BillingRetryHealth, error) {
	var h service.BillingRetryHealth
	err := r.db.QueryRowContext(ctx, `
 SELECT count(*) FILTER (WHERE state=0),COALESCE(sum(actual_cost) FILTER (WHERE state=0),0),
 COALESCE(EXTRACT(EPOCH FROM now()-min(created_at) FILTER (WHERE state=0)),0),
 count(*) FILTER (WHERE state=1),COALESCE((SELECT last_error FROM usage_billing_retry_queue WHERE state IN (0,1) ORDER BY id DESC LIMIT 1),''),
 COALESCE((SELECT error_class FROM usage_billing_retry_queue WHERE state IN (0,1) ORDER BY id DESC LIMIT 1),'')
 FROM usage_billing_retry_queue WHERE state IN (0,1)`).Scan(&h.Pending, &h.PendingUSD, &h.OldestSeconds, &h.Dead, &h.LastError, &h.LastErrorClass)
	return h, err
}

func (r *billingRetryRepository) List(ctx context.Context, state, limit, offset int) ([]service.BillingRetryItem, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+billingRetryColumns+` FROM usage_billing_retry_queue q WHERE state=$1 ORDER BY id DESC LIMIT $2 OFFSET $3`, state, limit, offset)
	if err != nil {
		return nil, err
	}
	return scanBillingRetryItems(rows, false)
}

func (r *billingRetryRepository) Resolve(ctx context.Context, id int64, retry bool, actor, note string) error {
	state := service.BillingRetryDiscarded
	if retry {
		state = service.BillingRetryPending
	} else if note == "" {
		return errors.New("discard note required")
	}
	return changedBillingRetry(r.db.ExecContext(ctx, `
 UPDATE usage_billing_retry_queue SET state=$2::smallint,resolved_at=now(),resolved_by=$3,resolution_note=$4,
 non_connection_since=NULL,available_at=now(),attempts=0,claimed_by=NULL,claimed_at=NULL
 WHERE id=$1 AND (claimed_by IS NULL OR available_at<=now()) AND (state<>2 OR $2=0)`, id, state, actor, note))
}
