package handler

import (
	"reflect"
	"slices"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// ModelPlazaHandler 处理「模型广场」查询。
//
// 广场路由挂 OptionalJWT 中间件：匿名可访问（除非 require_auth 开启），带 token 则
// 识别用户。可见性规则（橱窗语义，与「可用渠道」的可绑定语义不同）：
//   - 匿名：仅非专属分组（订阅型照常展示）；
//   - 登录：非专属分组 + user_allowed_groups 授权或持有有效订阅的专属分组；
//     若该用户开启了公开分组限制，则公开分组同样需要落在授权集合内。
type ModelPlazaHandler struct {
	plazaService   *service.ModelPlazaService
	apiKeyService  *service.APIKeyService
	settingService *service.SettingService
}

// NewModelPlazaHandler 创建模型广场 handler。
func NewModelPlazaHandler(
	plazaService *service.ModelPlazaService,
	apiKeyService *service.APIKeyService,
	settingService *service.SettingService,
) *ModelPlazaHandler {
	return &ModelPlazaHandler{
		plazaService:   plazaService,
		apiKeyService:  apiKeyService,
		settingService: settingService,
	}
}

// modelPlazaOfficialPricing 官方参考价（USD per token，与计费目录同源）。
type modelPlazaOfficialPricing struct {
	InputPrice         *float64 `json:"input_price"`
	OutputPrice        *float64 `json:"output_price"`
	CacheWritePrice    *float64 `json:"cache_write_price"`
	CacheWrite1hPrice  *float64 `json:"cache_write_1h_price,omitempty"`
	CacheWrite12hPrice *float64 `json:"cache_write_12h_price,omitempty"`
	CacheReadPrice     *float64 `json:"cache_read_price"`
	// Intervals 官方长上下文阶梯，仅多档模型给出。
	Intervals []userPricingIntervalDTO `json:"intervals,omitempty"`
}

// modelPlazaTimePricingPeriod 分时倍率时段（配置时区当天 [start, end)）。
type modelPlazaTimePricingPeriod struct {
	StartTime  string  `json:"start_time"`
	EndTime    string  `json:"end_time"`
	Multiplier float64 `json:"multiplier"`
}

// modelPlazaTimePricing 计费会生效的分时倍率（仅倍率 ≠ 1 的时段）。
// WeekdaysOnly 为 true 时时段仅周一至周五生效，周末整天按标准价计费。
type modelPlazaTimePricing struct {
	Timezone     string                        `json:"timezone"`
	WeekdaysOnly bool                          `json:"weekdays_only,omitempty"`
	Periods      []modelPlazaTimePricingPeriod `json:"periods"`
}

// modelPlazaModel 广场模型条目：实收口径展示定价（白名单形态）+ 官方参考价。
type modelPlazaModel struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	modelPlazaQuote
	PriceOptions []modelPlazaQuote `json:"price_options,omitempty"`
}

type modelPlazaQuote struct {
	Pricing         *userSupportedModelPricing `json:"pricing"`
	OfficialPricing *modelPlazaOfficialPricing `json:"official_pricing"`
	// LongContextBasis 多档时的计价基准："whole_request"（整单按档）| "marginal"（仅超出部分）。
	LongContextBasis string `json:"long_context_basis,omitempty"`
	// TimePricing 分时倍率时段，落在时段内的请求整单乘倍率；无分时省略。
	TimePricing   *modelPlazaTimePricing `json:"time_pricing,omitempty"`
	PerVideoTiers []string               `json:"per_video_tiers,omitempty"`
}

// modelPlazaGroup 广场分组条目（白名单字段）。
type modelPlazaGroup struct {
	ID                 int64    `json:"id"`
	Name               string   `json:"name"`
	Description        string   `json:"description"`
	Platform           string   `json:"platform"`
	SubscriptionType   string   `json:"subscription_type"`
	RateMultiplier     float64  `json:"rate_multiplier"`
	UserRateMultiplier *float64 `json:"user_rate_multiplier,omitempty"`
	PeakRateEnabled    bool     `json:"peak_rate_enabled"`
	PeakStart          string   `json:"peak_start"`
	PeakEnd            string   `json:"peak_end"`
	PeakRateMultiplier float64  `json:"peak_rate_multiplier"`
	IsExclusive        bool     `json:"is_exclusive"`
	// 生图独立倍率：为 true 时图片计费模型的实付倍率取 ImageRateMultiplier，
	// 不取分组/用户专属倍率。
	ImageRateIndependent bool    `json:"image_rate_independent"`
	ImageRateMultiplier  float64 `json:"image_rate_multiplier"`
	VideoRateIndependent bool    `json:"video_rate_independent"`
	VideoRateMultiplier  float64 `json:"video_rate_multiplier"`
	// 分组级长上下文开关。各线路实际生效的档位由对应报价给出。
	LongContextPricingEnabled bool              `json:"long_context_pricing_enabled"`
	Models                    []modelPlazaModel `json:"models"`
}

// modelPlazaResponse 广场页响应。
type modelPlazaResponse struct {
	Description string            `json:"description"`
	Groups      []modelPlazaGroup `json:"groups"`
}

