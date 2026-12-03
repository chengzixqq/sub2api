package config

import (
	"fmt"

	"github.com/spf13/viper"
)

// ShutdownConfig bounds the graceful shutdown window. Values are seconds.
type ShutdownConfig struct {
	TimeoutSeconds        int `mapstructure:"timeout_seconds"`
	WSGraceSeconds        int `mapstructure:"ws_grace_seconds"`
	ReadinessDelaySeconds int `mapstructure:"readiness_delay_seconds"`
	CleanupTimeoutSeconds int `mapstructure:"cleanup_timeout_seconds"`
}

func setShutdownDefaults() {
	viper.SetDefault("server.shutdown.timeout_seconds", 120)
	viper.SetDefault("server.shutdown.ws_grace_seconds", 30)
	viper.SetDefault("server.shutdown.readiness_delay_seconds", 0)
	viper.SetDefault("server.shutdown.cleanup_timeout_seconds", 30)
}

func (c ShutdownConfig) Validate() error {
	if c.TimeoutSeconds < 1 || c.TimeoutSeconds > 3600 {
		return fmt.Errorf("server.shutdown.timeout_seconds must be between 1 and 3600 seconds")
	}
	if c.WSGraceSeconds < 0 || c.WSGraceSeconds >= c.TimeoutSeconds {
		return fmt.Errorf("server.shutdown.ws_grace_seconds must be non-negative and less than timeout_seconds")
	}
	if c.ReadinessDelaySeconds < 0 || c.ReadinessDelaySeconds >= c.TimeoutSeconds {
		return fmt.Errorf("server.shutdown.readiness_delay_seconds must be non-negative and less than timeout_seconds")
	}
	if c.CleanupTimeoutSeconds < 1 || c.CleanupTimeoutSeconds > c.TimeoutSeconds {
		return fmt.Errorf("server.shutdown.cleanup_timeout_seconds must be between 1 and timeout_seconds")
	}
	return nil
}
