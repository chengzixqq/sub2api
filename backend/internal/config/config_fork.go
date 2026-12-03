package config

import (
	"fmt"
	"time"

	"github.com/spf13/viper"
)

// PushTargetsConfig is the outbound policy for admin-registered Bark / ntfy / webhook push targets. It is kept
// apart from url_allowlist, whose permissive defaults suit upstream accounts: push URLs are chosen per admin and
// receive every subscribed event, so loopback / private / link-local hosts and plain http stay refused unless the
// operator opts in (for example a LAN ntfy server).
type PushTargetsConfig struct {
	AllowPrivateHosts bool `mapstructure:"allow_private_hosts"`
	AllowInsecureHTTP bool `mapstructure:"allow_insecure_http"`
}

// GatewayUpstreamHealthConfig controls the optional shared HTTP health
// quarantine. The state is keyed by account, upstream host, proxy and
// transport profile so one unhealthy route does not evict a global pool.
type GatewayUpstreamHealthConfig struct {
	Enabled          bool `mapstructure:"enabled"`
	FailureThreshold int  `mapstructure:"failure_threshold"`
	WindowSeconds    int  `mapstructure:"window_seconds"`
	TTLSeconds       int  `mapstructure:"ttl_seconds"`
}

func setForkDefaults() {
	setShutdownDefaults()
	setMetricsDefaults()
	viper.SetDefault("security.push_targets.allow_private_hosts", false)
	viper.SetDefault("security.push_targets.allow_insecure_http", false)
	// A shorter access token lifetime limits the window during a Redis outage.
	viper.SetDefault("jwt.access_token_expire_minutes", 60)
	viper.SetDefault("jwt.refresh_reuse_grace_seconds", 30)
	viper.SetDefault("gateway.upstream_health.enabled", false)
	viper.SetDefault("gateway.upstream_health.failure_threshold", 3)
	viper.SetDefault("gateway.upstream_health.window_seconds", 60)
	viper.SetDefault("gateway.upstream_health.ttl_seconds", 30)
	viper.SetDefault("gateway.upstream_drain_timeout_seconds", 180)
	viper.SetDefault("gateway.image_upstream_drain_timeout_seconds", 900)
}

func (c *Config) validateForkServer() error {
	if err := c.Metrics.Validate(); err != nil {
		return err
	}
	if err := c.Server.Shutdown.Validate(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateForkDrainTimeouts() error {
	// Keep the seconds-to-duration conversion representable, including on 64-bit hosts.
	const maxDrainTimeoutSeconds = int64((1<<63 - 1) / time.Second)
	for key, seconds := range map[string]int{
		"gateway.upstream_drain_timeout_seconds":       c.Gateway.UpstreamDrainTimeoutSeconds,
		"gateway.image_upstream_drain_timeout_seconds": c.Gateway.ImageUpstreamDrainTimeoutSeconds,
	} {
		if seconds < 0 || int64(seconds) > maxDrainTimeoutSeconds {
			return fmt.Errorf("%s must be non-negative and fit in a time.Duration", key)
		}
	}
	return nil
}

func (c *Config) validateForkUpstreamHealth() error {
	if c.Gateway.UpstreamHealth.FailureThreshold < 0 {
		return fmt.Errorf("gateway.upstream_health.failure_threshold must be non-negative")
	}
	if c.Gateway.UpstreamHealth.WindowSeconds < 0 {
		return fmt.Errorf("gateway.upstream_health.window_seconds must be non-negative")
	}
	if c.Gateway.UpstreamHealth.TTLSeconds < 0 {
		return fmt.Errorf("gateway.upstream_health.ttl_seconds must be non-negative")
	}
	return nil
}
