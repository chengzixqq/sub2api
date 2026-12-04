//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestClaudeRefusalGatewayFormats(t *testing.T) {
	s := &OpenAIGatewayService{}
	const sse = `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":8,"output_tokens":1}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":%s,"explanation":"example"}},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`
	for _, category := range []string{"frontier_llm", "reasoning_extraction", "cyber", "bio", "general_harms", "unknown"} {
		categoryJSON, err := json.Marshal(category)
		require.NoError(t, err)
		if category == "unknown" {
			categoryJSON = []byte("null")
		}
		for _, stream := range []bool{false, true} {
			for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", category, path, stream), func(t *testing.T) {
					body := fmt.Sprintf(sse, categoryJSON)
					if path == "/v1/messages" && !stream {
						body = fmt.Sprintf(`{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"test","stop_reason":"refusal","stop_details":{"type":"refusal","category":%s},"usage":{"input_tokens":8,"output_tokens":2}}`, categoryJSON)
					}
					resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
					c := adaptiveProtocolTestContext(path, []byte("{}"))
					var result *OpenAIForwardResult
					var err error
					switch path {
					case "/v1/messages":
						if stream {
							result, err = s.handleNativeAnthropicStreamingResponse(t.Context(), resp, c, &Account{}, "test", "test", "test", nil, time.Now())
						} else {
							result, err = s.handleNativeAnthropicBufferedResponse(t.Context(), resp, c, &Account{}, "test", "test", "test", nil, time.Now())
						}
					case "/v1/chat/completions":
						if stream {
							result, err = s.handleCCStreamingFromNativeAnthropic(resp, c, "test", "test", "test", nil, time.Now())
						} else {
							result, err = s.handleCCBufferedFromNativeAnthropic(resp, c, "test", "test", "test", nil, time.Now())
						}
					case "/v1/responses":
						if stream {
							result, err = s.handleResponsesStreamingFromNativeAnthropic(resp, c, "test", "test", "test", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						} else {
							result, err = s.handleResponsesBufferedFromNativeAnthropic(resp, c, "test", "test", "test", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
						}
					}
					require.NoError(t, err)
					require.True(t, result.IsClaudeRefusal())
					_, got := ClaudeRefusal(result.Usage.StopReason, result.Usage.StopDetails)
					require.Equal(t, category, got)
					require.Equal(t, 8, result.Usage.InputTokens)
					require.Equal(t, 2, result.Usage.OutputTokens)
				})
			}
		}
	}
	raw := `{"type":"response","output":[{"type":"refusal","refusal":"example"}],"usage":{"input_tokens":8,"output_tokens":2}}`
	native, ok := extractOpenAIUsageFromJSONBytes([]byte(raw))
	require.True(t, ok)
	require.False(t, (&OpenAIForwardResult{Usage: native}).IsClaudeRefusal())
}

type refusalLookupFixture struct {
	RefusalPenaltyStore
	blocks []RefusalBlock
	err    error
	reads  int
}

func (r *refusalLookupFixture) ActiveBlocks(context.Context, int64) ([]RefusalBlock, error) {
	r.reads++
	return r.blocks, r.err
}

