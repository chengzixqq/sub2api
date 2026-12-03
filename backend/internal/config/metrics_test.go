//go:build unit

package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricsConfigDefaultsAndTokenValidation(t *testing.T) {
	resetViperWithJWTSecret(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.False(t, cfg.Metrics.Enabled)
	require.Empty(t, cfg.Metrics.BearerToken)
	cfg.Metrics.Enabled = true
	for _, invalid := range []string{"", "  ", "token\n", "two tokens"} {
		cfg.Metrics.BearerToken = invalid
		require.ErrorContains(t, cfg.Validate(), "metrics.bearer_token")
	}
	cfg.Metrics.BearerToken = "fixture"
	require.NoError(t, cfg.Validate())
}
