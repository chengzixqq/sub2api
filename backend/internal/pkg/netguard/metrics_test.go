package netguard

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBlockedHostRecordsOnePolicyDecision(t *testing.T) {
	start := time.Now().Truncate(time.Minute)
	before := BlocksInWindow(start, start.Add(2*time.Minute))
	count := blockedReasons["loopback"].Value()
	require.ErrorIs(t, PublicOnly.ValidateProxyRoute(t.Context(), "localhost", "localhost"), ErrBlocked)
	require.Equal(t, count+1, blockedReasons["loopback"].Value())
	require.Equal(t, before+1, BlocksInWindow(start, start.Add(2*time.Minute)))
}

func TestBlockedLiteralsHaveFixedReasonLabels(t *testing.T) {
	for _, tc := range []struct{ host, reason string }{
		{"", "invalid_host"},
		{"metadata.google.internal.", "metadata"},
		{"169.254.169.254", "metadata"},
		{"::ffff:127.0.0.1", "loopback"},
		{"10.0.0.1", "private"},
		{"fe80::1%eth0", "link_local"},
		{"100.64.0.1", "reserved"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			c := blockedReasons[tc.reason]
			before := c.Value()
			require.ErrorIs(t, PublicOnly.ValidateHost(t.Context(), tc.host), ErrBlocked)
			require.Equal(t, before+1, c.Value())
		})
	}
}

func TestBlockedDialAllocations(t *testing.T) {
	d := NewDialer(net.Dialer{}, PublicOnly)
	for _, tc := range []struct {
		address     string
		allocations float64
	}{
		{"localhost:80", 0}, {"LOCALHOST:80", 1},
	} {
		t.Run(tc.address, func(t *testing.T) {
			before := blockedReasons["loopback"].Value()
			allocations := testing.AllocsPerRun(1000, func() {
				_, err := d.DialContext(context.Background(), "tcp", tc.address)
				if err != ErrBlocked {
					panic("unexpected error")
				}
			})
			require.Equal(t, tc.allocations, allocations)
			require.Greater(t, blockedReasons["loopback"].Value(), before)
		})
	}
}
