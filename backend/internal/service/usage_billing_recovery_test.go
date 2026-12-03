package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestBillingRecoveryClassifier(t *testing.T) {
	cases := []struct {
		err   error
		class string
	}{
		{driver.ErrBadConn, "unavailable"}, {sql.ErrConnDone, "unavailable"},
		{io.EOF, "unavailable"}, {io.ErrUnexpectedEOF, "unavailable"}, {context.Canceled, "unavailable"},
		{context.DeadlineExceeded, "unavailable"}, {&net.OpError{Err: io.EOF}, "unavailable"},
		{ErrSubscriptionNotFound, "degrade"}, {ErrUserNotFound, "degrade"},
		{ErrUsageBillingRequestConflict, "permanent"}, {ErrUsageBillingRequestIDRequired, "permanent"},
		{errors.New("unknown"), "unknown"},
	}
	for code, want := range map[string]string{"40001": "inline", "40P01": "inline", "55P03": "inline", "57014": "inline", "08006": "unavailable", "57P01": "unavailable", "57P02": "unavailable", "57P03": "unavailable", "53300": "unavailable", "22001": "permanent", "23505": "permanent", "42P01": "unknown"} {
		require.Equal(t, want, billingErrorClass(fmt.Errorf("wrapped: %w", &pq.Error{Code: pq.ErrorCode(code)})))
	}
	for _, tc := range cases {
		require.Equal(t, tc.class, billingErrorClass(fmt.Errorf("wrapped: %w", tc.err)))
	}
}

func TestBillingRecoveryPayload(t *testing.T) {
	const secret = "sensitive-fixture-value"
	row := UsageLog{Model: "model", ActualCost: 1.25, CreatedAt: time.Now().UTC(), User: &User{PasswordHash: secret}, APIKey: &APIKey{Key: secret}, Account: &Account{Credentials: map[string]any{"token": secret}}, Group: &Group{Name: secret}, Subscription: &UserSubscription{User: &User{PasswordHash: secret}}}
	p := postUsageBillingParams{billingCommand: &UsageBillingCommand{RequestID: "id", BalanceCost: 1.250000005}, Cost: &CostBreakdown{ActualCost: 1.25, TotalCost: 2}, APIKey: row.APIKey}
	p.billingCommand.Normalize()
	payload := newRetryPayload(&row, &p, "worker", errors.New(secret))
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret)
	var decoded BillingRetryPayload
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, payload, decoded)
	require.Equal(t, *p.billingCommand, decoded.Command)
	require.Equal(t, secret, row.APIKey.Key)
	require.True(t, degradeBillingCommand(&decoded.Command, ErrUserNotFound))
	decoded.Command.Normalize()
	require.Equal(t, p.billingCommand.RequestFingerprint, decoded.Command.RequestFingerprint)
	require.Zero(t, decoded.Command.BalanceCost)
}
