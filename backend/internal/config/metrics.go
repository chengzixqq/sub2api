package config

import (
	"errors"
	"strings"

	"github.com/spf13/viper"
)

// MetricsConfig controls the standalone Prometheus scrape endpoint.
type MetricsConfig struct {
	Enabled     bool   `mapstructure:"enabled" yaml:"enabled"`
	BearerToken string `mapstructure:"bearer_token" yaml:"bearer_token" json:"-"`
}

func setMetricsDefaults() {
	viper.SetDefault("metrics.enabled", false)
	viper.SetDefault("metrics.bearer_token", "")
}

func (c MetricsConfig) Validate() error {
	if c.Enabled && (c.BearerToken == "" || strings.IndexFunc(c.BearerToken, func(r rune) bool { return r < '!' || r > '~' }) >= 0) {
		return errors.New("metrics.bearer_token must contain a nonempty printable token without whitespace when metrics.enabled is true")
	}
	return nil
}