func TestRefusalScopeEnforcement(t *testing.T) {
	group, channel := int64(10), int64(1)
	other := int64(99)
	repo := makeStandardRepo(Channel{ID: channel, Status: StatusActive, GroupIDs: []int64{group}}, map[int64]string{group: "anthropic"})
	store := &refusalLookupFixture{}
	s := NewRefusalPenaltyService(store, nil, newTestChannelService(repo))
	cfg := DefaultRefusalPenaltyConfig()
	s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
	key := &APIKey{UserID: 1, GroupID: &group}
	end := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		scope    string
		id       *int64
		platform string
		want     bool
	}{
		{"group", &group, "", true}, {"group", &other, "", false}, {"channel", &channel, "", true}, {"channel", &other, "", false},
		{"platform", nil, "anthropic", true}, {"platform", nil, "openai", false}, {"all", nil, "", true},
	} {
		store.blocks = []RefusalBlock{{Kind: "block", ScopeType: tc.scope, ScopeID: tc.id, Platform: tc.platform, EndsAt: end}}
		require.Equal(t, tc.want, !s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	}
	key.User = &User{Role: RoleAdmin}
	require.True(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	key.User = nil
	cfg.ExemptUserIDs = []int64{1}
	s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
	require.True(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	cfg.ExemptUserIDs = nil
	cfg.Enabled = false
	s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
	require.True(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	store.err = errors.New("cache and database unavailable")
	require.True(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	require.Equal(t, uint64(1), s.failOpen.Load())
}

func TestRefusalDisableModerationReclaimsAlreadyDisabledUser(t *testing.T) {
	cfg := defaultContentModerationConfig()
	cfg.BanThreshold = 1
	userRepo := &contentModerationTestUserRepo{user: &User{ID: 1, Role: RoleUser, Status: StatusDisabled}}
	svc := NewContentModerationService(nil, &contentModerationTestRepo{}, nil, nil, userRepo, nil, nil, nil)
	log := newContentModerationFlaggedLog(1)
	require.False(t, svc.applyFlaggedAccountSideEffects(t.Context(), cfg, log))
	require.True(t, log.AutoBanned)
	require.Len(t, userRepo.updated, 1, "Threshold crossing must claim the status row even when it is already disabled")
}

type refusalEventRecorder struct {
	RefusalPenaltyStore
	events []RefusalEventInput
}

func (r *refusalEventRecorder) Observe(_ context.Context, e RefusalEventInput, _ RefusalPenaltyConfig) error {
	r.events = append(r.events, e)
	return nil
}

func TestRefusalBillingHooks(t *testing.T) {
	for _, openAI := range []bool{false, true} {
		records := &refusalEventRecorder{}
		p := NewRefusalPenaltyService(records, nil, nil)
		p.configs.SetDefault(SettingKeyRefusalPenaltyConfig, DefaultRefusalPenaltyConfig())
		logs := &openAIRecordUsageLogRepoStub{inserted: true}
		billing := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
		key := &APIKey{ID: 11, UserID: 22}
		user := &User{ID: 22}
		account := &Account{ID: 33, Type: AccountTypeAPIKey}
		upstream := parseClaudeUsageFromResponseBody([]byte(`{"type":"message","stop_reason":"refusal","usage":{"input_tokens":8,"output_tokens":2}}`))
		if openAI {
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			svc.SetRefusalPenaltyService(p)
			require.NoError(t, svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: "upstream", Model: "gpt-5.1", Usage: claudeUsageToOpenAIUsage(upstream)}, APIKey: key, User: user, Account: account, InboundEndpoint: "/v1/chat/completions"}))
		} else {
			svc := newGatewayRecordUsageServiceWithBillingRepoForTest(logs, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
			svc.SetRefusalPenaltyService(p)
			require.NoError(t, svc.RecordUsage(t.Context(), &RecordUsageInput{Result: &ForwardResult{RequestID: "upstream", Model: "claude-sonnet-4", Usage: *upstream}, APIKey: key, User: user, Account: account, InboundEndpoint: "/v1/messages"}))
		}
		require.Equal(t, 1, billing.calls)
		require.Equal(t, 8, logs.lastLog.InputTokens)
		require.Equal(t, 2, logs.lastLog.OutputTokens)
		require.Len(t, records.events, 1)
		e := records.events[0]
		require.Equal(t, "upstream", e.RequestID)
		require.Equal(t, "unknown", e.Category)
		require.Equal(t, "platform", e.ScopeType)
		require.Equal(t, "anthropic", e.Platform)
		require.Equal(t, key.UserID, e.UserID)
	}
}

func TestRefusalObservationBoundsDecisionAndAuditFields(t *testing.T) {
	records := &refusalEventRecorder{}
	p := NewRefusalPenaltyService(records, nil, nil)
	p.configs.SetDefault(SettingKeyRefusalPenaltyConfig, DefaultRefusalPenaltyConfig())
	long := strings.Repeat("界", 1500)
	p.Observe(t.Context(), &APIKey{UserID: 1, ID: 2}, &Account{ID: 3}, "refusal", &ClaudeStopDetails{Category: long, Explanation: long}, long, long, long, long, long, long, time.Time{})
	require.Len(t, records.events, 1)
	e := records.events[0]
	for _, tc := range []struct {
		value string
		limit int
	}{
		{e.Platform, 64}, {e.Model, 256}, {e.RequestID, 256}, {e.Category, 64},
		{e.InboundEndpoint, 512}, {e.ClientIP, 64}, {e.UserAgent, 512},
	} {
		require.NotEmpty(t, tc.value)
		require.LessOrEqual(t, len(tc.value), tc.limit)
		require.True(t, utf8.ValidString(tc.value))
	}
	require.Equal(t, strings.Repeat("界", 512), e.Explanation)
}

type legacyRefusalSettings struct {
	SettingRepository
	raw   string
	reads int
}

func (s *legacyRefusalSettings) GetValue(context.Context, string) (string, error) {
	s.reads++
	return s.raw, nil
}

func (s *legacyRefusalSettings) Set(_ context.Context, _ string, value string) error {
	s.raw = value
	return nil
}

func TestRefusalLegacyConfigDefaultsAndCache(t *testing.T) {
	settings := &legacyRefusalSettings{raw: `{"enabled":true,"block_scope":"channel","block_durations_minutes":[5,10,15,30,60],"disable_after_strikes":5,"disable_hours":24,"count_window_hours":24,"categories":{"frontier_llm":true,"reasoning_extraction":true,"cyber":true,"bio":true,"general_harms":true,"unknown":true},"exempt_user_ids":[]}`}
	store := &refusalLookupFixture{blocks: []RefusalBlock{{ScopeType: "all", EndsAt: time.Now().Add(time.Hour)}}}
	s := NewRefusalPenaltyService(store, settings, nil)
	cfg, err := s.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, DefaultRefusalPenaltyConfig(), cfg)
	_, err = s.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, settings.reads)
	for range 2 {
		require.False(t, s.BlockUntil(t.Context(), &APIKey{UserID: 1}, "anthropic").IsZero())
	}
	require.Equal(t, 1, settings.reads)
	require.Equal(t, 2, store.reads)
}

