package service

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// SessionRevocationStore makes access tokens stop working before they expire:
// a revoked session id (logout, a revoked refresh family) and a per-user
// "valid after" point (revoke all sessions).
type SessionRevocationStore interface {
	RevokeSession(ctx context.Context, sessionID string, userID int64, ttl time.Duration) error
	// SetUserTokensValidAfter revokes the user's tokens issued before
	// validAfter, except those of exceptSessionID ("" = none).
	SetUserTokensValidAfter(ctx context.Context, userID int64, validAfter time.Time, exceptSessionID string, ttl time.Duration) error
	// GetSessionRevocation reads both records in one round trip.
	GetSessionRevocation(ctx context.Context, sessionID string, userID int64) (SessionRevocation, error)
}

// SessionRevocation is what the revocation records say about one token.
type SessionRevocation struct {
	// Revoked means the token's session was revoked.
	Revoked bool
	// ValidAfter is the user's last revoke-all point (zero when none);
	// ExceptSessionID survived that revoke-all.
	ValidAfter      time.Time
	ExceptSessionID string
}

const revocationCheckFailLogInterval = 30 * time.Second

var lastRevocationCheckFailLog atomic.Int64

func (s *AuthService) sessionRevocation() SessionRevocationStore {
	if s.revocationStore != nil {
		return s.revocationStore
	}
	store, _ := s.refreshTokenCache.(SessionRevocationStore)
	return store
}

// revocationTTL covers existing access tokens and any refresh tokens whose
// Redis deletion could not complete.
func (s *AuthService) revocationTTL() time.Duration {
	return max(
		time.Duration(s.GetAccessTokenExpiresIn())*time.Second,
		time.Duration(s.cfg.JWT.ExpireHour)*time.Hour,
		time.Duration(s.cfg.JWT.RefreshTokenExpireDays)*24*time.Hour,
	) + time.Minute
}

func (s *AuthService) revokeSessionAccess(ctx context.Context, sessionID string, userID int64) error {
	store := s.sessionRevocation()
	if store == nil || sessionID == "" {
		return nil
	}
	if err := store.RevokeSession(ctx, sessionID, userID, s.revocationTTL()); err != nil {
		slog.Error("Failed to persist session revocation", "user_id", userID, "error", err)
		return ErrServiceUnavailable
	}
	return nil
}

func (s *AuthService) revokeUserAccessBeforeExcept(ctx context.Context, userID int64, at time.Time, exceptSessionID string) error {
	store := s.sessionRevocation()
	if store == nil {
		return nil
	}
	if err := store.SetUserTokensValidAfter(ctx, userID, at, exceptSessionID, s.revocationTTL()); err != nil {
		slog.Error("Failed to persist user token cutoff", "user_id", userID, "error", err)
		return ErrServiceUnavailable
	}
	return nil
}

// RevokeAccessToken ends the session of a still-valid access token (logout
// carrying the bearer token; covers sessions without a refresh token).
func (s *AuthService) RevokeAccessToken(ctx context.Context, tokenString string) error {
	claims, err := s.ValidateToken(tokenString)
	if err != nil || claims == nil {
		return nil
	}
	return s.revokeSessionAccess(ctx, claims.SessionID, claims.UserID)
}

// CheckAccessTokenRevocation rejects prior revocations and unavailable storage.
func (s *AuthService) CheckAccessTokenRevocation(ctx context.Context, claims *JWTClaims) error {
	if claims == nil {
		return nil
	}
	return s.checkSessionRevocation(ctx, claims.SessionID, claims.UserID, claims.issuedAt())
}

func (s *AuthService) checkRefreshTokenRevocation(ctx context.Context, data *RefreshTokenData) error {
	err := s.checkSessionRevocation(ctx, data.FamilyID, data.UserID, data.CreatedAt)
	if err == ErrTokenRevoked {
		return ErrRefreshTokenInvalid
	}
	return err
}

func (s *AuthService) checkSessionRevocation(ctx context.Context, sid string, userID int64, issuedAt time.Time) error {
	store := s.sessionRevocation()
	if store == nil {
		return nil
	}
	rev, err := store.GetSessionRevocation(ctx, sid, userID)
	if err != nil {
		logRevocationCheckFailure(err)
		return ErrServiceUnavailable
	}
	if rev.Revoked || (!rev.ValidAfter.IsZero() && issuedAt.Before(rev.ValidAfter) &&
		(rev.ExceptSessionID == "" || rev.ExceptSessionID != sid)) {
		return ErrTokenRevoked
	}
	return nil
}

// issuedAt prefers the millisecond issue time; tokens issued before it existed
// fall back to the whole-second iat.
func (c *JWTClaims) issuedAt() time.Time {
	if c.IssuedAtMs > 0 {
		return time.UnixMilli(c.IssuedAtMs)
	}
	if c.IssuedAt != nil {
		return c.IssuedAt.Time
	}
	return time.Time{}
}

func logRevocationCheckFailure(err error) {
	now := time.Now().UnixNano()
	last := lastRevocationCheckFailLog.Load()
	if now-last < int64(revocationCheckFailLogInterval) || !lastRevocationCheckFailLog.CompareAndSwap(last, now) {
		return
	}
	slog.Error("Session revocation check failed", "error", err)
}
