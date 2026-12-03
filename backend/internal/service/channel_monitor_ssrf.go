package service

import (
	"context"
	"errors"
	"net"
	"net/netip"

	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
)

var safeDialContext = netguard.NewDialer(net.Dialer{
	Timeout: monitorDialTimeout, KeepAlive: monitorDialKeepAlive,
}, netguard.PublicOnly).DialContext

func isBlockedHostname(hostname string) bool {
	return netguard.PublicOnly.BlocksHost(hostname)
}

func isPrivateIP(ip net.IP) bool {
	addr, _ := netip.AddrFromSlice(ip)
	return netguard.PublicOnly.BlocksIP(addr)
}

func isPrivateOrLoopbackHost(ctx context.Context, host string) (bool, error) {
	err := netguard.PublicOnly.ValidateHost(ctx, host)
	if errors.Is(err, netguard.ErrBlocked) {
		return true, nil
	}
	return false, err
}