func TestRefusalLegacyExemptIDsRemainEffective(t *testing.T) {
	cfg := DefaultRefusalPenaltyConfig()
	for id := int64(1); id <= 1001; id++ {
		cfg.ExemptUserIDs = append(cfg.ExemptUserIDs, id)
	}
	cfg.ExemptUserIDs = append(cfg.ExemptUserIDs, 1)
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	delete(fields, "group_mode")
	delete(fields, "group_ids")
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	settings := &legacyRefusalSettings{raw: string(raw)}
	s := NewRefusalPenaltyService(nil, settings, nil)
	loaded, err := s.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, cfg.ExemptUserIDs, loaded.ExemptUserIDs)
	require.Error(t, loaded.Validate())
}

func TestRefusalBlockGroupModesUseCachedConfig(t *testing.T) {
	one, two := int64(1), int64(2)
	store := &refusalLookupFixture{blocks: []RefusalBlock{{ScopeType: "all", EndsAt: time.Now().Add(time.Hour)}}}
	s := NewRefusalPenaltyService(store, nil, nil)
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
		s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
		got := s.BlockUntil(t.Context(), &APIKey{UserID: 1, GroupID: tc.group}, "anthropic")
		require.Equal(t, tc.want, !got.IsZero(), "%s", tc.mode)
	}
}

