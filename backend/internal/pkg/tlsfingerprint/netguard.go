package tlsfingerprint

import (
	"context"
	"net"

	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
)

func validateTunnelTarget(ctx context.Context, p netguard.Policy, addr, proxyHost string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	return p.ValidateProxyRoute(ctx, host, proxyHost)
}
