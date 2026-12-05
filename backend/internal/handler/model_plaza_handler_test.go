//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestModelPlazaHandler_NilSettingServiceFailsClosed404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ModelPlazaHandler{} // settingService == nil → fail-closed
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/model-plaza", nil)

	h.Get(c)

	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestToModelPlazaGroupDTO_UserRateAndFieldWhitelist(t *testing.T) {
	g := service.PlazaGroup{
		ID: 2, Name: "vip", Description: "d", Platform: "anthropic",
		SubscriptionType: "standard", RateMultiplier: 1, IsExclusive: true,
		VideoRateIndependent: true, VideoRateMultiplier: 0.7,
		Models: []service.PlazaModel{{
			Name:     "claude-sonnet",
			Platform: "anthropic",
			Pricing: &service.ChannelModelPricing{
				BillingMode: service.BillingModeToken,
				InputPrice:  testPtr(3e-6),
			},
			OfficialPricing: &service.PlazaOfficialPricing{
				InputPrice:     testPtr(3e-6),
				CacheReadPrice: testPtr(3e-7),
			},
		}},
	}

	// 有专属倍率:user_rate_multiplier 序列化输出
	dto := toModelPlazaGroupDTO(&g, map[int64]float64{2: 0.5})
	raw, err := json.Marshal(dto)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))

	for _, key := range []string{
		"id", "name", "description", "platform", "subscription_type",
		"rate_multiplier", "user_rate_multiplier", "is_exclusive", "models",
		"peak_rate_enabled", "peak_start", "peak_end", "peak_rate_multiplier",
		"image_rate_independent", "image_rate_multiplier", "long_context_pricing_enabled",
		"video_rate_independent", "video_rate_multiplier",
	} {
		_, exists := decoded[key]
		require.Truef(t, exists, "plaza group DTO must expose %q", key)
	}
	require.InDelta(t, 0.5, decoded["user_rate_multiplier"].(float64), 1e-9)
	require.Equal(t, true, decoded["video_rate_independent"])
	require.Equal(t, 0.7, decoded["video_rate_multiplier"])

	// 模型条目:pricing + official_pricing 并存;official 缺失字段输出 null 而非省略
	models := decoded["models"].([]any)
	require.Len(t, models, 1)
	model := models[0].(map[string]any)
	require.Contains(t, model, "pricing")
	require.Contains(t, model, "official_pricing")
	official := model["official_pricing"].(map[string]any)
	require.Contains(t, official, "input_price")
	require.Contains(t, official, "cache_read_price")
	_, has1h := official["cache_write_1h_price"]
	require.False(t, has1h, "1h 缓存写价为 nil 时应 omitempty")
	_, hasOfficialIntervals := official["intervals"]
	require.False(t, hasOfficialIntervals, "官方无阶梯时 intervals 应 omitempty")
	_, hasBasis := model["long_context_basis"]
	require.False(t, hasBasis, "单档模型不输出 long_context_basis")
	_, hasTimePricing := model["time_pricing"]
	require.False(t, hasTimePricing, "无分时时不输出 time_pricing")

	// 无专属倍率:user_rate_multiplier 整个字段省略
	dtoNoRate := toModelPlazaGroupDTO(&g, nil)
	rawNoRate, err := json.Marshal(dtoNoRate)
	require.NoError(t, err)
	var decodedNoRate map[string]any
	require.NoError(t, json.Unmarshal(rawNoRate, &decodedNoRate))
	_, hasRate := decodedNoRate["user_rate_multiplier"]
	require.False(t, hasRate, "无专属倍率时 user_rate_multiplier 应 omitempty")
}

func TestToModelPlazaOfficialPricing_NilPassthrough(t *testing.T) {
	require.Nil(t, toModelPlazaOfficialPricing(nil))
}

