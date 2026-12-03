package repository

import (
	"net"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/imroc/req/v3"
)

// Clone before wrapping so both transports retain the same HTTP and TLS
// fingerprint configuration but have distinct connection pools.
func guardOAuthTransports(owner *req.Transport) *req.Transport {
	public := owner.Clone()
	for _, route := range []struct {
		transport *req.Transport
		policy    netguard.Policy
	}{{owner, netguard.MetadataOnly}, {public, netguard.PublicOnly}} {
		route.transport.SetProxy(route.policy.GuardProxy(route.transport.Proxy))
		route.transport.SetDial(netguard.NewDialer(net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, route.policy).DialContext)
	}
	return public
}
