package service

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
)

const SettingKeyRefusalPenaltyConfig = "refusal_penalty_config"

type RefusalPenaltyCategories struct {
	FrontierLLM         bool `json:"frontier_llm"`
	ReasoningExtraction bool `json:"reasoning_extraction"`
	Cyber               bool `json:"cyber"`
	Bio                 bool `json:"bio"`
	GeneralHarms        bool `json:"general_harms"`
	Unknown             bool `json:"unknown"`
}

type RefusalPenaltyConfig struct {
	GroupMode             string                   `json:"group_mode"`
	GroupIDs              []int64                  `json:"group_ids"`
	Enabled               bool                     `json:"enabled"`
	BlockScope            string                   `json:"block_scope"`
	BlockDurationsMinutes []int                    `json:"block_durations_minutes"`
	DisableAfterStrikes   int                      `json:"disable_after_strikes"`
	DisableHours          int                      `json:"disable_hours"`
	CountWindowHours      int                      `json:"count_window_hours"`
	Categories            RefusalPenaltyCategories `json:"categories"`
	ExemptUserIDs         []int64                  `json:"exempt_user_ids"`
}

func DefaultRefusalPenaltyConfig() RefusalPenaltyConfig {
	return RefusalPenaltyConfig{
		GroupMode: "all", GroupIDs: []int64{},
		Enabled: true, BlockScope: "channel", BlockDurationsMinutes: []int{5, 10, 15, 30, 60},
		DisableAfterStrikes: 5, DisableHours: 24, CountWindowHours: 24,
		Categories:    RefusalPenaltyCategories{true, true, true, true, true, true},
		ExemptUserIDs: []int64{},
	}
}

func (c RefusalPenaltyConfig) Validate() error {
	switch c.GroupMode {
	case "all":
		if len(c.GroupIDs) != 0 {
			return fmt.Errorf("group_ids must be empty in all mode")
		}
	case "include", "exclude":
		if len(c.GroupIDs) == 0 {
			return fmt.Errorf("group_ids must contain at least one group")
		}
	default:
		return fmt.Errorf("group_mode must be all, include or exclude")
	}
	for _, field := range []struct {
		name  string
		ids   []int64
		limit int
	}{
		{"group_ids", c.GroupIDs, 500}, {"exempt_user_ids", c.ExemptUserIDs, 1000},
	} {
		if len(field.ids) > field.limit {
			return fmt.Errorf("%s must contain at most %d IDs", field.name, field.limit)
		}
		seen := make(map[int64]struct{}, len(field.ids))
		for _, id := range field.ids {
			if id <= 0 {
				return fmt.Errorf("%s must contain positive IDs", field.name)
			}
			if _, exists := seen[id]; exists {
				return fmt.Errorf("%s must not contain duplicate IDs", field.name)
			}
			seen[id] = struct{}{}
		}
	}
	switch c.BlockScope {
	case "group", "channel", "platform", "all":
	default:
		return fmt.Errorf("block_scope must be group, channel, platform or all")
	}
	if len(c.BlockDurationsMinutes) < 1 || len(c.BlockDurationsMinutes) > 20 {
		return fmt.Errorf("block_durations_minutes must contain 1 to 20 entries")
	}
	for _, duration := range c.BlockDurationsMinutes {
		if duration < 1 || duration > 10080 {
			return fmt.Errorf("block_durations_minutes entries must be between 1 and 10080")
		}
	}
	if c.DisableAfterStrikes < 1 || c.DisableAfterStrikes > 100 {
		return fmt.Errorf("disable_after_strikes must be between 1 and 100")
	}
	if c.DisableHours < 1 || c.DisableHours > 8760 {
		return fmt.Errorf("disable_hours must be between 1 and 8760")
	}
	if c.CountWindowHours < 1 || c.CountWindowHours > 8760 {
		return fmt.Errorf("count_window_hours must be between 1 and 8760")
	}
	return nil
}

