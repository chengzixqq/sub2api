package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Refusal restriction markers distinguish temporary policy restrictions from invalid credentials.
const (
	RefusalRestrictionHeader          = "X-Sub2API-Restriction"
	RefusalRestrictionActive          = "refusal_penalty"
	RefusalRestrictionDisabled        = "refusal_penalty_disabled"
	RefusalPenaltyActiveCode          = "refusal_penalty_active"
	RefusalPenaltyDisabledCode        = "refusal_penalty_disabled"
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

func refusalRestrictionCooldown(headers http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(seconds) && seconds > 0 {
		return time.Duration(math.Min(seconds, refusalRestrictionMaxCooldown.Seconds()) * float64(time.Second))
	}
	if until, err := http.ParseTime(raw); err == nil && until.After(now) {
		return min(until.Sub(now), refusalRestrictionMaxCooldown)
	}
	return refusalRestrictionDefaultCooldown
}

func (s *RateLimitService) handleUpstreamRefusalRestriction(ctx context.Context, account *Account, status int, headers http.Header, body []byte) bool {
	if !isUpstreamRefusalRestriction(status, headers, body) {
		return false
	}
	now := time.Now()
	until := now.Add(refusalRestrictionCooldown(headers, now))
	const reason = "upstream refusal penalty"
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
	until, err := repo.RefusalDisableUntil(ctx, user.ID)
	if err != nil {
		slog.Warn("refusal_disable_lookup_failed", "user_id", user.ID, "error", err)
		return time.Time{}
	}
	return until
}
