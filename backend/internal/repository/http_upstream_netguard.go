package repository

import (
	"container/list"
	"context"
	"database/sql"
	"net/url"
	"strconv"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"golang.org/x/sync/singleflight"
)

const accountWorkspaceCacheCapacity = 10000

type accountWorkspaceCacheEntry struct {
	id     int64
	policy netguard.Policy
}

type accountWorkspaceCache struct {
	mu      sync.Mutex
	entries map[int64]*list.Element
	order   *list.List
	limit   int
}

func newAccountWorkspaceCache(limit int) *accountWorkspaceCache {
	return &accountWorkspaceCache{entries: make(map[int64]*list.Element, limit), order: list.New(), limit: limit}
}

func (c *accountWorkspaceCache) get(id int64) (netguard.Policy, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[id]
	if !ok {
		return netguard.MetadataOnly, false
	}
	c.order.MoveToFront(element)
	entry, ok := element.Value.(accountWorkspaceCacheEntry)
	if !ok {
		return netguard.MetadataOnly, false
	}
	return entry.policy, true
}

func (c *accountWorkspaceCache) set(id int64, policy netguard.Policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[id]; ok {
		element.Value = accountWorkspaceCacheEntry{id: id, policy: policy}
		c.order.MoveToFront(element)
		return
	}
	element := c.order.PushFront(accountWorkspaceCacheEntry{id: id, policy: policy})
	c.entries[id] = element
	if c.order.Len() <= c.limit {
		return
	}
	oldest := c.order.Back()
	if entry, ok := oldest.Value.(accountWorkspaceCacheEntry); ok {
		delete(c.entries, entry.id)
	}
	c.order.Remove(oldest)
}

// ProvideHTTPUpstream enforces account ownership even on background jobs
// which have no admin scope. Account ownership is set at creation. The
// bounded LRU has no expiry because ownership does not change after creation.
// PostgreSQL account IDs are monotonic, and new IDs naturally take the miss
// path after an account is created.
func ProvideHTTPUpstream(cfg *config.Config, db *sql.DB) service.HTTPUpstream {
	s := newHTTPUpstreamService(cfg)
	owners := newAccountWorkspaceCache(accountWorkspaceCacheCapacity)
	var lookup singleflight.Group
	s.accountPolicy = func(ctx context.Context, id int64) netguard.Policy {
		if policy, found := owners.get(id); found {
			return policy
		}
		value, _, _ := lookup.Do("account:"+strconv.FormatInt(id, 10), func() (any, error) {
			if policy, found := owners.get(id); found {
				return policy, nil
			}
			if db == nil {
				return netguard.PublicOnly, nil
			}
			var workspaceID int64
			if err := db.QueryRowContext(ctx, "SELECT workspace_id FROM accounts WHERE id = $1 AND deleted_at IS NULL", id).Scan(&workspaceID); err != nil {
				if policy, found := owners.get(id); found {
					return policy, nil
				}
				return netguard.PublicOnly, nil
			}
			policy := netguard.ForPublicOnly(workspaceID != 0 && workspaceID != domain.DefaultWorkspaceID)
			owners.set(id, policy)
			return policy, nil
		})
		if policy, ok := value.(netguard.Policy); ok {
			return policy
		}
		return netguard.PublicOnly
	}
	return s
}

func (s *httpUpstreamService) networkPolicy(ctx context.Context, id int64) netguard.Policy {
	var policy netguard.Policy
	if scope, ok := service.ScopeFromContext(ctx); ok && scope.IsVendor() {
		policy = netguard.PublicOnly
	} else if netguard.PublicOnlyRequired(ctx) {
		policy = netguard.PublicOnly
	} else if workspaceID, ok := netguard.WorkspaceIDFromContext(ctx, id); ok {
		policy = netguard.ForPublicOnly(workspaceID != domain.DefaultWorkspaceID)
	} else if id > 0 && s.accountPolicy != nil {
		policy = s.accountPolicy(ctx, id)
	}
	if policy == netguard.MetadataOnly && (s.shouldValidateResolvedIP() || service.HTTPUpstreamPublicHostsOnly(ctx)) {
		return netguard.NoPrivateTarget
	}
	return policy
}

func guardedCacheKey(key string, p netguard.Policy) string {
	switch p {
	case netguard.PublicOnly:
		return "public:" + key
	case netguard.NoPrivateTarget:
		return "restricted:" + key
	default:
		return key
	}
}

func peerPolicy(p netguard.Policy, proxy *url.URL) netguard.Policy {
	if proxy != nil {
		return p.ProxyPolicy()
	}
	return p
}
