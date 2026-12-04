package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRefusalPenaltyConfigDefaultsAndValidation(t *testing.T) {
	cfg := DefaultRefusalPenaltyConfig()
	require.True(t, cfg.Enabled)
	require.Equal(t, "channel", cfg.BlockScope)
	require.Equal(t, []int{5, 10, 15, 30, 60}, cfg.BlockDurationsMinutes)
	require.Equal(t, 5, cfg.DisableAfterStrikes)
	require.Equal(t, 24, cfg.DisableHours)
	require.Equal(t, 24, cfg.CountWindowHours)
	require.NoError(t, cfg.Validate())

	for _, mutate := range []func(*RefusalPenaltyConfig){
		func(c *RefusalPenaltyConfig) { c.BlockScope = "invalid" },
		func(c *RefusalPenaltyConfig) { c.BlockDurationsMinutes = nil },
		func(c *RefusalPenaltyConfig) { c.BlockDurationsMinutes = []int{0} },
		func(c *RefusalPenaltyConfig) { c.DisableAfterStrikes = 0 },
		func(c *RefusalPenaltyConfig) { c.DisableHours = 8761 },
		func(c *RefusalPenaltyConfig) { c.CountWindowHours = 0 },
	} {
		invalid := DefaultRefusalPenaltyConfig()
		mutate(&invalid)
		require.Error(t, invalid.Validate())
	}
}

func TestClaudeRefusalRecognitionAndCategory(t *testing.T) {
	cases := []struct {
		reason   string
		details  *ClaudeStopDetails
		refusal  bool
		category string
	}{
		{"refusal", nil, true, "unknown"},
		{"end_turn", &ClaudeStopDetails{Type: "refusal", Category: "cyber"}, true, "cyber"},
		{"", &ClaudeStopDetails{Type: "refusal", Category: "frontier_llm"}, true, "frontier_llm"},
		{"", &ClaudeStopDetails{Type: "refusal", Category: "reasoning_extraction"}, true, "reasoning_extraction"},
		{"", &ClaudeStopDetails{Type: "refusal", Category: "bio"}, true, "bio"},
		{"", &ClaudeStopDetails{Type: "refusal", Category: "general_harms"}, true, "general_harms"},
		{"end_turn", nil, false, ""},
	}
	for _, tc := range cases {
		got, category := ClaudeRefusal(tc.reason, tc.details)
		require.Equal(t, tc.refusal, got)
		require.Equal(t, tc.category, category)
	}
}

func TestRefusalPenaltyNextAction(t *testing.T) {
	cfg := DefaultRefusalPenaltyConfig()
	for i, minutes := range []int{5, 10, 15, 30, 60} {
		kind, duration := cfg.ActionForStrike(i + 1)
		require.Equal(t, "block", kind)
		require.Equal(t, time.Duration(minutes)*time.Minute, duration)
	}
	kind, duration := cfg.ActionForStrike(6)
	require.Equal(t, "disable", kind)
	require.Equal(t, 24*time.Hour, duration)
	cfg.BlockDurationsMinutes = []int{2}
	kind, duration = cfg.ActionForStrike(5)
	require.Equal(t, "block", kind)
	require.Equal(t, 2*time.Minute, duration)
}

func TestRefusalPenaltyCategorySettings(t *testing.T) {
	cfg := DefaultRefusalPenaltyConfig()
	categories := []string{"frontier_llm", "reasoning_extraction", "cyber", "bio", "general_harms", "unknown"}
	for _, category := range categories {
		require.True(t, cfg.CategoryEnabled(category), category)
	}
	require.True(t, cfg.CategoryEnabled("future_category"))
	cfg.Categories.Cyber = false
	require.False(t, cfg.CategoryEnabled("cyber"))
	require.True(t, cfg.CategoryEnabled("bio"))
}

func TestRefusalPenaltyScope(t *testing.T) {
	groupID, channelID := int64(11), int64(22)
	cases := []struct {
		scope   string
		group   *int64
		channel *int64
		want    string
		wantID  *int64
	}{
		{"group", &groupID, &channelID, "group", &groupID},
		{"channel", &groupID, &channelID, "channel", &channelID},
		{"channel", &groupID, nil, "group", &groupID},
		{"platform", &groupID, &channelID, "platform", nil},
		{"all", &groupID, &channelID, "all", nil},
		{"group", nil, nil, "platform", nil},
		{"channel", nil, nil, "platform", nil},
		{"channel", nil, &channelID, "platform", nil},
	}
	for _, tc := range cases {
		got, gotID := refusalPenaltyScope(tc.scope, tc.group, tc.channel)
		require.Equal(t, tc.want, got)
		require.Equal(t, tc.wantID, gotID)
	}
	got, gotID := refusalPenaltyScope("platform", nil, nil)
	require.Equal(t, "platform", got)
	require.Nil(t, gotID)
}

func TestRefusalPenaltyGroupSelectionAndValidation(t *testing.T) {
	one, two := int64(1), int64(2)
	for _, tc := range []struct {
		mode  string
		group *int64
		want  bool
	}{
		{"all", &one, true}, {"all", &two, true}, {"all", nil, true},
		{"include", &one, true}, {"include", &two, false}, {"include", nil, false},
		{"exclude", &one, false}, {"exclude", &two, true}, {"exclude", nil, true},
	} {
		cfg := DefaultRefusalPenaltyConfig()
		cfg.GroupMode = tc.mode
		if tc.mode != "all" {
			cfg.GroupIDs = []int64{one}
		}
		require.Equal(t, tc.want, cfg.GroupEnabled(tc.group), "%s", tc.mode)
	}
	for _, mutate := range []func(*RefusalPenaltyConfig){
		func(c *RefusalPenaltyConfig) { c.GroupMode = "invalid" },
		func(c *RefusalPenaltyConfig) { c.GroupMode = "include" },
		func(c *RefusalPenaltyConfig) { c.GroupMode = "exclude"; c.GroupIDs = []int64{0} },
		func(c *RefusalPenaltyConfig) { c.GroupMode = "include"; c.GroupIDs = []int64{1, 1} },
		func(c *RefusalPenaltyConfig) { c.GroupMode = "include"; c.GroupIDs = make([]int64, 501) },
		func(c *RefusalPenaltyConfig) { c.ExemptUserIDs = []int64{0} },
		func(c *RefusalPenaltyConfig) { c.ExemptUserIDs = []int64{1, 1} },
		func(c *RefusalPenaltyConfig) { c.ExemptUserIDs = make([]int64, 1001) },
	} {
		cfg := DefaultRefusalPenaltyConfig()
		mutate(&cfg)
		require.Error(t, cfg.Validate())
	}
}