func TestRefusalBlockUsesUpdatedGroupSettings(t *testing.T) {
	cfg := DefaultRefusalPenaltyConfig()
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	settings := &legacyRefusalSettings{raw: string(raw)}
	store := &refusalLookupFixture{blocks: []RefusalBlock{{ScopeType: "all", EndsAt: time.Now().Add(time.Hour)}}}
	s := NewRefusalPenaltyService(store, settings, nil)
	groupID := int64(1)
	key := &APIKey{UserID: 1, GroupID: &groupID}
	require.False(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	cfg.GroupMode, cfg.GroupIDs = "exclude", []int64{groupID}
	require.NoError(t, s.SaveConfig(t.Context(), cfg))
	require.True(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	cfg.GroupMode, cfg.GroupIDs = "include", []int64{groupID}
	require.NoError(t, s.SaveConfig(t.Context(), cfg))
	require.False(t, s.BlockUntil(t.Context(), key, "anthropic").IsZero())
	require.Equal(t, 3, settings.reads)
}

func TestRefusalSaveMinuteCompatibility(t *testing.T) {
	for _, minutes := range []int{1, 60, 61, 525600} {
		settings := &legacyRefusalSettings{}
		s := NewRefusalPenaltyService(nil, settings, nil)
		cfg := DefaultRefusalPenaltyConfig()
		cfg.DisableMinutes, cfg.CountWindowMinutes = minutes, minutes
		cfg.DisableHours, cfg.CountWindowHours = 9999, 9999
		require.NoError(t, s.SaveConfig(t.Context(), cfg))
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(settings.raw), &fields))
		require.Equal(t, float64((minutes+59)/60), fields["disable_hours"])
		require.Equal(t, float64((minutes+59)/60), fields["count_window_hours"])
		var saved RefusalPenaltyConfig
		require.NoError(t, json.Unmarshal([]byte(settings.raw), &saved))
		require.Equal(t, (minutes+59)/60, saved.DisableHours)
		require.Equal(t, (minutes+59)/60, saved.CountWindowHours)
		require.Equal(t, minutes, saved.DisableMinutes)
		loaded, err := s.Config(t.Context())
		require.NoError(t, err)
		require.Equal(t, saved, loaded)
	}
}

func TestRefusalRestrictionDisablePrecedence(t *testing.T) {
	end := time.Now().Add(time.Hour)
	for _, reverse := range []bool{false, true} {
		blocks := []RefusalBlock{{Kind: "block", ScopeType: "all", EndsAt: end}, {Kind: "disable", ScopeType: "all", EndsAt: end.Add(-time.Minute)}}
		if reverse {
			blocks[0], blocks[1] = blocks[1], blocks[0]
		}
		s := NewRefusalPenaltyService(&refusalLookupFixture{blocks: blocks}, nil, nil)
		s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, DefaultRefusalPenaltyConfig())
		restriction := s.Restriction(t.Context(), &APIKey{UserID: 101}, "anthropic")
		require.Equal(t, "disable", restriction.Kind)
		require.Equal(t, end, restriction.EndsAt)
	}
}

func TestRefusalObserveUsesUserScope(t *testing.T) {
	records := &refusalEventRecorder{}
	s := NewRefusalPenaltyService(records, nil, nil)
	cfg := DefaultRefusalPenaltyConfig()
	rule := cfg.DefaultRule()
	rule.BlockScope = "all"
	cfg.UserPolicies = []RefusalUserPolicy{{ID: "fictional", UserIDs: []int64{101}, RefusalPenaltyRule: rule}}
	s.configs.SetDefault(SettingKeyRefusalPenaltyConfig, cfg)
	for _, user := range []int64{101, 102} {
		s.Observe(t.Context(), &APIKey{ID: user, UserID: user}, &Account{ID: 103}, "refusal", nil, "test", "model", "anthropic", "/v1/messages", "", "", time.Time{})
	}
	require.Len(t, records.events, 2)
	require.Equal(t, "all", records.events[0].ScopeType)
	require.Equal(t, "platform", records.events[1].ScopeType)
}