func TestToModelPlazaGroupDTO_LongContextTiersAndBasis(t *testing.T) {
	maxTokens := 272000
	g := service.PlazaGroup{
		ID: 3, Name: "ladder", Platform: "openai", SubscriptionType: "standard", RateMultiplier: 1,
		LongContextPricingEnabled: true,
		Models: []service.PlazaModel{{
			Name:     "gpt-5.4",
			Platform: "openai",
			Pricing: &service.ChannelModelPricing{
				BillingMode: service.BillingModeToken,
				InputPrice:  testPtr(2.5e-6),
				Intervals: []service.PricingInterval{
					{MinTokens: 0, MaxTokens: &maxTokens, TierLabel: "≤272K", InputPrice: testPtr(2.5e-6)},
					{MinTokens: 272000, TierLabel: ">272K", InputPrice: testPtr(5e-6)},
				},
			},
			OfficialPricing: &service.PlazaOfficialPricing{
				InputPrice: testPtr(2.5e-6),
				Intervals: []service.PricingInterval{
					{MinTokens: 0, MaxTokens: &maxTokens, TierLabel: "≤272K", InputPrice: testPtr(2.5e-6)},
					{MinTokens: 272000, TierLabel: ">272K", InputPrice: testPtr(5e-6)},
				},
			},
			LongContextBasis: service.ContextPricingBasisWholeRequest,
		}},
	}

	raw, err := json.Marshal(toModelPlazaGroupDTO(&g, nil))
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, true, decoded["long_context_pricing_enabled"])

	model := decoded["models"].([]any)[0].(map[string]any)
	require.Equal(t, "whole_request", model["long_context_basis"])

	pricing := model["pricing"].(map[string]any)
	paidTiers := pricing["intervals"].([]any)
	require.Len(t, paidTiers, 2)
	require.Equal(t, ">272K", paidTiers[1].(map[string]any)["tier_label"])

	official := model["official_pricing"].(map[string]any)
	officialTiers := official["intervals"].([]any)
	require.Len(t, officialTiers, 2)
	first := officialTiers[0].(map[string]any)
	require.Equal(t, "≤272K", first["tier_label"])
	require.InDelta(t, 272000, first["max_tokens"].(float64), 0)
	require.Contains(t, first, "cache_write_price", "区间 DTO 字段齐全（nil 输出 null）")
}

func testPtr(v float64) *float64 { return &v }

func TestToModelPlazaGroupDTO_TimePricing(t *testing.T) {
	g := service.PlazaGroup{
		ID: 4, Name: "cn", Platform: "deepseek", SubscriptionType: "standard", RateMultiplier: 1,
		Models: []service.PlazaModel{{
			Name:     "deepseek-chat",
			Platform: "deepseek",
			Pricing:  &service.ChannelModelPricing{BillingMode: service.BillingModeToken, InputPrice: testPtr(0.28e-6)},
			TimePricing: &service.TimePricingSchedule{Timezone: "Asia/Shanghai", Periods: []service.TimePricingPeriod{
				{StartTime: "00:30", EndTime: "08:30", Multiplier: 0.5},
			}},
		}, {
			Name:     "deepseek-reasoner",
			Platform: "deepseek",
			Pricing:  &service.ChannelModelPricing{BillingMode: service.BillingModeToken, InputPrice: testPtr(0.56e-6)},
			TimePricing: &service.TimePricingSchedule{Timezone: "Asia/Shanghai", WeekdaysOnly: true, Periods: []service.TimePricingPeriod{
				{StartTime: "00:30", EndTime: "08:30", Multiplier: 0.5},
			}},
		}},
	}
	raw, err := json.Marshal(toModelPlazaGroupDTO(&g, nil))
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	model := decoded["models"].([]any)[0].(map[string]any)
	tp := model["time_pricing"].(map[string]any)
	require.Equal(t, "Asia/Shanghai", tp["timezone"])
	_, hasWeekdaysOnly := tp["weekdays_only"]
	require.False(t, hasWeekdaysOnly, "未开启仅工作日时字段省略")
	periods := tp["periods"].([]any)
	require.Len(t, periods, 1)
	first := periods[0].(map[string]any)
	require.Equal(t, "00:30", first["start_time"])
	require.Equal(t, "08:30", first["end_time"])
	require.InDelta(t, 0.5, first["multiplier"].(float64), 1e-12)

	weekdaysModel := decoded["models"].([]any)[1].(map[string]any)
	weekdaysTP := weekdaysModel["time_pricing"].(map[string]any)
	require.Equal(t, true, weekdaysTP["weekdays_only"])
}

type plazaVarySettingRepo struct{ service.SettingRepository }

func (plazaVarySettingRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{service.SettingKeyModelPlazaEnabled: "true"}, nil
}

type plazaVaryChannelRepo struct{ service.ChannelRepository }

func (plazaVaryChannelRepo) ListAll(context.Context) ([]service.Channel, error) { return nil, nil }

type plazaVaryGroupRepo struct{ service.GroupRepository }

func (plazaVaryGroupRepo) ListActive(context.Context) ([]service.Group, error) { return nil, nil }

