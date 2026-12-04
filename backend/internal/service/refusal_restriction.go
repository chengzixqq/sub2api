package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Refusal restriction markers distinguish temporary policy restrictions from invalid credentials.
const (
	RefusalRestrictionHeader   = "X-Sub2API-Restriction"
	RefusalRestrictionActive   = "refusal_penalty"
	RefusalRestrictionDisabled = "refusal_penalty_disabled"
	RefusalPenaltyActiveCode   = "refusal_penalty_active"
	RefusalPenaltyDisabledCode = "refusal_penalty_disabled"
	refusalRestrictionReason   = "upstream refusal penalty"
	// Cached disable ownership can lag an administrator lifting a ban by at most 30 seconds.
	refusalDisableCacheTTL            = 30 * time.Second
	refusalRestrictionDefaultCooldown = 5 * time.Minute
	refusalRestrictionMaxCooldown     = 24 * time.Hour
)

func isUpstreamRefusalRestriction(status int, headers http.Header, body []byte) bool {
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return false
	}
	switch headers.Get(RefusalRestrictionHeader) {
	case RefusalRestrictionActive, RefusalRestrictionDisabled:
		return true
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	return envelope.Error.Code == RefusalPenaltyActiveCode || envelope.Error.Code == RefusalPenaltyDisabledCode
}

var refusalRetryAfterDecimal = regexp.MustCompile(`^(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

func refusalRestrictionCooldown(headers http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if refusalRetryAfterDecimal.MatchString(raw) {
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
			return time.Duration(math.Max(1, math.Min(seconds, refusalRestrictionMaxCooldown.Seconds())) * float64(time.Second))
		}
	}
	if until, err := http.ParseTime(raw); err == nil && until.After(now) {
		return max(time.Second, min(until.Sub(now), refusalRestrictionMaxCooldown))
	}
	return refusalRestrictionDefaultCooldown
}

func (s *RateLimitService) handleUpstreamRefusalRestriction(ctx context.Context, account *Account, status int, headers http.Header, body []byte) bool {
	if !isUpstreamRefusalRestriction(status, headers, body) {
		return false
	}
	now := time.Now()
	until := now.Add(refusalRestrictionCooldown(headers, now))
	const reason = refusalRestrictionReason
	state := &TempUnschedState{
		UntilUnix:       until.Unix(),
		TriggeredAtUnix: now.Unix(),
		StatusCode:      status,
		RuleIndex:       -1,
		ErrorMessage:    reason,
		Scope:           TempUnschedScopeAccount,
	}
	encoded, _ := json.Marshal(state)
	s.notifyAccountSchedulingBlocked(account, until, reason)
	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, string(encoded)); err != nil {
		slog.Warn("upstream_refusal_penalty_persist_failed", "account_id", account.ID, "reason", reason, "error", err)
	}
	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.SetTempUnsched(ctx, account.ID, state); err != nil {
			slog.Warn("upstream_refusal_penalty_cache_failed", "account_id", account.ID, "reason", reason, "error", err)
		}
	}
	slog.Warn("account_temp_unschedulable", "account_id", account.ID, "status_code", status, "until", until, "reason", reason)
	return true
}

func (s *AccountTestService) handleAccountTestRefusalRestriction(ctx context.Context, account *Account, resp *http.Response, body []byte) bool {
	if !isUpstreamRefusalRestriction(resp.StatusCode, resp.Header, body) {
		return false
	}
	if account == nil || s.accountRepo == nil {
		return true
	}
	limits := &RateLimitService{accountRepo: s.accountRepo}
	if s.openaiGatewayService != nil && s.openaiGatewayService.rateLimitService != nil {
		limits = s.openaiGatewayService.rateLimitService
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	return limits.handleUpstreamRefusalRestriction(stateCtx, account, resp.StatusCode, resp.Header, body)
}

// refusalDisableLookupTimeout bounds the shared lookup that no longer follows request cancellation.
const refusalDisableLookupTimeout = 3 * time.Second

// RefusalDisableRepository reads the active penalty that owns a user's disabled state.
type RefusalDisableRepository interface {
	RefusalDisableUntil(context.Context, int64) (time.Time, error)
}

// RefusalDisableUntil is called only when authentication already rejected a disabled user.
func (s *APIKeyService) RefusalDisableUntil(ctx context.Context, user *User) time.Time {
	if user == nil || user.Status != StatusDisabled {
		return time.Time{}
	}
	repo, ok := s.userRepo.(RefusalDisableRepository)
	if !ok {
		return time.Time{}
	}
	key := strconv.FormatInt(user.ID, 10)
	if s.refusalDisableCache != nil {
		if cached, found := s.refusalDisableCache.Get(key); found {
			until, _ := cached.(time.Time)
			return until
		}
	}
	value, err, _ := s.refusalDisableGroup.Do(key, func() (any, error) {
		// A concurrent lookup may have filled the cache while this caller waited.
		if s.refusalDisableCache != nil {
			if cached, found := s.refusalDisableCache.Get(key); found {
				return cached, nil
			}
		}
		// The lookup is shared by every waiting request, so it must not inherit the
		// first caller's cancellation: a client that disconnects early would
		// otherwise hand the others an unmarked 401.
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalDisableLookupTimeout)
		defer cancel()
		until, err := repo.RefusalDisableUntil(lookupCtx, user.ID)
		if err == nil && s.refusalDisableCache != nil {
			// Reclaim expired entries without adding a service-lifetime goroutine.
			s.refusalDisableCache.DeleteExpired()
			s.refusalDisableCache.SetDefault(key, until)
		}
		return until, err
	})
	if err != nil {
		slog.Warn("refusal_disable_lookup_failed", "user_id", user.ID, "error", err)
		return time.Time{}
	}
	until, _ := value.(time.Time)
	return until
}

func (s *GeminiMessagesCompatService) refusalRestrictionFailoverError(ctx context.Context, account *Account, resp *http.Response, body []byte) *UpstreamFailoverError {
	if !isUpstreamRefusalRestriction(resp.StatusCode, resp.Header, body) {
		return nil
	}
	if s.rateLimitService != nil {
		s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body)
	}
	return &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseHeaders: resp.Header.Clone(), ResponseBody: body}
}
