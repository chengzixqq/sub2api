package service

import (
	"encoding/json"
	"fmt"
	"strings"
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
		func(c *RefusalPenaltyConfig) { c.DisableMinutes = 525601 },
		func(c *RefusalPenaltyConfig) { c.CountWindowMinutes = 0 },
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

func TestRefusalMinuteRulesJSON(t *testing.T) {
	var cfg RefusalPenaltyConfig
	require.NoError(t, json.Unmarshal([]byte(`{"disable_hours":2,"count_window_hours":3}`), &cfg))
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Equal(t, float64(120), fields["disable_minutes"])
	require.Equal(t, float64(180), fields["count_window_minutes"])
	require.Equal(t, "ladder", fields["block_mode"])
	require.Equal(t, true, fields["disable_enabled"])
	require.Equal(t, []any{}, fields["user_policies"])
}

func TestRefusalLegacyHoursRejectOverflow(t *testing.T) {
	// These hours wrap to a small positive minute value if multiplied first.
	overflowHours := ^uint(0)/60 + 1
	for _, field := range []string{"disable_hours", "count_window_hours"} {
		var cfg RefusalPenaltyConfig
		err := json.Unmarshal([]byte(fmt.Sprintf(`{%q:%d}`, field, overflowHours)), &cfg)
		require.Error(t, err)
	}
}

func TestRefusalMinuteRulesValidationAndActions(t *testing.T) {
	for _, tc := range []struct {
		patch string
		valid bool
	}{
		{`{"block_mode":"fixed","block_durations_minutes":[1]}`, true},
		{`{"block_mode":"fixed","block_durations_minutes":[]}`, false},
		{`{"block_mode":"fixed","block_durations_minutes":[1,2]}`, false},
		{`{"block_mode":"invalid"}`, false},
		{`{"block_durations_minutes":[1,10080]}`, true},
		{`{"block_durations_minutes":[0]}`, false},
		{`{"block_durations_minutes":[10081]}`, false},
		{`{"disable_minutes":1,"count_window_minutes":525600}`, true},
		{`{"disable_minutes":525600,"count_window_minutes":1}`, true},
		{`{"disable_minutes":-1}`, false},
		{`{"disable_minutes":0}`, false},
		{`{"disable_minutes":525601}`, false},
		{`{"count_window_minutes":-1}`, false},
		{`{"count_window_minutes":0}`, false},
		{`{"count_window_minutes":525601}`, false},
		{`{"disable_after_strikes":100}`, true},
		{`{"disable_after_strikes":101}`, false},
		{`{"disable_enabled":false,"disable_after_strikes":0}`, false},
	} {
		cfg := DefaultRefusalPenaltyConfig()
		require.NoError(t, json.Unmarshal([]byte(tc.patch), &cfg))
		require.Equal(t, tc.valid, cfg.Validate() == nil, tc.patch)
	}
	for _, mode := range []string{"fixed", "ladder"} {
		cfg := DefaultRefusalPenaltyConfig()
		patch := fmt.Sprintf(`{"block_mode":%q,"disable_enabled":false,"block_durations_minutes":[7]}`, mode)
		require.NoError(t, json.Unmarshal([]byte(patch), &cfg))
		for _, strike := range []int{1, 5, 6, 1000} {
			kind, duration := cfg.ActionForStrike(strike)
			require.Equal(t, "block", kind)
			require.Equal(t, 7*time.Minute, duration)
		}
	}
	cfg := DefaultRefusalPenaltyConfig()
	cfg.DisableEnabled = false
	cfg.BlockDurationsMinutes = []int{2, 4, 8}
	for _, strike := range []int{3, 4, 1000} {
		kind, duration := cfg.ActionForStrike(strike)
		require.Equal(t, "block", kind)
		require.Equal(t, 8*time.Minute, duration)
	}
}

func TestRefusalUserPolicyValidation(t *testing.T) {
	policy := RefusalUserPolicy{ID: "fictional_policy-1", UserIDs: []int64{101}, RefusalPenaltyRule: DefaultRefusalPenaltyConfig().DefaultRule()}
	for _, tc := range []struct {
		name   string
		mutate func(*RefusalPenaltyConfig)
		valid  bool
	}{
		{"valid", func(*RefusalPenaltyConfig) {}, true},
		{"maximum id and name", func(c *RefusalPenaltyConfig) {
			c.UserPolicies[0].ID = strings.Repeat("a", 64)
			c.UserPolicies[0].Name = strings.Repeat("界", 64)
		}, true},
		{"empty id", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].ID = "" }, false},
		{"long id", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].ID = strings.Repeat("a", 65) }, false},
		{"invalid id", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].ID = "a.b" }, false},
		{"long name", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].Name = strings.Repeat("界", 65) }, false},
		{"empty users", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].UserIDs = nil }, false},
		{"nonpositive user", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].UserIDs = []int64{0} }, false},
		{"duplicate user", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].UserIDs = []int64{101, 101} }, false},
		{"exempt overlap", func(c *RefusalPenaltyConfig) { c.ExemptUserIDs = []int64{101} }, false},
		{"duplicate id", func(c *RefusalPenaltyConfig) {
			p := policy
			p.UserIDs = []int64{102}
			c.UserPolicies = append(c.UserPolicies, p)
		}, false},
		{"cross policy user", func(c *RefusalPenaltyConfig) {
			p := policy
			p.ID = "second"
			c.UserPolicies = append(c.UserPolicies, p)
		}, false},
		{"maximum users", func(c *RefusalPenaltyConfig) {
			c.UserPolicies[0].UserIDs = make([]int64, 1000)
			for i := range c.UserPolicies[0].UserIDs {
				c.UserPolicies[0].UserIDs[i] = int64(i + 1)
			}
		}, true},
		{"too many users", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].UserIDs = make([]int64, 1001) }, false},
		{"maximum policies", func(c *RefusalPenaltyConfig) {
			c.UserPolicies = nil
			for i := range 50 {
				p := policy
				p.ID = fmt.Sprintf("fictional_%d", i)
				p.UserIDs = []int64{int64(i + 1)}
				c.UserPolicies = append(c.UserPolicies, p)
			}
		}, true},
		{"too many policies", func(c *RefusalPenaltyConfig) { c.UserPolicies = make([]RefusalUserPolicy, 51) }, false},
		{"invalid rule", func(c *RefusalPenaltyConfig) { c.UserPolicies[0].CountWindowMinutes = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultRefusalPenaltyConfig()
			cfg.UserPolicies = []RefusalUserPolicy{policy}
			tc.mutate(&cfg)
			err := cfg.Validate()
			require.Equal(t, tc.valid, err == nil, "%v", err)
			if strings.Contains(tc.name, "overlap") || strings.Contains(tc.name, "duplicate user") || tc.name == "cross policy user" {
				require.ErrorContains(t, err, "101")
			}
		})
	}
}