func TestModelPlazaHandler_VaryKeepsCORSOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewModelPlazaHandler(
		service.NewModelPlazaService(plazaVaryGroupRepo{}, nil, nil, service.NewModelPricingResolver(nil, nil), nil),
		nil,
		service.NewSettingService(plazaVarySettingRepo{}, &config.Config{}),
	)
	r := gin.New()
	r.Use(middleware.CORS(config.CORSConfig{AllowedOrigins: []string{"https://a.example", "https://b.example"}}))
	r.GET("/api/v1/model-plaza", h.Get)

	for _, origin := range []string{"https://a.example", "https://b.example"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/model-plaza", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Accept-Language", "en")
		w := httptest.NewRecorder()

		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, origin, w.Header().Get("Access-Control-Allow-Origin"))
		// 共享缓存需同时按来源与语言区分，否则 A 来源的响应可能被复用给 B。
		require.ElementsMatch(t, []string{"Origin", "Accept-Language", "Authorization"}, w.Header().Values("Vary"))
	}
}

type plazaViewerRepo struct{ service.UserRepository }

func (plazaViewerRepo) GetByID(context.Context, int64) (*service.User, error) {
	return &service.User{ID: 7, RestrictPublicGroups: true}, nil
}

type plazaSubscriptionRepo struct {
	service.UserSubscriptionRepository
}

func (plazaSubscriptionRepo) ListActiveByUserID(context.Context, int64) ([]service.UserSubscription, error) {
	return []service.UserSubscription{{GroupID: 10}}, nil
}

type plazaRateRepo struct {
	service.UserGroupRateRepository
	rate float64
	err  error
}

func (r plazaRateRepo) GetByUserID(context.Context, int64) (map[int64]float64, error) {
	return map[int64]float64{10: r.rate}, r.err
}

type plazaViewerGroups struct{ service.GroupRepository }

func (plazaViewerGroups) ListActive(context.Context) ([]service.Group, error) {
	return []service.Group{
		{ID: 10, Platform: service.PlatformAnthropic, IsExclusive: true, RateMultiplier: 2},
		{ID: 11, Platform: service.PlatformAnthropic}, // restricted public group
	}, nil
}

type plazaViewerAccounts struct{ service.AccountRepository }

func (plazaViewerAccounts) ListSchedulableByGroupID(_ context.Context, id int64) ([]service.Account, error) {
	if id != 10 {
		return nil, errors.New("discovered an unauthorized group")
	}
	return []service.Account{{ID: 3, GroupIDs: []int64{10}, Platform: service.PlatformAnthropic, Status: service.StatusActive,
		Schedulable: true, DispatchScope: service.DispatchScopeAuthorizedOnly,
		Credentials: map[string]any{"model_mapping": map[string]any{"My-Model": "My-Model"}}}}, nil
}

func (plazaViewerAccounts) GetAccountDispatchPolicy(_ context.Context, userID, groupID int64) (*service.AccountDispatchPolicy, error) {
	if userID != 7 || groupID != 10 {
		return nil, errors.New("incorrect viewer or group")
	}
	return &service.AccountDispatchPolicy{Mode: service.AccountDispatchModeReplace, Accounts: []service.AccountDispatchGrant{
		{AccountID: 3, Origin: service.AccountDispatchOriginMember},
	}}, nil
}

