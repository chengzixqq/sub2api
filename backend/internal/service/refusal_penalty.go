package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	cache "github.com/patrickmn/go-cache"
)

type RefusalBlock struct {
	Kind      string
	ScopeType string
	ScopeID   *int64
	Platform  string
	EndsAt    time.Time
}

type RefusalPenaltyStore interface {
	RefusalCounts(context.Context) (RefusalMetrics, error)
	RiskCenterStore
	Observe(context.Context, RefusalEventInput, RefusalPenaltyConfig) error
	ActiveBlocks(context.Context, int64) ([]RefusalBlock, error)
}

type RefusalPenaltyService struct {
	RefusalPenaltyStore
	settings        SettingRepository
	channels        *ChannelService
	configs         *cache.Cache
	failOpen        atomic.Uint64
	observeRetries  atomic.Uint64
	observeFailures atomic.Uint64
}

func NewRefusalPenaltyService(store RefusalPenaltyStore, settings SettingRepository, channels *ChannelService) *RefusalPenaltyService {
	return &RefusalPenaltyService{RefusalPenaltyStore: store, settings: settings, channels: channels, configs: cache.New(5*time.Second, time.Minute)}
}

func (s *RefusalPenaltyService) Config(ctx context.Context) (RefusalPenaltyConfig, error) {
	if v, ok := s.configs.Get(SettingKeyRefusalPenaltyConfig); ok {
		if cfg, ok := v.(RefusalPenaltyConfig); ok {
			return cfg, nil
		}
	}
	cfg := DefaultRefusalPenaltyConfig()
	raw, err := s.settings.GetValue(ctx, SettingKeyRefusalPenaltyConfig)
	if err != nil && !errors.Is(err, ErrSettingNotFound) {
		return cfg, err
	}
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cfg, err
		}
	}
	if cfg.GroupIDs == nil {
		cfg.GroupIDs = []int64{}
	}
	// Older settings could contain duplicate or more than 1000 exempt IDs.
	// Preserve their effect when reading; new writes enforce the current limits.
	readValidation := cfg
	readValidation.ExemptUserIDs = nil
	if err = readValidation.Validate(); err != nil {
		return cfg, err
	}
	s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
	return cfg, nil
}

