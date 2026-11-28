package handler

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestApplyOpsStreamErrorSnapshotUsesTerminalUpstreamClassification(t *testing.T) {
	entry := &service.OpsInsertErrorLogInput{StatusCode: 418}
	applyOpsStreamErrorSnapshot(entry, service.OpsStreamError{
		IntendedStatus: 418, UpstreamStatus: 418, AccountID: 7, UpstreamModel: "claude-opus",
		UpstreamErrors: []*service.OpsUpstreamErrorEvent{{
			AccountID: 7, UpstreamStatusCode: 429, UpstreamHTTPStatusCode: 200,
			UpstreamErrorType: "rate_limit_error", Kind: "stream_error", Message: "rate limit reached",
		}},
	})
	require.Equal(t, 418, entry.StatusCode)
	require.NotNil(t, entry.UpstreamStatusCode)
	require.Equal(t, 429, *entry.UpstreamStatusCode)
	require.Equal(t, "rate limit reached", *entry.UpstreamErrorMessage)
	require.Equal(t, int64(7), *entry.AccountID)
	require.Equal(t, "claude-opus", entry.UpstreamModel)
	require.Equal(t, "provider", entry.ErrorOwner)
	require.False(t, entry.IsBusinessLimited)
}

func TestKeyPrefix(t *testing.T) {
	if got := keyPrefix("sk-3f2a9c7e", 8); got != "sk-3f2a9" {
		t.Errorf("keyPrefix=%q want %q", got, "sk-3f2a9")
	}
	if got := keyPrefix("abc", 8); got != "abc" {
		t.Errorf("short key should be returned as-is, got %q", got)
	}
}