func TestModelPlazaHandler_PersonalizedPriceAndVisibility(t *testing.T) {
	for _, tc := range []struct {
		name string
		rate float64
		err  error
	}{
		{"zero rate", 0, nil}, {"fractional rate", 0.0025, nil}, {"rate lookup failed", 0, errors.New("unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			apiKeys := service.NewAPIKeyService(nil, plazaViewerRepo{}, plazaViewerGroups{}, plazaSubscriptionRepo{}, plazaRateRepo{rate: tc.rate, err: tc.err}, nil, cfg)
			channels := service.NewChannelService(plazaVaryChannelRepo{}, nil, nil, nil, nil)
			plaza := service.NewModelPlazaService(plazaViewerGroups{}, plazaViewerAccounts{}, nil, service.NewModelPricingResolver(channels, service.NewBillingService(cfg, nil)), nil)
			h := NewModelPlazaHandler(plaza, apiKeys, service.NewSettingService(plazaVarySettingRepo{}, cfg))
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/model-plaza", nil)
			c.Request.Header.Set("Authorization", "Bearer viewer")
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7})
			h.Get(c)
			if tc.err != nil {
				require.GreaterOrEqual(t, w.Code, 500, w.Body.String())
				require.NotContains(t, w.Body.String(), "rate_multiplier")
				return
			}
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body struct {
				Data modelPlazaResponse `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.Len(t, body.Data.Groups, 1)
			g := body.Data.Groups[0]
			require.Equal(t, int64(10), g.ID)
			require.Equal(t, 2.0, g.RateMultiplier)
			require.NotNil(t, g.UserRateMultiplier)
			require.Equal(t, tc.rate, *g.UserRateMultiplier)
			require.Len(t, g.Models, 1)
			require.Equal(t, "My-Model", g.Models[0].Name)
			require.Contains(t, w.Header().Get("Cache-Control"), "no-store")
		})
	}
}

type plazaRoutePriceAccounts struct{ service.AccountRepository }

func (plazaRoutePriceAccounts) GetAccountDispatchPolicy(context.Context, int64, int64) (*service.AccountDispatchPolicy, error) {
	return nil, nil
}

func (plazaRoutePriceAccounts) ListSchedulableByGroupID(_ context.Context, id int64) ([]service.Account, error) {
	var accounts []service.Account
	for i, target := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-6"} {
		accounts = append(accounts, service.Account{
			ID: int64(i + 1), GroupIDs: []int64{id}, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true,
			Credentials: map[string]any{"model_mapping": map[string]any{"TeamChat": target}},
		})
	}
	return []service.Account{accounts[1], accounts[2], accounts[0]}, nil
}

func TestModelPlazaQuotesAllDistinctAuthorizedRoutePrices(t *testing.T) {
	cfg := &config.Config{}
	channels := service.NewChannelService(plazaVaryChannelRepo{}, nil, nil, nil, nil)
	plaza := service.NewModelPlazaService(plazaViewerGroups{}, plazaRoutePriceAccounts{}, nil,
		service.NewModelPricingResolver(channels, service.NewBillingService(cfg, nil)), nil)
	groups, err := plaza.ListGroups(context.Background(), service.PlazaViewer{
		UserID: 7, RestrictPublicGroups: true, AllowedGroups: map[int64]struct{}{10: {}},
	})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	raw, err := json.Marshal(toModelPlazaGroupDTO(&groups[0], map[int64]float64{10: 0.25}))
	require.NoError(t, err)
	var group struct {
		UserRate float64 `json:"user_rate_multiplier"`
		Models   []struct {
			Name         string `json:"name"`
			PriceOptions []struct {
				Pricing *userSupportedModelPricing `json:"pricing"`
			} `json:"price_options"`
		} `json:"models"`
	}
	require.NoError(t, json.Unmarshal(raw, &group))
	require.Len(t, group.Models, 1)
	require.Equal(t, "TeamChat", group.Models[0].Name)
	require.Equal(t, 0.25, group.UserRate)
	var prices []float64
	for _, quote := range group.Models[0].PriceOptions {
		require.NotNil(t, quote.Pricing)
		require.NotNil(t, quote.Pricing.InputPrice)
		prices = append(prices, *quote.Pricing.InputPrice)
	}
	require.Equal(t, []float64{5e-6, 3e-6}, prices)
	require.NotContains(t, string(raw), "model_mapping")
	require.NotContains(t, string(raw), "claude-opus-4-6")
}

func TestModelPlazaMergesCardsWithTheSamePublicQuote(t *testing.T) {
	price := 0.12
	group := service.PlazaGroup{ID: 10}
	for _, id := range []int64{100, 200} {
		group.Models = append(group.Models, service.PlazaModel{
			Name: "TeamImage", Platform: service.PlatformOpenAI,
			Pricing: &service.ChannelModelPricing{ID: id, BillingMode: service.BillingModeImage, PerRequestPrice: &price},
		})
	}
	models := toModelPlazaGroupDTO(&group, nil).Models
	require.Len(t, models, 1)
	require.Empty(t, models[0].PriceOptions)
	require.NotNil(t, models[0].Pricing)
	require.Equal(t, &price, models[0].Pricing.PerRequestPrice)
}

func TestPlazaVideoQuoteKeepsDifferentUnitsForTheSamePrice(t *testing.T) {
	quote := service.PlazaModel{Name: "StudioVideo", Platform: service.PlatformGrok,
		Pricing: &service.ChannelModelPricing{BillingMode: service.BillingModeVideo, PerRequestPrice: new(0.12)}}
	perVideo := quote
	perVideo.PerVideoTiers = []string{"480p"}
	models := toModelPlazaModels([]service.PlazaModel{quote, perVideo})
	require.Len(t, models, 1)
	require.Len(t, models[0].PriceOptions, 2)
	encoded, err := json.Marshal(models[0].PriceOptions)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"per_video_tiers":["480p"]`)
}