// GroupEnabled reports whether the request's group is subject to refusal penalties.
func (c RefusalPenaltyConfig) GroupEnabled(groupID *int64) bool {
	if c.GroupMode == "all" {
		return true
	}
	included := groupID != nil && slices.Contains(c.GroupIDs, *groupID)
	if c.GroupMode == "include" {
		return included
	}
	return !included
}

// ClaudeRefusal recognizes only the stop metadata reported by Claude.
func ClaudeRefusal(reason string, details *ClaudeStopDetails) (bool, string) {
	if reason != "refusal" && (details == nil || details.Type != "refusal") {
		return false, ""
	}
	if details == nil || details.Category == "" {
		return true, "unknown"
	}
	return true, details.Category
}

// ActionForStrike assumes a validated configuration and a positive strike number.
func (c RefusalPenaltyConfig) ActionForStrike(strike int) (string, time.Duration) {
	if strike > c.DisableAfterStrikes {
		return "disable", time.Duration(c.DisableHours) * time.Hour
	}
	index := min(strike-1, len(c.BlockDurationsMinutes)-1)
	return "block", time.Duration(c.BlockDurationsMinutes[index]) * time.Minute
}

// RefusalEventInput contains the upstream refusal and request attribution.
type RefusalEventInput struct {
	UserID          int64
	APIKeyID        int64
	GroupID         *int64
	ChannelID       *int64
	Platform        string
	AccountID       *int64
	Model           string
	RequestID       string
	Category        string
	Explanation     string
	InboundEndpoint string
	ClientIP        string
	UserAgent       string
	RequestStarted  time.Time
	ScopeType       string
	ScopeID         *int64
}

// NormalizeMetadata makes request attribution safe for PostgreSQL text columns.
func (e *RefusalEventInput) NormalizeMetadata() {
	if clean := httputil.NormalizePersistentText(e.RequestID, 256); clean != e.RequestID {
		// The request ID is a deduplication key. Distinct originals must survive
		// lossy normalization and retries must derive the same key.
		e.RequestID = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(e.RequestID)))
	}
	e.Platform = httputil.NormalizePersistentText(e.Platform, 64)
	e.Model = httputil.NormalizePersistentText(e.Model, 256)
	e.Category = httputil.NormalizePersistentText(e.Category, 64)
	if e.Category == "" {
		e.Category = "unknown"
	}
	e.ScopeType = httputil.NormalizePersistentText(e.ScopeType, 16)
	e.InboundEndpoint = httputil.NormalizePersistentText(e.InboundEndpoint, 512)
	e.ClientIP = httputil.NormalizePersistentText(e.ClientIP, 64)
	e.UserAgent = httputil.NormalizePersistentText(e.UserAgent, httputil.MaxPersistentUserAgentBytes)
	e.Explanation = httputil.NormalizePersistentText(e.Explanation, 512*utf8.UTFMax)
	if utf8.RuneCountInString(e.Explanation) > 512 {
		e.Explanation = string([]rune(e.Explanation)[:512])
	}
}

func (c RefusalPenaltyConfig) CategoryEnabled(category string) bool {
	switch category {
	case "frontier_llm":
		return c.Categories.FrontierLLM
	case "reasoning_extraction":
		return c.Categories.ReasoningExtraction
	case "cyber":
		return c.Categories.Cyber
	case "bio":
		return c.Categories.Bio
	case "general_harms":
		return c.Categories.GeneralHarms
	case "unknown":
		return c.Categories.Unknown
	default:
		// Preserve new upstream category labels and count refusals even before
		// a dedicated category switch has been added to the configuration.
		return true
	}
}

// refusalPenaltyScope resolves the configured restriction to an available scope.
func refusalPenaltyScope(scope string, groupID, channelID *int64) (string, *int64) {
	switch scope {
	case "channel":
		if groupID != nil && channelID != nil {
			return "channel", channelID
		}
		if groupID != nil {
			return "group", groupID
		}
	case "group":
		if groupID != nil {
			return "group", groupID
		}
	case "all":
		return "all", nil
	}
	return "platform", nil
}
