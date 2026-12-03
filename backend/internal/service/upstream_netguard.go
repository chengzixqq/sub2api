package service

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
)

func workspaceNetworkPolicy(id int64) netguard.Policy {
	return netguard.ForPublicOnly(id != 0 && id != domain.DefaultWorkspaceID)
}

// A zero network workspace is unknown until the repository confirms a legacy owner.
func networkWorkspaceID(account *Account) int64 {
	if account.WorkspaceID == 0 && account.LegacyWorkspaceKnown {
		return domain.DefaultWorkspaceID
	}
	return account.WorkspaceID
}

func accountNetworkPolicy(account *Account) netguard.Policy {
	if account == nil {
		return netguard.MetadataOnly
	}
	return netguard.ForPublicOnly(networkWorkspaceID(account) != domain.DefaultWorkspaceID)
}

func withAccountNetworkPolicy(ctx context.Context, account *Account) context.Context {
	if account == nil {
		return ctx
	}
	return withUpstreamWorkspaceID(ctx, account.ID, networkWorkspaceID(account))
}

func withUpstreamWorkspaceID(ctx context.Context, accountID, id int64) context.Context {
	ctx = netguard.WithWorkspaceID(ctx, accountID, id)
	return withWorkspaceNetworkPolicy(ctx, id)
}

func withWorkspaceNetworkPolicy(ctx context.Context, id int64) context.Context {
	if workspaceNetworkPolicy(id) == netguard.PublicOnly {
		return netguard.WithPublicOnly(ctx)
	}
	return ctx
}

// UpstreamNetworkPolicy selects the policy for auxiliary clients serving an
// admin request or a background operation tagged with its account ownership.
func UpstreamNetworkPolicy(ctx context.Context) netguard.Policy {
	return netguard.ForPublicOnly(netguard.FromContext(ctx) == netguard.PublicOnly || vendorScope(ctx))
}

func vendorScope(ctx context.Context) bool {
	scope, ok := ScopeFromContext(ctx)
	return ok && scope.IsVendor()
}

// ValidateAccountUpstreamURLs checks explicit overrides, including dormant
// protocol entries that a subsequent account edit could activate.
func ValidateAccountUpstreamURLs(ctx context.Context, credentials, extra map[string]any) error {
	if !vendorScope(ctx) {
		return nil
	}
	validate := func(field string, value any) error {
		if value == nil {
			return nil
		}
		raw, ok := value.(string)
		if ok && strings.TrimSpace(raw) == "" {
			return nil
		}
		normalized, err := urlvalidator.ValidateURLFormat(raw, true)
		if ok && err == nil {
			u, err := url.Parse(normalized)
			if err == nil && netguard.PublicOnly.ValidateHost(ctx, u.Hostname()) == nil {
				return nil
			}
		}
		return infraerrors.BadRequest("UPSTREAM_URL_NOT_PUBLIC", field+" must be an HTTP(S) URL resolving to public addresses")
	}
	if err := validate("base_url", credentials["base_url"]); err != nil {
		return err
	}
	if err := validate("custom_base_url", extra["custom_base_url"]); err != nil {
		return err
	}
	switch urls := credentials["api_base_urls"].(type) {
	case nil:
	case map[string]any:
		for _, raw := range urls {
			if err := validate("api_base_urls", raw); err != nil {
				return err
			}
		}
	case map[string]string:
		for _, raw := range urls {
			if err := validate("api_base_urls", raw); err != nil {
				return err
			}
		}
	default:
		return infraerrors.BadRequest("UPSTREAM_URL_NOT_PUBLIC", "api_base_urls must contain protocol URL entries")
	}
	return nil
}

func ValidateVendorProxyHost(ctx context.Context, host string) error {
	if vendorScope(ctx) && netguard.PublicOnly.ValidateHost(ctx, host) != nil {
		return infraerrors.BadRequest("PROXY_HOST_NOT_PUBLIC", "proxy host must resolve to public addresses")
	}
	return nil
}

func (s *AntigravityGatewayService) validateUpstreamBaseURL(raw string) (string, error) {
	var cfg *config.Config
	if s.settingService != nil {
		cfg = s.settingService.cfg
	}
	return cnValidateProbeURL(cfg, raw)
}

func guardWSTransport(t *http.Transport, p netguard.Policy) *http.Client {
	t.Proxy = p.GuardProxy(t.Proxy)
	t.DialContext = netguard.NewDialer(net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, p).DialContext
	return &http.Client{Transport: t}
}

// Batch workers share a client across accounts, including result downloads.
// Select the connection pool for each request so redirects keep its policy.
type batchImageAccountTransport struct{}

func (batchImageAccountTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	client, err := httpclient.GetClient(httpclient.Options{
		NetworkPolicy:         UpstreamNetworkPolicy(req.Context()),
		ResponseHeaderTimeout: 60 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return client.Transport.RoundTrip(req)
}

// A plugin owns its sockets. Validate the route before handing it credentials;
// its own resolver and redirects must enforce the same egress policy.
func validatePluginUpstreamRoute(ctx context.Context, request *http.Request, proxy string, account *Account) error {
	if request == nil || request.URL == nil {
		return netguard.ErrBlocked
	}
	p := accountNetworkPolicy(account)
	if err := p.ValidateHost(ctx, request.URL.Hostname()); err != nil {
		return err
	}
	_, u, err := proxyurl.Parse(proxy)
	if err != nil || u == nil {
		return err
	}
	return p.ValidateHost(ctx, u.Hostname())
}