func (s *RefusalPenaltyService) SaveConfig(ctx context.Context, cfg RefusalPenaltyConfig) error {
	if cfg.GroupMode == "all" {
		cfg.GroupIDs = []int64{}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	cfg.NormalizeLegacyFields()
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err = s.settings.Set(ctx, SettingKeyRefusalPenaltyConfig, string(raw)); err == nil {
		s.configs.Delete(SettingKeyRefusalPenaltyConfig)
	}
	return err
}

func (s *RefusalPenaltyService) channelID(ctx context.Context, groupID *int64) (*int64, error) {
	if groupID == nil {
		return nil, nil
	}
	ch, err := s.channels.GetChannelForGroup(ctx, *groupID)
	if err != nil || ch == nil {
		return nil, err
	}
	return &ch.ID, nil
}

// Observe runs after billing with its own deadline. Native OpenAI response
// content never populates Claude stop metadata.
func (s *RefusalPenaltyService) Observe(ctx context.Context, key *APIKey, account *Account, reason string, details *ClaudeStopDetails, requestID, model, platform, endpoint, ip, agent string, started time.Time) {
	refusal, category := ClaudeRefusal(reason, details)
	if s == nil || !refusal || key == nil || account == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	cfg, err := s.Config(ctx)
	if err != nil {
		slog.Error("Load refusal settings", "error", err)
		return
	}
	channelID, err := s.channelID(ctx, key.GroupID)
	if err != nil {
		slog.Error("Resolve refusal channel", "error", err)
		return
	}
	scope, id := cfg.PolicyForUser(key.UserID).Scope(key.GroupID, channelID)
	if strings.TrimSpace(requestID) == "" {
		requestID = resolveUsageBillingRequestID(ctx, "")
	}
	event := RefusalEventInput{UserID: key.UserID, APIKeyID: key.ID, AccountID: &account.ID, GroupID: key.GroupID, ChannelID: channelID,
		Platform: platform, ScopeType: scope, ScopeID: id, Category: category, Model: model, RequestID: requestID,
		InboundEndpoint: endpoint, ClientIP: ip, UserAgent: agent, RequestStarted: started}
	if details != nil {
		event.Explanation = details.Explanation
	}
	event.NormalizeMetadata()
	if event.Platform == "" {
		event.Platform = httputil.NormalizePersistentText(QuotaPlatform(ctx, key), 64)
	}
	if event.Platform == "" {
		event.Platform = RefusalRequestPlatform(event.InboundEndpoint)
	}
	if err = s.RefusalPenaltyStore.Observe(ctx, event, cfg); err == nil {
		return
	}
	s.observeRetries.Add(1)
	slog.Warn("Retry refusal observation without optional metadata", "user_id", key.UserID, "error", err)
	// Preserve the deduplication key, decision inputs and dispatch time. A retry
	// after an ambiguous commit cannot create a second event or penalty.
	minimal := RefusalEventInput{
		UserID: event.UserID, APIKeyID: event.APIKeyID, RequestID: event.RequestID,
		GroupID: event.GroupID, ChannelID: event.ChannelID, Platform: event.Platform,
		ScopeType: event.ScopeType, ScopeID: event.ScopeID, Category: event.Category,
		RequestStarted: event.RequestStarted,
	}
	if err = s.RefusalPenaltyStore.Observe(ctx, minimal, cfg); err != nil {
		s.observeFailures.Add(1)
		slog.Error("Record minimal upstream refusal", "user_id", key.UserID, "error", err)
	}
}

func RefusalRequestPlatform(path string) string {
	switch {
	case strings.Contains(path, "/antigravity/"):
		return PlatformAntigravity
	case strings.Contains(path, "/v1beta/"):
		return PlatformGemini
	case strings.Contains(path, "/messages"), strings.Contains(path, "/chat/completions"), strings.Contains(path, "/responses"):
		// The ungrouped HTTP gateway schedules these aliases on Anthropic.
		return PlatformAnthropic
	default:
		return PlatformOpenAI
	}
}

func (s *RefusalPenaltyService) BlockUntil(ctx context.Context, key *APIKey, platform string) time.Time {
	return s.Restriction(ctx, key, platform).EndsAt
}

func (s *RefusalPenaltyService) Restriction(ctx context.Context, key *APIKey, platform string) RefusalBlock {
	if s == nil || key == nil || (key.User != nil && key.User.IsAdmin()) {
		return RefusalBlock{}
	}
	restriction, err := s.restriction(ctx, key, platform)
	if err != nil {
		s.failOpen.Add(1)
		slog.Warn("Refusal block lookup failed", "user_id", key.UserID, "error", err)
	}
	return restriction
}

func (s *RefusalPenaltyService) restriction(ctx context.Context, key *APIKey, platform string) (RefusalBlock, error) {
	var restriction RefusalBlock
	blocks, err := s.ActiveBlocks(ctx, key.UserID)
	if err != nil || len(blocks) == 0 {
		return restriction, err
	}
	cfg, err := s.Config(ctx)
	if err != nil || !cfg.Enabled || slices.Contains(cfg.ExemptUserIDs, key.UserID) {
		return restriction, err
	}
	var channelID *int64
	for _, b := range blocks {
		if !b.EndsAt.After(time.Now()) {
			continue
		}
		// API suspensions apply to every key owned by the user. Group selection
		// still limits ordinary blocks.
		if b.Kind != "disable" && !cfg.GroupEnabled(key.GroupID) {
			continue
		}
		switch b.ScopeType {
		case "channel":
			if channelID == nil {
				channelID, err = s.channelID(ctx, key.GroupID)
				if err != nil {
					return restriction, err
				}
			}
			if channelID == nil || b.ScopeID == nil || *channelID != *b.ScopeID {
				continue
			}
		case "group":
			if key.GroupID == nil || b.ScopeID == nil || *key.GroupID != *b.ScopeID {
				continue
			}
		case "platform":
			if b.Platform != platform {
				continue
			}
		case "all":
		default:
			continue
		}
		if b.Kind == "disable" || restriction.Kind == "" {
			restriction.Kind = b.Kind
			if restriction.Kind == "" {
				restriction.Kind = "block"
			}
		}
		if b.EndsAt.After(restriction.EndsAt) {
			restriction.EndsAt = b.EndsAt
		}
	}
	return restriction, nil
}

func (r *ForwardResult) IsClaudeRefusal() bool {
	if r == nil {
		return false
	}
	ok, _ := ClaudeRefusal(r.Usage.StopReason, r.Usage.StopDetails)
	return ok
}
func (r *OpenAIForwardResult) IsClaudeRefusal() bool {
	if r == nil {
		return false
	}
	ok, _ := ClaudeRefusal(r.Usage.StopReason, r.Usage.StopDetails)
	return ok
}

func (s *GatewayService) SetRefusalPenaltyService(p *RefusalPenaltyService) { s.refusalPenalty = p }
func (s *OpenAIGatewayService) SetRefusalPenaltyService(p *RefusalPenaltyService) {
	s.refusalPenalty = p
}
