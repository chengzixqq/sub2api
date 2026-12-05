package service

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

// PlazaOfficialPricing 模型广场展示用的官方参考价（USD per token），与计费同源：
// LiteLLM → 内置兜底价卡 → 模型策略。字段为 nil 表示该项缺失（0 视为未配置）。
type PlazaOfficialPricing struct {
	InputPrice         *float64
	OutputPrice        *float64
	CacheWritePrice    *float64 // 5m 缓存写入（= LiteLLM cache_creation）
	CacheWrite1hPrice  *float64 // 1h 缓存写入，仅计费会区分 5m/1h 时给出
	CacheWrite12hPrice *float64 // OpenAI 12h cache-write price
	CacheReadPrice     *float64
	// Intervals 官方长上下文阶梯（多档时给出），不受分组开关影响。
	Intervals []PricingInterval
}

// PlazaModel 模型广场中单个模型条目：按实收口径合成的展示定价 + 官方参考价。
type PlazaModel struct {
	Name            string
	Platform        string
	Pricing         *ChannelModelPricing
	OfficialPricing *PlazaOfficialPricing
	// LongContextBasis 多档时的计价基准（整单 / 仅超出部分），单档为空。
	LongContextBasis ContextPricingBasis
	// TimePricing 计费会生效的分时倍率时段；无分时为 nil。
	TimePricing *TimePricingSchedule
	// PerVideoTiers lists resolutions billed per generated video. Other video tiers use seconds.
	PerVideoTiers []string
}

// PlazaGroup 模型广场中以分组为顶层的条目。
//
// Models 按公开名称和实际平台排序。同一模型的不同报价由广场接口合并为一个条目。
type PlazaGroup struct {
	ID                 int64
	Name               string
	Description        string
	I18n               GroupI18n
	Platform           string
	SubscriptionType   string
	RateMultiplier     float64
	PeakRateEnabled    bool
	PeakStart          string
	PeakEnd            string
	PeakRateMultiplier float64
	IsExclusive        bool
	// 图片按次实付倍率：ImageRateIndependent 为 true 时，图片计费模型的实付
	// = 档位价 × ImageRateMultiplier，不乘分组/用户专属倍率（与计费口径一致）。
	ImageRateIndependent bool
	ImageRateMultiplier  float64
	// 视频独立倍率与图片独立倍率分别配置，开启时覆盖分组/用户专属倍率。
	VideoRateIndependent bool
	VideoRateMultiplier  float64
	// LongContextPricingEnabled 是分组级开关。模型报价也包含账号和渠道生效的阶梯。
	LongContextPricingEnabled bool
	Models                    []PlazaModel
}

// PlazaViewer carries the authorization of this portal request. Its zero value
// is the anonymous storefront, including public subscription groups.
type PlazaViewer struct {
	UserID               int64
	AllowedGroups        map[int64]struct{}
	RestrictPublicGroups bool
}

func (v PlazaViewer) canSee(g *Group) bool {
	if !g.IsExclusive && (v.UserID == 0 || !v.RestrictPublicGroups) {
		return true
	}
	_, granted := v.AllowedGroups[g.ID]
	return v.UserID > 0 && granted
}

// ModelPlazaService reads the account catalogue and the same pricing resolver
// used by the gateway. All viewer-specific discovery is request-local.
type ModelPlazaService struct {
	groupRepo      GroupRepository
	accountRepo    AccountRepository
	routeRepo      CompositeModelRouteRepository
	resolver       *ModelPricingResolver
	billingService *BillingService
	openAIGateway  *OpenAIGatewayService
}

func NewModelPlazaService(
	groupRepo GroupRepository,
	accountRepo AccountRepository,
	routeRepo CompositeModelRouteRepository,
	resolver *ModelPricingResolver,
	openAIGateway *OpenAIGatewayService,
) *ModelPlazaService {
	return &ModelPlazaService{groupRepo: groupRepo, accountRepo: accountRepo, routeRepo: routeRepo,
		resolver: resolver, billingService: resolver.billingService, openAIGateway: openAIGateway}
}

