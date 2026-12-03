package config

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// Pin the public defaults before moving their registration out of config.go.
func TestForkConfigDefaultsSnapshot(t *testing.T) {
	resetViperWithJWTSecret(t)
	setDefaults()
	for key, want := range map[string]any{
		"metrics.enabled":                              false,
		"metrics.bearer_token":                         "",
		"server.shutdown.timeout_seconds":              120,
		"server.shutdown.ws_grace_seconds":             30,
		"server.shutdown.readiness_delay_seconds":      0,
		"server.shutdown.cleanup_timeout_seconds":      30,
		"security.push_targets.allow_private_hosts":    false,
		"security.push_targets.allow_insecure_http":    false,
		"jwt.access_token_expire_minutes":              60,
		"jwt.refresh_reuse_grace_seconds":              30,
		"gateway.upstream_health.enabled":              false,
		"gateway.upstream_health.failure_threshold":    3,
		"gateway.upstream_health.window_seconds":       60,
		"gateway.upstream_health.ttl_seconds":          30,
		"gateway.upstream_drain_timeout_seconds":       180,
		"gateway.image_upstream_drain_timeout_seconds": 900,
	} {
		require.Equal(t, want, viper.Get(key), key)
	}
}
