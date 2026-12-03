// Package netguard enforces outbound host policy before routing and again on
// the numeric socket address selected by the system resolver.
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Policy uint8

const (
	MetadataOnly Policy = iota
	PublicOnly
	// NoPrivateTarget preserves the operator setting for destination hosts.
	// An operator can still use a private proxy.
	NoPrivateTarget
)

func ForPublicOnly(public bool) Policy {
	if public {
		return PublicOnly
	}
	return MetadataOnly
}

func (p Policy) ProxyPolicy() Policy {
	if p == NoPrivateTarget {
		return MetadataOnly
	}
	return p
}

var ErrBlocked = errors.New("upstream host is not allowed by network policy")

var reserved = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"),
}

var metadataV4 = netip.MustParseAddr("100.100.100.200")
var metadataV6 = netip.MustParseAddr("fd00:ec2::254")
var metadataAzureV4 = netip.MustParseAddr("168.63.129.16")
var metadataNAT64 = netip.MustParseAddr("64:ff9b::a9fe:a9fe")

func (p Policy) BlocksIP(ip netip.Addr) bool {
	return p.ipBlockReason(ip) != ""
}

func (p Policy) ipBlockReason(ip netip.Addr) string {
	ip = ip.WithZone("").Unmap()
	switch {
	case !ip.IsValid():
		return "invalid_host"
	case ip == metadataAWSv4 || ip == metadataV4 || ip == metadataV6 || ip == metadataAzureV4 || ip == metadataNAT64:
		return "metadata"
	case ip.IsLinkLocalUnicast():
		return "link_local"
	}
	if p == NoPrivateTarget {
		if ip.IsPrivate() {
			return "private"
		}
		if ip.IsLoopback() {
			return "loopback"
		}
		if ip.IsUnspecified() {
			return "reserved"
		}
		if ip.IsLinkLocalMulticast() {
			return "link_local"
		}
	}
	if p == PublicOnly {
		if !ip.IsGlobalUnicast() || ip.IsPrivate() {
			switch {
			case ip.IsLoopback():
				return "loopback"
			case ip.IsPrivate():
				return "private"
			case ip.IsLinkLocalMulticast():
				return "link_local"
			default:
				return "reserved"
			}
		}
		for _, prefix := range reserved {
			if prefix.Contains(ip) {
				return "reserved"
			}
		}
	}
	return ""
}

func (p Policy) BlocksHost(host string) bool {
	return p.hostBlockReason(host) != ""
}

func (p Policy) hostBlockReason(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	switch host {
	case "":
		return "invalid_host"
	case "metadata", "metadata.google.internal", "metadata.goog", "instance-data", "instance-data.ec2.internal":
		return "metadata"
	case "localhost", "localhost.localdomain":
		if p != MetadataOnly {
			return "loopback"
		}
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return p.ipBlockReason(ip)
	}
	return ""
}

// ValidateHost checks every DNS answer in public-only mode. Metadata-only
// routes may use names resolvable only by a proxy, or private split DNS.
func (p Policy) ValidateHost(ctx context.Context, host string) error {
	return p.validateHostCached(ctx, host, net.DefaultResolver)
}

// ValidateProxyRoute checks a request that will be resolved by a proxy. The
// proxy sees and resolves the target hostname, so only literal target policy
// checks are possible locally. The proxy endpoint itself is resolved and
// checked under the proxy policy before the transport connects to it.
func (p Policy) ValidateProxyRoute(ctx context.Context, targetHost, proxyHost string) error {
	if reason := p.hostBlockReason(targetHost); reason != "" {
		return block(reason)
	}
	return p.ProxyPolicy().ValidateHost(ctx, proxyHost)
}

func (p Policy) validateHostCached(ctx context.Context, host string, resolver *net.Resolver) error {
	normalized := strings.ToLower(strings.TrimSuffix(host, "."))
	if cachedNetworkHostValidation(p, normalized) {
		return nil
	}
	if err := p.validateHost(ctx, normalized, resolver); err != nil {
		return err
	}
	storeNetworkHostValidation(p, normalized)
	return nil
}

const networkHostValidationCacheCapacity = 4096

type networkHostValidationEntry struct {
	expiresAt time.Time
}

var networkHostValidationCache = struct {
	sync.Mutex
	entries map[string]networkHostValidationEntry
}{entries: make(map[string]networkHostValidationEntry, networkHostValidationCacheCapacity)}

func networkHostValidationKey(p Policy, host string) string {
	return strconv.Itoa(int(p)) + ":" + host
}