// ListGroups discovers models only for visible groups. Empty catalogues do
// not produce a group card. Model prices are quoted before any viewer rate.
func (s *ModelPlazaService) ListGroups(ctx context.Context, viewer PlazaViewer) ([]PlazaGroup, error) {
	groups, err := s.groupRepo.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active groups: %w", err)
	}
	ctx = context.WithValue(ctx, ctxkey.UserID, viewer.UserID)
	official := make(map[string]*PlazaOfficialPricing)
	out := make([]PlazaGroup, 0, len(groups))
	for i := range groups {
		g := &groups[i]
		if !viewer.canSee(g) {
			continue
		}
		models, err := s.groupModels(ctx, g, official)
		if err != nil {
			return nil, fmt.Errorf("read model plaza group %d: %w", g.ID, err)
		}
		if len(models) == 0 {
			continue
		}
		out = append(out, PlazaGroup{
			ID: g.ID, Name: g.Name, Description: g.Description, I18n: g.I18n,
			Platform: g.Platform, SubscriptionType: g.SubscriptionType, IsExclusive: g.IsExclusive,
			RateMultiplier: g.RateMultiplier, PeakRateEnabled: g.PeakRateEnabled,
			PeakStart: g.PeakStart, PeakEnd: g.PeakEnd, PeakRateMultiplier: g.PeakRateMultiplier,
			ImageRateIndependent: g.ImageRateIndependent, ImageRateMultiplier: g.ImageRateMultiplier,
			VideoRateIndependent: g.VideoRateIndependent, VideoRateMultiplier: g.VideoRateMultiplier,
			LongContextPricingEnabled: g.LongContextPricingEnabled, Models: models,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RateMultiplier != out[j].RateMultiplier {
			return out[i].RateMultiplier < out[j].RateMultiplier
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

type plazaQuoteKey struct {
	platform, model                            string
	accountLongContext, exemptModelLongContext bool
	imageTarget                                bool
	videoTarget                                bool
}

// modelQuote tries the billing identifiers in routing order. The public name
// stays in the DTO even when the charge or its reference comes from a target.
func (s *ModelPlazaService) modelQuote(ctx context.Context, g *Group, public, platform string, mapping ChannelMappingResult, forward plazaForwardModels, quotes map[plazaQuoteKey]PlazaModel, official map[string]*PlazaOfficialPricing) PlazaModel {
	ctx = WithResolvedTargetPlatform(ctx, platform)
	fields := mapping.ToUsageFields(public, forward.upstream)
	openAI := domain.UsesOpenAIGateway(platform)
	primary := forward.billing
	switch fields.BillingModelSource {
	case BillingModelSourceRequested:
		primary = fields.OriginalModel
	case BillingModelSourceChannelMapped:
		if !openAI || fields.ChannelMappedModel != fields.OriginalModel {
			primary = fields.ChannelMappedModel
		}
	}
	if !openAI && g.Platform == PlatformComposite && primary != forward.billing &&
		matchGroupModelPricing(g, primary) == nil && s.resolver.lookupChannelPricingNormalized(ctx, g.ID, primary) == nil {
		primary = forward.billing
	}
	candidates := usageBillingModelCandidates(primary, forward.upstream, forward.billing)
	if openAI {
		candidates = usageBillingModelCandidates(primary, forward.billing, fields.ChannelMappedModel, public, forward.upstream, mapping.MappedModel)
		if forward.account.IsCNProvider() || forward.account.IsOpenCodeGo() {
			candidates = s.openAIGateway.filterCNProviderBillingModelCandidates(ctx, forward.account, &APIKey{Group: g}, candidates)
		}
	}
	key := plazaQuoteKey{
		platform:               platform,
		accountLongContext:     forward.credentials.IsOpenAILongContextBillingEnabled(),
		exemptModelLongContext: openAISubscriptionLongContextExempt(forward.credentials, &OpenAIForwardResult{UpstreamModel: forward.upstream}),
		imageTarget:            isOpenAIImageGenerationModel(forward.upstream) || isGeminiImageOutputModel(forward.upstream),
		videoTarget:            isGrokVideoBillingModel(forward.upstream),
	}
	m := PlazaModel{Name: public, Platform: platform}
	for _, id := range candidates {
		key.model = id
		quote, cached := quotes[key]
		if !cached {
			quote = PlazaModel{Name: id, Platform: platform, Pricing: s.resolver.lookupChannelPricingNormalized(ctx, g.ID, id)}
			s.fillDisplayPricing(ctx, &quote, g, key)
			if pricingNeedsFallback(quote.Pricing) && (quote.Pricing == nil || quote.Pricing.ImageInputPrice == nil) {
				quote.Pricing = nil
			}
			quote.OfficialPricing = s.lookupOfficialPricing(ctx, id, official)
			quotes[key] = quote
		}
		if quote.Pricing != nil {
			m = quote
			m.Name = public
			break
		}
	}
	if officialTarget := s.lookupOfficialPricing(ctx, forward.upstream, official); officialTarget != nil {
		m.OfficialPricing = officialTarget
	}
	return m
}

// fillDisplayPricing 把模型的展示定价换成实收口径：
// token 模型取计费阶梯表（单价与档位均由真实计费函数得出），
// 图片/按次模型（或阶梯表不可用时）沿用渠道定价与分组图片档位价。
func (s *ModelPlazaService) fillDisplayPricing(ctx context.Context, m *PlazaModel, g *Group, key plazaQuoteKey) {
	model := m.Name
	groupPricing := matchGroupModelPricing(g, model)
	if groupPricing != nil {
		m.Pricing = groupPricing
	}
	if key.videoTarget && (m.Pricing == nil || m.Pricing.BillingMode == BillingModeImage || m.Pricing.BillingMode == BillingModePerRequest) {
		s.quoteVideoResolutions(ctx, m, g)
		return
	}
	// Dedicated image results charge each generated image, including when
	// the configured card says per_request. Express that unit on the display
	// copy so the group image-rate override also applies to public aliases.
	if key.imageTarget && m.Pricing != nil && m.Pricing.BillingMode == BillingModePerRequest {
		imageCard := *m.Pricing
		imageCard.BillingMode = BillingModeImage
		m.Pricing = &imageCard
	}
	// The model-specific group price precedes the group's general media tiers.
	if groupPricing != nil && (groupPricing.BillingMode == BillingModeImage || groupPricing.BillingMode == BillingModePerRequest || groupPricing.BillingMode == BillingModeVideo) {
		return
	}
	// Dedicated media endpoints charge by image or second unless a token card
	// applies. The group's per-image switch also overrides a dedicated token card.
	if s.billingService != nil {
		imageModel := isOpenAIImageGenerationModel(model) || isGeminiImageOutputModel(model)
		dedicated := imageModel || isGrokVideoBillingModel(model)
		tokenCard := m.Pricing != nil && (m.Pricing.BillingMode == "" || m.Pricing.BillingMode == BillingModeToken)
		if dedicated && (m.Pricing == nil || (imageModel && g.ImageCountBilling && tokenCard)) {
			m.Pricing = plazaMediaDisplayPricing(nil, g, model, s.billingService)
			return
		}
	}
	if s.billingService != nil && s.billingService.pricingService != nil && pricingNeedsFallback(m.Pricing) {
		if lp := s.billingService.pricingService.GetModelPricing(model); lp != nil {
			m.Pricing = synthesizePricingFromLiteLLM(lp, m.Pricing)
		}
	}
	if s.billingService != nil && s.resolver != nil {
		sched, err := s.billingService.ResolveContextPricingSchedule(ctx, s.resolver, ContextPricingScheduleInput{
			Model:                  model,
			Group:                  g,
			Platform:               m.Platform,
			accountLongContext:     key.accountLongContext,
			exemptModelLongContext: key.exemptModelLongContext,
		})
		if err == nil && sched != nil && len(sched.Tiers) > 0 {
			m.Pricing = plazaPricingFromSchedule(m.Pricing, sched)
			if len(sched.Tiers) > 1 {
				m.LongContextBasis = sched.Basis
			}
			m.TimePricing = sched.TimePricing
			return
		}
	}
	if m.Pricing != nil {
		m.Pricing = plazaMediaDisplayPricing(m.Pricing, g, model, s.billingService)
	}
}

// plazaPricingFromSchedule 把阶梯表压成展示用的 ChannelModelPricing：
// 平价取首档单价，多档时 Intervals 逐档给出绝对单价；图片 token 取解析后的计费单价。
func plazaPricingFromSchedule(raw *ChannelModelPricing, sched *ContextPricingSchedule) *ChannelModelPricing {
	out := &ChannelModelPricing{BillingMode: BillingModeToken, ImageInputPrice: sched.ImageInput, ImageOutputPrice: sched.ImageOutput}
	if raw != nil {
		out.PerRequestPrice = raw.PerRequestPrice
		out.ReasoningEffortMultipliers = reasoningEffortMultipliersFromPricing(raw)
	}
	first := sched.Tiers[0]
	out.InputPrice = first.Input
	out.OutputPrice = first.Output
	out.CacheWritePrice = first.CacheWrite
	out.CacheWrite1hPrice = first.CacheWrite1h
	out.CacheWrite12hPrice = first.CacheWrite12h
	out.CacheReadPrice = first.CacheRead
	if len(sched.Tiers) > 1 {
		out.Intervals = plazaIntervalsFromTiers(sched.Tiers)
	}
	return out
}

func plazaIntervalsFromTiers(tiers []ContextPricingTier) []PricingInterval {
	intervals := make([]PricingInterval, 0, len(tiers))
	for i, t := range tiers {
		intervals = append(intervals, PricingInterval{
			MinTokens:          t.MinTokens,
			MaxTokens:          t.MaxTokens,
			TierLabel:          t.Label,
			InputPrice:         t.Input,
			OutputPrice:        t.Output,
			CacheWritePrice:    t.CacheWrite,
			CacheWrite1hPrice:  t.CacheWrite1h,
			CacheWrite12hPrice: t.CacheWrite12h,
			CacheReadPrice:     t.CacheRead,
			SortOrder:          i,
		})
	}
	return intervals
}

// A group resolution is priced per second. Legacy per-request and image
// channel cards instead charge once per generated video at the other resolutions.
func (s *ModelPlazaService) quoteVideoResolutions(ctx context.Context, m *PlazaModel, g *Group) {
	resolved := s.resolver.Resolve(ctx, PricingInput{Model: m.Name, GroupID: &g.ID, Group: g})
	card := &ChannelModelPricing{BillingMode: BillingModeVideo, ReasoningEffortMultipliers: reasoningEffortMultipliersFromPricing(m.Pricing)}
	for i, size := range []string{VideoBillingResolution480P, VideoBillingResolution720P, VideoBillingResolution1080P} {
		price := g.GetVideoPriceForModel(m.Name, size)
		if price == nil && resolved.Source == PricingSourceChannel {
			cost, err := s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: m.Name, GroupID: &g.ID, Group: g, UsageUnits: 1,
				SizeTier: size, RateMultiplier: 1, Resolver: s.resolver, Resolved: resolved,
			})
			if err == nil {
				price = new(cost.TotalCost)
				m.PerVideoTiers = append(m.PerVideoTiers, size)
			}
		}
		if price == nil {
			price = new(s.billingService.getDefaultVideoPrice(m.Name, size))
		}
		card.Intervals = append(card.Intervals, PricingInterval{TierLabel: size, PerRequestPrice: price, SortOrder: i})
	}
	m.Pricing = card
}

// plazaMediaDisplayPricing overlays configured group tiers on the channel
// card. Without a card, use the same model-aware unit prices as billing. A
// model-specific group card has already won in fillDisplayPricing.
func plazaMediaDisplayPricing(p *ChannelModelPricing, g *Group, model string, billing *BillingService) *ChannelModelPricing {
	mode := BillingModeImage
	if p != nil {
		mode = p.BillingMode
	} else if isGrokVideoBillingModel(model) {
		mode = BillingModeVideo
	}
	var labels []string
	var groupPrice func(string) *float64
	var defaultPrice func(string) float64
	switch mode {
	case BillingModeImage:
		labels = []string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K}
		groupPrice = g.GetImagePrice
		defaultPrice = func(size string) float64 { return billing.getDefaultImagePrice(model, size) }
	case BillingModeVideo:
		labels = []string{VideoBillingResolution480P, VideoBillingResolution720P, VideoBillingResolution1080P}
		groupPrice = func(size string) *float64 { return g.GetVideoPriceForModel(model, size) }
		defaultPrice = func(size string) float64 { return billing.getDefaultVideoPrice(model, size) }
	default:
		return p
	}
	card := ChannelModelPricing{BillingMode: mode}
	if p != nil {
		if !slices.ContainsFunc(labels, func(label string) bool { return groupPrice(label) != nil }) {
			return p
		}
		card = *p
	}
	card.Intervals = make([]PricingInterval, 0, len(labels))
	for i, label := range labels {
		price := groupPrice(label)
		if price == nil {
			if p == nil {
				price = new(defaultPrice(label))
			} else if tier := p.GetTierByLabel(label); tier != nil && tier.PerRequestPrice != nil {
				price = tier.PerRequestPrice
			} else {
				price = p.PerRequestPrice
			}
		}
		if price != nil {
			card.Intervals = append(card.Intervals, PricingInterval{TierLabel: label, PerRequestPrice: price, SortOrder: i})
		}
	}
	return &card
}

// lookupOfficialPricing 查询模型的官方参考价（与计费同源：LiteLLM → 内置兜底 → 模型策略），
// 带 memo 避免同名模型重复解析。官方阶梯按无分组、无渠道的口径查阶梯表。
// billingService 为 nil（测试场景）或查不到时返回 nil。
func (s *ModelPlazaService) lookupOfficialPricing(ctx context.Context, modelName string, memo map[string]*PlazaOfficialPricing) *PlazaOfficialPricing {
	if s.billingService == nil {
		return nil
	}
	if cached, ok := memo[modelName]; ok {
		return cached
	}
	var result *PlazaOfficialPricing
	if mp, err := s.billingService.GetModelPricing(modelName); err == nil && mp != nil {
		result = &PlazaOfficialPricing{
			InputPrice:      nonZeroPtr(mp.InputPricePerToken),
			OutputPrice:     nonZeroPtr(mp.OutputPricePerToken),
			CacheWritePrice: nonZeroPtr(mp.CacheCreationPricePerToken),
			CacheReadPrice:  nonZeroPtr(mp.CacheReadPricePerToken),
		}
		// 计费只在支持 5m/1h 分档时使用 1h 价，其余情况 1h 价对用户无意义。
		if mp.SupportsCacheBreakdown {
			result.CacheWrite1hPrice = nonZeroPtr(mp.CacheCreation1hPrice)
		}
		result.CacheWrite12hPrice = mp.CacheCreation12hPricePerToken
		if s.resolver != nil {
			sched, schedErr := s.billingService.ResolveContextPricingSchedule(ctx, s.resolver, ContextPricingScheduleInput{Model: modelName})
			if schedErr == nil && sched != nil && len(sched.Tiers) > 1 {
				result.Intervals = plazaIntervalsFromTiers(sched.Tiers)
			}
		}
		if result.InputPrice == nil && result.OutputPrice == nil && result.CacheWritePrice == nil &&
			result.CacheWrite1hPrice == nil && result.CacheWrite12hPrice == nil && result.CacheReadPrice == nil && len(result.Intervals) == 0 {
			result = nil
		}
	}
	memo[modelName] = result
	return result
}
