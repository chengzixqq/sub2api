package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lib/pq"
)

var (
	ErrUsageBillingDeferred = errors.New("usage billing deferred")
	ErrUsageBillingArchived = errors.New("usage billing dedup exists but usage log is unavailable")
	activeBillingRetry      atomic.Pointer[UsageBillingRetryWorker]
)

// ActiveUsageBillingRetry returns the process-local recovery hook installed at startup.
func ActiveUsageBillingRetry() *UsageBillingRetryWorker { return activeBillingRetry.Load() }

func billingErrorClass(err error) string {
	var pg *pq.Error
	var network net.Error
	switch {
	case errors.Is(err, ErrUsageBillingRequestConflict), errors.Is(err, ErrUsageBillingRequestIDRequired):
		return "permanent"
	case errors.Is(err, ErrSubscriptionNotFound), errors.Is(err, ErrUserNotFound):
		return "degrade"
	case errors.As(err, &pg):
		switch pg.Code {
		case "40001", "40P01", "55P03", "57014":
			return "inline"
		case "57P01", "57P02", "57P03":
			return "unavailable"
		}
		if len(pg.Code) != 5 {
			return "unknown"
		}
		switch pg.Code.Class() {
		case "08", "53":
			return "unavailable"
		case "22", "23":
			return "permanent"
		}
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &network):
		return "unavailable"
	}
	return "unknown"
}

// Driver messages (including PostgreSQL details) can echo bound values or credentials.
// Persist only known sentinel messages, SQLSTATE or an error type.
func safeBillingError(err error) string {
	for _, known := range []error{errBillingRetryPanic, ErrUsageBillingRequestConflict, ErrUsageBillingRequestIDRequired, ErrSubscriptionNotFound, ErrUserNotFound, context.DeadlineExceeded, context.Canceled, driver.ErrBadConn, sql.ErrConnDone, io.ErrUnexpectedEOF, io.EOF} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	var pg *pq.Error
	if errors.As(err, &pg) && len(pg.Code) == 5 {
		return "SQLSTATE " + string(pg.Code)
	}
	message := fmt.Sprintf("%s (%T)", billingErrorClass(err), err)
	return strings.ToValidUTF8(message[:min(len(message), 512)], "")
}

type BillingRetryPost struct {
	UserID       int64   `json:"user_id"`
	APIKeyID     int64   `json:"api_key_id"`
	AccountID    int64   `json:"account_id"`
	GroupID      *int64  `json:"group_id,omitempty"`
	Platform     string  `json:"platform"`
	Subscription bool    `json:"is_subscription_bill"`
	Simple       bool    `json:"simple_mode"`
	ActualCost   float64 `json:"actual_cost"`
	TotalCost    float64 `json:"total_cost"`
}
type BillingRetryOrigin struct {
	Instance string `json:"instance"`
	Class    string `json:"error_class"`
	Message  string `json:"message"`
}
type BillingRetryPayload struct {
	Command UsageBillingCommand `json:"command"`
	Log     UsageLog            `json:"usage_log"`
	Post    BillingRetryPost    `json:"post"`
	Origin  BillingRetryOrigin  `json:"origin"`
}

func newRetryPayload(row *UsageLog, p *postUsageBillingParams, instance string, err error) BillingRetryPayload {
	logCopy := *row
	logCopy.User, logCopy.APIKey, logCopy.Account, logCopy.Group, logCopy.Subscription = nil, nil, nil, nil, nil
	cmd := *p.billingCommand
	return BillingRetryPayload{
		Command: cmd, Log: logCopy,
		Origin: BillingRetryOrigin{Instance: instance, Class: billingErrorClass(err), Message: safeBillingError(err)},
		Post: BillingRetryPost{
			UserID: cmd.UserID, APIKeyID: cmd.APIKeyID, AccountID: cmd.AccountID, GroupID: p.APIKey.GroupID,
			Platform: p.Platform, Subscription: p.IsSubscriptionBill, Simple: p.SimpleModeKeyRateLimitOnly,
			ActualCost: p.Cost.ActualCost, TotalCost: p.Cost.TotalCost,
		},
	}
}

func degradeBillingCommand(cmd *UsageBillingCommand, err error) bool {
	switch {
	case errors.Is(err, ErrSubscriptionNotFound) && cmd.SubscriptionCost > 0:
		cmd.SubscriptionCost = 0
	case errors.Is(err, ErrUserNotFound) && cmd.BalanceCost > 0:
		cmd.BalanceCost = 0
	default:
		return false
	}
	return true
}

func recoverFailedUsageBilling(ctx context.Context, row *UsageLog, p *postUsageBillingParams, deps *billingDeps, w *UsageBillingRetryWorker, err error, class string) error {
	if p.RequireUsageLogPersistence && p.ProbeCoalesced {
		return err
	}
	origin := err
	if w.raw != nil && class == "inline" {
		err = w.retryInline(ctx, row, p, deps, origin)
		if err == nil {
			retrySuccess["inline"].Inc()
			return nil
		}
		class = billingErrorClass(err)
	}

	payload := newRetryPayload(row, p, w.instance, origin)
	inserted, e := w.enqueue(payload, err)
	if e != nil {
		return fmt.Errorf("retain failed billing: %w", e)
	}
	if inserted && class != "permanent" && p.billingCommand.BalanceCost > 0 && deps.billingCacheService != nil {
		holdCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if e := deps.billingCacheService.DeductBalanceCache(holdCtx, p.billingCommand.UserID, p.billingCommand.BalanceCost); e != nil {
			slog.Warn("billing retry cache hold failed", "error", safeBillingError(e))
		}
	}
	return fmt.Errorf("%w: %s", ErrUsageBillingDeferred, safeBillingError(err))
}

// A billing lane detaches the caller deadline and can wait behind other requests.
// Run these bounded atomic retries on the same underlying repository.
func (w *UsageBillingRetryWorker) retryInline(ctx context.Context, row *UsageLog, p *postUsageBillingParams, deps *billingDeps, origin error) error {
	retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	var err error
	for _, delay := range []time.Duration{100 * time.Millisecond, 400 * time.Millisecond} {
		select {
		case <-retryCtx.Done():
			return retryCtx.Err()
		case <-time.After(delay + time.Duration(rand.Int64N(int64(50*time.Millisecond)))):
		}
		var result *UsageBillingApplyResult
		result, err = w.raw.ApplyWithUsageLog(retryCtx, p.billingCommand, row)
		if err != nil {
			if billingErrorClass(err) == "inline" {
				continue
			}
			return err
		}
		if result == nil || !result.UsageLogPersisted {
			return errors.New("atomic billing did not persist usage")
		}
		postCtx, done := detachedBillingContext(ctx)
		defer done()
		if !result.Applied {
			payload := newRetryPayload(row, p, w.instance, origin)
			return w.finalizeDelayed(postCtx, &payload)
		}
		if result.APIKeyQuotaExhausted {
			if invalidator, ok := p.APIKeyService.(apiKeyAuthCacheInvalidator); ok && p.APIKey.Key != "" {
				invalidator.InvalidateAuthCacheByKey(postCtx, p.APIKey.Key)
			}
		}
		finalizePostUsageBilling(postCtx, p, deps, result)
		return nil
	}
	return err
}
