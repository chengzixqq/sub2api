package repository

import (
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
	"github.com/redis/go-redis/v9"
)

var revocationFallbacks = metrics.Default.Counters("sub2api_session_revocation_fallbacks_total", "source", "redis_error", "marker_missing", "rebuilding", "dirty")

// Called inside the durable read callback, so a ready cache hit is never
// counted. Classify the same pipelined read that made this request fall back.
func recordRevocationFallback(marker *redis.StringCmd, cacheErr error) {
	state, err := marker.Result()
	source := "dirty"
	switch {
	case cacheErr != nil || err != nil && !errors.Is(err, redis.Nil):
		source = "redis_error"
	case errors.Is(err, redis.Nil):
		source = "marker_missing"
	case state != warmCacheReady:
		source = "rebuilding"
	}
	revocationFallbacks[source].Inc()
}