// Get 返回模型广场数据。
// GET /api/v1/model-plaza
func (h *ModelPlazaHandler) Get(c *gin.Context) {
	// A response can contain private account aliases and negotiated prices.
	// Preserve Vary headers installed by CORS.
	c.Header("Cache-Control", "private, no-store")
	c.Writer.Header().Add("Vary", "Authorization")
	c.Writer.Header().Add("Vary", "Accept-Language")
	if h.settingService == nil {
		response.NotFound(c, "Model plaza is not enabled")
		return
	}
	rt := h.settingService.GetModelPlazaRuntime(c.Request.Context())
	if !rt.Enabled {
		response.NotFound(c, "Model plaza is not enabled")
		return
	}

	subject, authed := middleware.GetAuthSubjectFromContext(c)
	if rt.RequireAuth && !authed {
		response.Unauthorized(c, "Authentication required")
		return
	}

	ctx := c.Request.Context()
	var viewer service.PlazaViewer
	var userRates map[int64]float64
	if authed {
		viewer.UserID = subject.UserID
		var err error
		viewer.AllowedGroups, viewer.RestrictPublicGroups, err = h.apiKeyService.GetUserGroupVisibility(ctx, viewer.UserID)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		userRates, err = h.apiKeyService.GetUserGroupRates(ctx, viewer.UserID)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
	}
	groups, err := h.plazaService.ListGroups(ctx, viewer)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	out := toLocalizedModelPlazaGroups(groups, userRates, c.GetHeader("Accept-Language"))
	response.Success(c, modelPlazaResponse{
		Description: rt.Description,
		Groups:      out,
	})
}

// toLocalizedModelPlazaGroups 转换可见分组，并把名称与描述换成请求首选语言的版本。
func toLocalizedModelPlazaGroups(visible []service.PlazaGroup, userRates map[int64]float64, acceptLanguage string) []modelPlazaGroup {
	out := make([]modelPlazaGroup, 0, len(visible))
	for i := range visible {
		group := toModelPlazaGroupDTO(&visible[i], userRates)
		group.Name, group.Description = visible[i].I18n.Localize(acceptLanguage, group.Name, group.Description)
		out = append(out, group)
	}
	return out
}

// toModelPlazaGroupDTO 将 service 层广场分组映射为白名单 DTO,并合并用户专属倍率。
func toModelPlazaGroupDTO(g *service.PlazaGroup, userRates map[int64]float64) modelPlazaGroup {
	dto := modelPlazaGroup{
		ID:                        g.ID,
		Name:                      g.Name,
		Description:               g.Description,
		Platform:                  g.Platform,
		SubscriptionType:          g.SubscriptionType,
		RateMultiplier:            g.RateMultiplier,
		PeakRateEnabled:           g.PeakRateEnabled,
		PeakStart:                 g.PeakStart,
		PeakEnd:                   g.PeakEnd,
		PeakRateMultiplier:        g.PeakRateMultiplier,
		IsExclusive:               g.IsExclusive,
		ImageRateIndependent:      g.ImageRateIndependent,
		ImageRateMultiplier:       g.ImageRateMultiplier,
		VideoRateIndependent:      g.VideoRateIndependent,
		VideoRateMultiplier:       g.VideoRateMultiplier,
		LongContextPricingEnabled: g.LongContextPricingEnabled,
		Models:                    toModelPlazaModels(g.Models),
	}
	if rate, ok := userRates[g.ID]; ok {
		dto.UserRateMultiplier = &rate
	}
	return dto
}

// ListGroups orders quotes by public ID and platform. Compare only public
// fields so different internal cards with the same prices share one option.
func toModelPlazaModels(src []service.PlazaModel) []modelPlazaModel {
	models := make([]modelPlazaModel, 0, len(src))
	for len(src) > 0 {
		model := modelPlazaModel{Name: src[0].Name, Platform: src[0].Platform}
		var quotes []modelPlazaQuote
		for len(src) > 0 && src[0].Name == model.Name && src[0].Platform == model.Platform {
			m := &src[0]
			quote := modelPlazaQuote{
				Pricing:          toUserPricing(m.Pricing),
				OfficialPricing:  toModelPlazaOfficialPricing(m.OfficialPricing),
				LongContextBasis: string(m.LongContextBasis),
				TimePricing:      toModelPlazaTimePricing(m.TimePricing),
				PerVideoTiers:    m.PerVideoTiers,
			}
			if !slices.ContainsFunc(quotes, func(other modelPlazaQuote) bool { return reflect.DeepEqual(other, quote) }) {
				quotes = append(quotes, quote)
			}
			src = src[1:]
		}
		if len(quotes) == 1 {
			model.modelPlazaQuote = quotes[0]
		} else {
			model.PriceOptions = quotes
		}
		models = append(models, model)
	}
	return models
}

// toModelPlazaTimePricing 转换分时倍率；nil 透传（JSON 省略）。
func toModelPlazaTimePricing(p *service.TimePricingSchedule) *modelPlazaTimePricing {
	if p == nil || len(p.Periods) == 0 {
		return nil
	}
	periods := make([]modelPlazaTimePricingPeriod, 0, len(p.Periods))
	for _, period := range p.Periods {
		periods = append(periods, modelPlazaTimePricingPeriod{
			StartTime:  period.StartTime,
			EndTime:    period.EndTime,
			Multiplier: period.Multiplier,
		})
	}
	return &modelPlazaTimePricing{Timezone: p.Timezone, WeekdaysOnly: p.WeekdaysOnly, Periods: periods}
}

// toModelPlazaOfficialPricing 转换官方参考价；nil 透传（前端显示 "-"）。
func toModelPlazaOfficialPricing(p *service.PlazaOfficialPricing) *modelPlazaOfficialPricing {
	if p == nil {
		return nil
	}
	return &modelPlazaOfficialPricing{
		InputPrice:         p.InputPrice,
		OutputPrice:        p.OutputPrice,
		CacheWritePrice:    p.CacheWritePrice,
		CacheWrite1hPrice:  p.CacheWrite1hPrice,
		CacheWrite12hPrice: p.CacheWrite12hPrice,
		CacheReadPrice:     p.CacheReadPrice,
		Intervals:          toUserPricingIntervals(p.Intervals),
	}
}