func cachedNetworkHostValidation(p Policy, host string) bool {
	if p == MetadataOnly || host == "" {
		return false
	}
	key := networkHostValidationKey(p, host)
	now := time.Now()
	networkHostValidationCache.Lock()
	defer networkHostValidationCache.Unlock()
	entry, ok := networkHostValidationCache.entries[key]
	if !ok {
		return false
	}
	if now.Before(entry.expiresAt) {
		return true
	}
	delete(networkHostValidationCache.entries, key)
	return false
}

func storeNetworkHostValidation(p Policy, host string) {
	if p == MetadataOnly || host == "" {
		return
	}
	key := networkHostValidationKey(p, host)
	now := time.Now()
	networkHostValidationCache.Lock()
	defer networkHostValidationCache.Unlock()
	for existingKey, entry := range networkHostValidationCache.entries {
		if !now.Before(entry.expiresAt) {
			delete(networkHostValidationCache.entries, existingKey)
		}
	}
	if len(networkHostValidationCache.entries) >= networkHostValidationCacheCapacity {
		var oldestKey string
		var oldest time.Time
		for existingKey, entry := range networkHostValidationCache.entries {
			if oldestKey == "" || entry.expiresAt.Before(oldest) {
				oldestKey, oldest = existingKey, entry.expiresAt
			}
		}
		if oldestKey != "" {
			delete(networkHostValidationCache.entries, oldestKey)
		}
	}
	networkHostValidationCache.entries[key] = networkHostValidationEntry{expiresAt: now.Add(30 * time.Second)}
}

func (p Policy) validateHost(ctx context.Context, host string, resolver *net.Resolver) error {
	if reason := p.hostBlockReason(host); reason != "" {
		return block(reason)
	}
	if p == MetadataOnly {
		return nil
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return err
	}
	if len(ips) == 0 {
		return block("empty_dns")
	}
	for _, ip := range ips {
		if reason := p.ipBlockReason(ip); reason != "" {
			return block(reason)
		}
	}
	return nil
}

// Dialer checks names before resolution. Control checks each actual IP just
// before connect, preserving any socket options supplied by the caller.
type Dialer struct {
	*net.Dialer
	policy Policy
}

func NewDialer(base net.Dialer, p Policy) *Dialer {
	next, nextContext := base.Control, base.ControlContext
	base.ControlContext = func(ctx context.Context, network, addr string, raw syscall.RawConn) error {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return block("invalid_host")
		}
		if reason := p.ipBlockReason(ip); reason != "" {
			return block(reason)
		}
		if nextContext != nil {
			return nextContext(ctx, network, addr, raw)
		}
		if next != nil {
			return next(network, addr, raw)
		}
		return nil
	}
	return &Dialer{Dialer: &base, policy: p}
}

func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if reason := d.policy.hostBlockReason(host); reason != "" {
		return nil, block(reason)
	}
	return d.Dialer.DialContext(ctx, network, addr)
}

func (d *Dialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

// GuardProxy validates each request, including redirect hops and requests
// served by an idle connection. A proxy selected from the environment is
// subject to the same policy as an explicitly configured proxy.
func (p Policy) GuardProxy(selectProxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if selectProxy == nil {
			if err := p.ValidateHost(req.Context(), req.URL.Hostname()); err != nil {
				return nil, err
			}
			return nil, nil
		}
		u, err := selectProxy(req)
		if err != nil || u == nil {
			if err == nil {
				err = p.ValidateHost(req.Context(), req.URL.Hostname())
			}
			return u, err
		}
		return u, p.ValidateProxyRoute(req.Context(), req.URL.Hostname(), u.Hostname())
	}
}

var defaultTransports = map[Policy]*http.Transport{
	MetadataOnly:    guardedDefault(MetadataOnly),
	PublicOnly:      guardedDefault(PublicOnly),
	NoPrivateTarget: guardedDefault(NoPrivateTarget),
}

func guardedDefault(p Policy) *http.Transport {
	standard, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		panic("netguard requires the standard HTTP transport at initialization")
	}
	t := standard.Clone()
	t.Proxy = p.GuardProxy(t.Proxy)
	t.DialContext = NewDialer(net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, p).DialContext
	return t
}

// DefaultTransport returns a shared transport for account and vendor clients,
// retaining the environment proxy settings and isolating connection pools.
func (p Policy) DefaultTransport() *http.Transport {
	return defaultTransports[p]
}
