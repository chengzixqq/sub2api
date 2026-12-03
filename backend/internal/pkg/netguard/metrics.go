package netguard

import (
	"net/netip"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
)

var blockedReasons = metrics.Default.Counters("sub2api_ssrf_blocks_total", "reason", "metadata", "loopback", "private", "link_local", "reserved", "invalid_host", "empty_dns")
var blockMinutes metrics.MinuteCounts

func block(reason string) error {
	blockedReasons[reason].Inc()
	blockMinutes.Record(time.Now())
	return ErrBlocked
}

var metadataAWSv4 = netip.MustParseAddr("169.254.169.254")

// BlocksInWindow counts this instance's decisions in completed UTC minutes.
func BlocksInWindow(start, end time.Time) uint64 { return blockMinutes.Count(start, end) }
