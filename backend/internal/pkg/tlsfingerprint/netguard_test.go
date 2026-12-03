//go:build unit

package tlsfingerprint

import (
	"context"
	"net"
	"net/url"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/stretchr/testify/require"
)

func TestFingerprintRejectsMetadata(t *testing.T) {
	type tlsDialer interface {
		DialTLSContext(context.Context, string, string) (net.Conn, error)
	}
	for _, tc := range []struct {
		dialer tlsDialer
		target string
	}{
		{NewDialer(nil, nil), "100.100.100.200:443"},
		{NewHTTPProxyDialer(nil, &url.URL{Scheme: "http", Host: "169.254.169.254"}), "192.0.2.1:443"},
		{NewSOCKS5ProxyDialer(nil, &url.URL{Scheme: "socks5h", Host: "100.100.100.200"}), "192.0.2.1:443"},
		{NewHTTPProxyDialer(nil, &url.URL{Scheme: "http", Host: "192.0.2.1"}), "metadata.google.internal:443"},
		{NewSOCKS5ProxyDialer(nil, &url.URL{Scheme: "socks5h", Host: "192.0.2.1"}), "[fd00:ec2::254]:443"},
	} {
		conn, err := tc.dialer.DialTLSContext(t.Context(), "tcp", tc.target)
		require.Nil(t, conn)
		require.ErrorIs(t, err, netguard.ErrBlocked)
	}
}

func TestFingerprintProxyDoesNotResolveTargetLocally(t *testing.T) {
	err := validateTunnelTarget(t.Context(), netguard.PublicOnly, "proxy-target.invalid:443", "192.0.2.10")
	require.NoError(t, err)
}
