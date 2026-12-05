package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type plazaGroupRecords struct {
	GroupRepository
	groups []Group
}

func (r plazaGroupRecords) ListActive(context.Context) ([]Group, error) { return r.groups, nil }

type plazaChannelRecords struct {
	ChannelRepository
	channels  []Channel
	platforms map[int64]string
}

func (r plazaChannelRecords) ListAll(context.Context) ([]Channel, error) {
	return slices.Clone(r.channels), nil
}

func (r plazaChannelRecords) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return r.platforms, nil
}

type plazaAccountRecords struct {
	AccountRepository
	accounts map[int64][]Account
	extra    []*Account
	policies map[int64]*AccountDispatchPolicy
	reads    []int64
}

func (r *plazaAccountRecords) ListSchedulableByGroupID(_ context.Context, id int64) ([]Account, error) {
	r.reads = append(r.reads, id)
	accounts, ok := r.accounts[id]
	if !ok {
		return nil, errors.New("unexpected group catalogue lookup")
	}
	return accounts, nil
}

func (r *plazaAccountRecords) GetAccountDispatchPolicy(_ context.Context, userID, _ int64) (*AccountDispatchPolicy, error) {
	return r.policies[userID], nil
}

func (r *plazaAccountRecords) GetByIDs(_ context.Context, ids []int64) ([]*Account, error) {
	var result []*Account
	for _, a := range r.extra {
		if slices.Contains(ids, a.ID) {
			result = append(result, a)
		}
	}
	return result, nil
}

func (r *plazaAccountRecords) ListModelAvailabilityCandidates(_ context.Context, id *int64, _ []string, _ bool) ([]Account, error) {
	return r.accounts[*id], nil
}

func (r *plazaAccountRecords) ListByGroup(_ context.Context, id int64) ([]Account, error) {
	return r.accounts[id], nil
}

type plazaRouteRecords struct {
	CompositeModelRouteRepository
	routes []CompositeModelRoute
}

func (r plazaRouteRecords) ListByGroup(_ context.Context, id int64, includeDisabled bool) ([]CompositeModelRoute, error) {
	var result []CompositeModelRoute
	for _, route := range r.routes {
		if route.GroupID == id && (includeDisabled || route.Enabled) {
			result = append(result, route)
		}
	}
	return result, nil
}

func plazaAccount(id, groupID int64, platform string, mapping map[string]any) Account {
	return Account{ID: id, GroupIDs: []int64{groupID}, Platform: platform, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Credentials: map[string]any{"model_mapping": mapping}}
}

func newPlazaFromRecords(groups []Group, ch []Channel, accounts *plazaAccountRecords, routes []CompositeModelRoute) *ModelPlazaService {
	prices := &PricingService{pricingData: map[string]*LiteLLMModelPricing{
		"claude-opus-4-6":        {InputCostPerToken: 5e-6, OutputCostPerToken: 25e-6},
		"claude-sonnet-4-6":      {InputCostPerToken: 3e-6, OutputCostPerToken: 15e-6},
		"claude-fable-5-2":       {InputCostPerToken: 10e-6, OutputCostPerToken: 50e-6},
		"unrelated-priced-model": {InputCostPerToken: 777e-6},
	}}
	billing := NewBillingService(&config.Config{}, prices)
	platforms := make(map[int64]string, len(groups))
	for _, g := range groups {
		platforms[g.ID] = g.Platform
	}
	channels := NewChannelService(plazaChannelRecords{channels: ch, platforms: platforms}, nil, nil, prices, nil)
	resolver := NewModelPricingResolver(channels, billing)
	return NewModelPlazaService(plazaGroupRecords{groups: groups}, accounts, plazaRouteRecords{routes: routes}, resolver, &OpenAIGatewayService{resolver: resolver})
}

func plazaModelsByName(models []PlazaModel) map[string]PlazaModel {
	result := make(map[string]PlazaModel, len(models))
	for _, m := range models {
		result[m.Name] = m
	}
	return result
}

func TestPlazaPricesForCallableModels(t *testing.T) {
	zero, special := 0.0, 8e-6
	groups := []Group{
		{ID: 11, Name: "AWSB", Platform: PlatformAnthropic, RateMultiplier: 0.5,
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"claude-opus-4-6", "claude-sonnet-4-6"}}},
		{ID: 12, Name: "Kiro", Platform: PlatformAnthropic, RateMultiplier: 2},
		{ID: 13, Name: "no accounts", Platform: PlatformAnthropic},
	}
	bedrock := plazaAccount(1, 11, PlatformAnthropic, nil)
	bedrock.Type = AccountTypeBedrock
	kiro := plazaAccount(2, 12, PlatformAnthropic, map[string]any{
		"claude-fable-5-2": "claude-fable-5-2", "TeamSonnet": "claude-sonnet-4-6", "claude-opus-4-6": "claude-opus-4-6", "unknown-id": "unknown-id",
	})
	off := plazaAccount(3, 12, PlatformAnthropic, map[string]any{"off-only": "off-only"})
	off.Schedulable = false
	accounts := &plazaAccountRecords{accounts: map[int64][]Account{11: {bedrock}, 12: {kiro, off}, 13: nil}}
	channels := []Channel{{ID: 3, Status: StatusActive, GroupIDs: []int64{12, 13}, ModelPricing: []ChannelModelPricing{
		{Platform: PlatformAnthropic, Models: []string{"claude-fable-5-2"}, InputPrice: &special, CacheReadPrice: &zero,
			ReasoningEffortMultipliers: map[string]float64{"high": 1.5}},
		{Platform: PlatformAnthropic, Models: []string{"off-only", "phantom-price"}, InputPrice: &special},
	}}}
	svc := newPlazaFromRecords(groups, channels, accounts, nil)
	out, err := svc.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 2)
	require.Equal(t, "AWSB", out[0].Name)
	aws := plazaModelsByName(out[0].Models)
	require.Len(t, aws, 2)
	require.Equal(t, 5e-6, *aws["claude-opus-4-6"].Pricing.InputPrice)
	require.Equal(t, 15e-6, *aws["claude-sonnet-4-6"].OfficialPricing.OutputPrice)
	require.Equal(t, "Kiro", out[1].Name)
	models := plazaModelsByName(out[1].Models)
	require.Len(t, models, 4)
	fable := models["claude-fable-5-2"]
	require.Equal(t, special, *fable.Pricing.InputPrice)
	require.Equal(t, 10e-6, *fable.OfficialPricing.InputPrice)
	require.Equal(t, 0.0, *fable.Pricing.CacheReadPrice)
	require.Equal(t, 1.5, fable.Pricing.ReasoningEffortMultipliers["high"])
	require.Equal(t, 3e-6, *models["TeamSonnet"].Pricing.InputPrice)
	require.Equal(t, 3e-6, *models["TeamSonnet"].OfficialPricing.InputPrice)
	require.Equal(t, 25e-6, *models["claude-opus-4-6"].Pricing.OutputPrice)
	require.Nil(t, models["unknown-id"].Pricing)
	require.Nil(t, models["unknown-id"].OfficialPricing)
	// An official lookup after quoting the override must see the same unit price.
	original, err := svc.billingService.GetModelPricing("claude-fable-5-2")
	require.NoError(t, err)
	require.Equal(t, 10e-6, original.InputPricePerToken)
	require.Equal(t, "", channels[0].BillingModelSource)
}

func TestPlazaRestrictsMappedModelsAndExpandsWildcards(t *testing.T) {
	group := Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true,
		Models: []string{"Friendly", "GPT-5.4", "not-channel-listed", "Unrouteable"}}}
	channel := Channel{ID: 1, GroupIDs: []int64{1}, Status: StatusActive, RestrictModels: true,
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {"Friendly": "gpt-5.4", "Unrouteable": "absent"}},
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4", "absent"}, InputPrice: new(0.000071)}},
	}
	accounts := &plazaAccountRecords{accounts: map[int64][]Account{1: {
		plazaAccount(1, 1, PlatformOpenAI, map[string]any{"gpt-5.*": "gpt-5.4", "not-channel-listed": "not-channel-listed"}),
	}}}
	out, err := newPlazaFromRecords([]Group{group}, []Channel{channel}, accounts, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	models := plazaModelsByName(out[0].Models)
	require.Len(t, models, 2)
	require.Equal(t, 71e-6, *models["Friendly"].Pricing.InputPrice)
	require.Contains(t, models, "gpt-5.4")
}

func TestPlazaAccountDispatchIsViewerSpecific(t *testing.T) {
	group := Group{ID: 1, Platform: PlatformAnthropic}
	plain := plazaAccount(1, 1, PlatformAnthropic, map[string]any{"public": "public"})
	private := plazaAccount(2, 1, PlatformAnthropic, map[string]any{"members": "members"})
	private.DispatchScope = DispatchScopeAuthorizedOnly
	extra := plazaAccount(3, 77, PlatformAnthropic, map[string]any{"extra": "extra"})
	accounts := &plazaAccountRecords{accounts: map[int64][]Account{1: {plain, private}}, extra: []*Account{&extra},
		policies: map[int64]*AccountDispatchPolicy{
			5: {Mode: AccountDispatchModeReplace},
			6: {Mode: AccountDispatchModeReplace, Accounts: []AccountDispatchGrant{{AccountID: 2, Origin: "member"}, {AccountID: 3, Origin: "extra"}}},
		}}
	svc := newPlazaFromRecords([]Group{group}, nil, accounts, nil)
	for _, tc := range []struct {
		user int64
		want []string
	}{
		{0, []string{"public"}}, {6, []string{"extra", "members"}}, {5, nil}, {0, []string{"public"}},
	} {
		out, err := svc.ListGroups(context.Background(), PlazaViewer{UserID: tc.user})
		require.NoError(t, err)
		var names []string
		for _, g := range out {
			for _, m := range g.Models {
				names = append(names, m.Name)
			}
		}
		require.Equal(t, tc.want, names, "viewer %d", tc.user)
	}
}

func TestPlazaCompositeRoutesAndLongContext(t *testing.T) {
	groups := []Group{{ID: 1, Name: "composite", Platform: PlatformComposite}, {ID: 2, Name: "long context", Platform: PlatformAnthropic}}
	acc := plazaAccount(1, 1, PlatformAnthropic, map[string]any{"claude-opus-4-6": "claude-opus-4-6"})
	acc.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"claude-opus-4-6": {ContextWindow: 1_000_000},
	}})
	routes := []CompositeModelRoute{
		{GroupID: 1, PublicModel: "PublicOpus", MatchType: "exact", TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-opus-4-6", Enabled: true},
		{GroupID: 1, PublicModel: "Absent", MatchType: "exact", TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.4", Enabled: true},
	}
	svc := newPlazaFromRecords(groups, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {acc}, 2: {acc}}}, routes)
	out, err := svc.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 2)
	models := plazaModelsByName(out[0].Models)
	require.NotContains(t, models, "Absent")
	require.Equal(t, PlatformAnthropic, models["PublicOpus"].Platform)
	require.Equal(t, 5e-6, *models["PublicOpus"].Pricing.InputPrice)
	variant := plazaModelsByName(out[1].Models)["claude-opus-4-6[1m]"]
	require.NotNil(t, variant.Pricing)
	require.Equal(t, 5e-6, *variant.Pricing.InputPrice)
}

func TestPlazaPinnedListingDoesNotHideCallableAccountModels(t *testing.T) {
	const pinnedID = "gpt-5.4"
	const otherID = "gpt-5.4-mini"
	const pinnedAlias = "PinnedPreview"
	g := Group{ID: 1, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{1}}}
	pinned := plazaAccount(1, g.ID, PlatformOpenAI, map[string]any{pinnedID: pinnedID, pinnedAlias: "claude-opus-4-6"})
	pinned.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Source: "upstream", Models: map[string]UpstreamModelMetadata{pinnedID: {ID: pinnedID}}})
	serving := plazaAccount(2, g.ID, PlatformOpenAI, map[string]any{otherID: otherID})
	accounts := &plazaAccountRecords{accounts: map[int64][]Account{g.ID: {pinned, serving}}}
	svc := newPlazaFromRecords([]Group{g}, nil, accounts, nil)
	groups, err := svc.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	models := plazaModelsByName(groups[0].Models)
	require.Contains(t, models, pinnedID)
	require.Contains(t, models, otherID)
	require.NotNil(t, models[otherID].Pricing)
	require.Contains(t, models, pinnedAlias, "a persisted capability snapshot can omit configured targets")
	require.Equal(t, new(5e-6), models[pinnedAlias].Pricing.InputPrice)
}

func TestPlazaMediaDefaultAndGroupPrices(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformGrok, AllowImageGeneration: true,
		ImagePrice1K: new(0.0), VideoPrice720P: new(0.123)}
	acc := plazaAccount(1, 1, PlatformGrok, map[string]any{
		"grok-imagine-image-quality": "grok-imagine-image-quality",
		"grok-imagine-video":         "grok-imagine-video",
	})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {acc}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	models := plazaModelsByName(out[0].Models)
	p := models["grok-imagine-image-quality"].Pricing
	require.NotNil(t, p)
	require.Equal(t, BillingModeImage, p.BillingMode)
	require.Equal(t, 0.0, *p.GetTierByLabel("1K").PerRequestPrice)
	require.Equal(t, 0.07, *p.GetTierByLabel("2K").PerRequestPrice)
	v := models["grok-imagine-video"].Pricing
	require.NotNil(t, v)
	require.Equal(t, BillingModeVideo, v.BillingMode)
	require.Equal(t, 0.123, *v.GetTierByLabel("720p").PerRequestPrice)
}

func TestPlazaPerRequestCardOnImageEndpointUsesPerImagePricing(t *testing.T) {
	const image = "gpt-image-2"
	const chat = "gpt-5.4"
	configured, groupImageTier := 0.24, 0.08
	card := ChannelModelPricing{Platform: PlatformOpenAI, Models: []string{image, chat}, BillingMode: BillingModePerRequest, PerRequestPrice: &configured}
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		t.Run(source, func(t *testing.T) {
			g := Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: 2,
				AllowImageGeneration: true, ImageRateIndependent: true, ImageRateMultiplier: 0.25, ImagePrice1K: &groupImageTier}
			var channels []Channel
			if source == PricingSourceGroup {
				g.ModelPricing = []ChannelModelPricing{card}
			} else {
				channels = []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{g.ID}, ModelPricing: []ChannelModelPricing{card}}}
			}
			a := plazaAccount(1, g.ID, PlatformOpenAI, map[string]any{image: image, chat: chat})
			svc := newPlazaFromRecords([]Group{g}, channels, &plazaAccountRecords{accounts: map[int64][]Account{g.ID: {a}}}, nil)
			groups, err := svc.ListGroups(context.Background(), PlazaViewer{})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			models := plazaModelsByName(groups[0].Models)
			require.Equal(t, BillingModePerRequest, models[chat].Pricing.BillingMode)
			img := models[image].Pricing
			require.NotNil(t, img)
			require.Equal(t, BillingModeImage, img.BillingMode, "each generated image uses the image multiplier")
			require.Equal(t, &configured, img.PerRequestPrice)
			if source == PricingSourceChannel {
				require.Equal(t, &groupImageTier, img.GetTierByLabel("1K").PerRequestPrice)
				require.Equal(t, &configured, img.GetTierByLabel("2K").PerRequestPrice)
			} else {
				require.Empty(t, img.Intervals, "the group model card precedes the group's image size tiers")
			}
			ctx := WithResolvedTargetPlatform(context.Background(), g.Platform)
			resolved := svc.resolver.Resolve(ctx, PricingInput{Model: image, GroupID: &g.ID, Group: &g})
			require.Equal(t, BillingModePerRequest, resolved.Mode, "quoting must leave the billing card intact")
		})
	}
}

func TestPlazaCompositeImageAliasUsesPublicPerRequestCard(t *testing.T) {
	const public, target = "TeamArt", "gpt-image-2"
	g := Group{ID: 1, Platform: PlatformComposite, AllowImageGeneration: true,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{public}}}
	a := plazaAccount(1, 1, PlatformOpenAI, map[string]any{target: target})
	ch := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{g.ID}, BillingModelSource: BillingModelSourceRequested,
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{public}, BillingMode: BillingModePerRequest, PerRequestPrice: new(0.17)}}}
	routes := []CompositeModelRoute{{GroupID: g.ID, PublicModel: public, TargetPlatform: PlatformOpenAI, UpstreamModel: target, Endpoint: CompositeRouteEndpointImages, Enabled: true}}
	out, err := newPlazaFromRecords([]Group{g}, []Channel{ch}, &plazaAccountRecords{accounts: map[int64][]Account{g.ID: {a}}}, routes).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	m := out[0].Models[0]
	require.Equal(t, public, m.Name)
	require.NotNil(t, m.Pricing)
	require.Equal(t, new(0.17), m.Pricing.PerRequestPrice)
	require.Equal(t, BillingModeImage, m.Pricing.BillingMode)
}

func TestPlazaUnmappedAndPassthroughSources(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true,
		Models: []string{"GPT-5.4", "mapped-only", "stale-mapping", "gpt-image-2"}}}
	passthrough := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"stale-mapping": "gpt-5.4"})
	passthrough.Extra = map[string]any{"openai_passthrough": true}
	mapped := plazaAccount(2, 1, PlatformOpenAI, map[string]any{"mapped-only": "gpt-5.4"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {passthrough, mapped}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	models := plazaModelsByName(out[0].Models)
	require.Contains(t, models, "gpt-5.4")
	require.Contains(t, models, "mapped-only")
	require.NotNil(t, models["mapped-only"].Pricing, "a different account's passthrough must not mask a priced alias")
	require.Equal(t, *models["gpt-5.4"].Pricing.InputPrice, *models["mapped-only"].Pricing.InputPrice)
	require.NotContains(t, models, "stale-mapping")
	require.NotContains(t, models, "gpt-image-2", "dedicated image generation disabled for this group")
}

func TestPlazaRequiresEvidenceForEachAccountTarget(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI}
	account := plazaAccount(1, 1, PlatformOpenAI, nil)
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"available-target": {ID: "available-target"},
	}})
	channel := Channel{ID: 1, GroupIDs: []int64{1}, Status: StatusActive, ModelMapping: map[string]map[string]string{
		PlatformOpenAI: {"GoodAlias": "available-target", "DanglingAlias": "absent"},
	}}
	out, err := newPlazaFromRecords([]Group{g}, []Channel{channel}, &plazaAccountRecords{accounts: map[int64][]Account{1: {account}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	names := plazaModelsByName(out[0].Models)
	require.Contains(t, names, "available-target")
	require.Contains(t, names, "GoodAlias")
	require.NotContains(t, names, "DanglingAlias")
}

func TestPlazaWildcardExpandsConcreteGroupCard(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformAnthropic, ModelPricing: []ChannelModelPricing{
		{Models: []string{"TeamOpus"}, InputPrice: new(0.000024)},
		{Models: []string{"OtherModel"}, InputPrice: new(0.000099)},
	}}
	a := plazaAccount(1, 1, PlatformAnthropic, map[string]any{"Team*": "claude-opus-4-6"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	m := out[0].Models[0]
	require.Equal(t, "TeamOpus", m.Name)
	require.NotNil(t, m.Pricing)
	require.NotNil(t, m.OfficialPricing)
	require.InDelta(t, 0.000024, *m.Pricing.InputPrice, 1e-14)
	require.Equal(t, 5e-6, *m.OfficialPricing.InputPrice)
}

func TestPlazaGroupVisibilityBeforeDiscovery(t *testing.T) {
	groups := []Group{{ID: 1, Platform: PlatformOpenAI}, {ID: 2, Platform: PlatformOpenAI, IsExclusive: true},
		{ID: 3, Platform: PlatformOpenAI, SubscriptionType: "subscription"}}
	for _, tc := range []struct {
		name   string
		viewer PlazaViewer
		want   []int64
	}{
		{"anonymous", PlazaViewer{}, []int64{1, 3}},
		{"empty grants", PlazaViewer{UserID: 5, AllowedGroups: map[int64]struct{}{}}, []int64{1, 3}},
		{"exclusive grant", PlazaViewer{UserID: 5, AllowedGroups: map[int64]struct{}{2: {}}}, []int64{1, 2, 3}},
		{"restricted", PlazaViewer{UserID: 5, RestrictPublicGroups: true, AllowedGroups: map[int64]struct{}{2: {}}}, []int64{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := &plazaAccountRecords{accounts: map[int64][]Account{}}
			for _, id := range tc.want {
				records.accounts[id] = []Account{plazaAccount(id, id, PlatformOpenAI, map[string]any{"my-model": "my-model"})}
			}
			out, err := newPlazaFromRecords(groups, nil, records, nil).ListGroups(context.Background(), tc.viewer)
			require.NoError(t, err)
			require.Len(t, out, len(tc.want))
			require.Equal(t, tc.want, records.reads)
		})
	}
}

func TestPlazaWarmOpenAIListUsesCurrentCredentials(t *testing.T) {
	var calls int
	upstream := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls++
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"listed-on-this-account"}]}`), nil
	}})
	acc := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	acc.GroupIDs, acc.Status, acc.Schedulable = []int64{10}, StatusActive, true
	_, err := upstream.FetchOpenAIModelsList(context.Background(), acc) // local stub warms the real catalogue cache
	require.NoError(t, err)
	g := Group{ID: 10, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{acc.ID}}}
	repo := &plazaAccountRecords{accounts: map[int64][]Account{10: {*acc}}}
	plaza := newPlazaFromRecords([]Group{g}, nil, repo, nil)
	plaza.openAIGateway = upstream
	out, err := plaza.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1, "the complete raw list rules out other targets on this account")
	require.Equal(t, "listed-on-this-account", out[0].Models[0].Name)
	acc.Credentials["api_key"] = "rotated-fixture-key"
	out, err = plaza.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.NotContains(t, plazaModelsByName(out[0].Models), "listed-on-this-account")
	require.Equal(t, 1, calls, "plaza lookups must never contact the upstream")
}

func TestPlazaCompositeAliasUsesExplicitChargeAndConcreteReference(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformComposite}
	a := plazaAccount(1, 1, PlatformAnthropic, map[string]any{"claude-opus-4-6": "claude-opus-4-6"})
	ch := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{1}, ModelPricing: []ChannelModelPricing{
		{Platform: PlatformAnthropic, Models: []string{"Team"}, InputPrice: new(0.000018)},
	}}
	routes := []CompositeModelRoute{{GroupID: 1, PublicModel: "Team", TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-opus-4-6", Enabled: true}}
	out, err := newPlazaFromRecords([]Group{g}, []Channel{ch}, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, routes).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	m := plazaModelsByName(out[0].Models)["Team"]
	require.NotNil(t, m.Pricing)
	require.Equal(t, 18e-6, *m.Pricing.InputPrice)
	require.Equal(t, 5e-6, *m.OfficialPricing.InputPrice)
}

func TestPlazaCNModelHonorsBillingCandidateFilter(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformKimi}
	a := plazaAccount(1, 1, PlatformKimi, map[string]any{"claude-opus-4-6": "unpriced-kimi-model"})
	for _, configured := range []bool{false, true} {
		if configured {
			g.ModelPricing = []ChannelModelPricing{{Models: []string{"claude-opus-4-6"}, InputPrice: new(0.0000055)}}
		}
		out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
		require.NoError(t, err)
		require.Len(t, out, 1)
		m := plazaModelsByName(out[0].Models)["claude-opus-4-6"]
		if configured {
			require.NotNil(t, m.Pricing)
			require.Equal(t, 5.5e-6, *m.Pricing.InputPrice)
		} else {
			require.Nil(t, m.Pricing)
		}
	}
}

func TestPlazaGrokMediaAccountEntitlement(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformGrok, AllowImageGeneration: true}
	a := plazaAccount(1, 1, PlatformGrok, map[string]any{"grok-text": "grok-text", "Picture": "grok-imagine-image-quality"})
	a.Extra = map[string]any{GrokMediaEligibleExtraKey: false}
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "grok-text", out[0].Models[0].Name)
}

func TestPlazaQuotaReadNeverWakesAutoReset(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI}
	a := plazaAccount(970012, 1, PlatformOpenAI, map[string]any{"gpt-5.4": "gpt-5.4"})
	a.Type = AccountTypeOAuth
	a.Extra = map[string]any{OpenAIAutoResetCreditEnabledExtraKey: true, OpenAIAutoResetCredit5hThresholdExtraKey: 0.95,
		"codex_5h_used_percent": 99.0, "codex_usage_updated_at": time.Now().UTC().Format(time.RFC3339)}
	defer openAIAutoResetSchedulerNotifiedAt.Delete(a.ID)
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Empty(t, out)
	_, notified := openAIAutoResetSchedulerNotifiedAt.Load(a.ID)
	require.False(t, notified)
	paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), &a)
	require.True(t, paused)
	_, notified = openAIAutoResetSchedulerNotifiedAt.Load(a.ID)
	require.True(t, notified)
}

func TestPlazaShadowRequiresUsableParentCredentials(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI}
	shadow := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark"})
	shadow.ParentAccountID = new(int64(7))
	parent := plazaAccount(7, 88, PlatformOpenAI, nil)
	parent.Type = AccountTypeOAuth
	parent.Credentials["access_token"] = "fixture"
	repo := &plazaAccountRecords{accounts: map[int64][]Account{1: {shadow}}}
	svc := newPlazaFromRecords([]Group{g}, nil, repo, nil)
	out, err := svc.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Empty(t, out)
	repo.extra = []*Account{&parent}
	out, err = svc.ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "gpt-5.3-codex-spark", out[0].Models[0].Name)
}

func TestPlazaExpandsConfiguredPublicPatterns(t *testing.T) {
	allow := GroupModelAllowlist{Enabled: true, Models: []string{"TeamBlue", "Missing"}}
	groups := []Group{{ID: 1, Platform: PlatformComposite, ModelAllowlist: allow}, {ID: 2, Platform: PlatformOpenAI, ModelAllowlist: allow}}
	accounts := &plazaAccountRecords{accounts: map[int64][]Account{
		1: {plazaAccount(1, 1, PlatformAnthropic, map[string]any{"claude-opus-4-6": "claude-opus-4-6"})},
		2: {plazaAccount(2, 2, PlatformOpenAI, map[string]any{"gpt-5.4": "gpt-5.4"})},
	}}
	routes := []CompositeModelRoute{{GroupID: 1, MatchType: CompositeRouteMatchPrefix, PublicModel: "Team", TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-opus-4-6", Enabled: true}}
	ch := Channel{ID: 2, GroupIDs: []int64{2}, Status: StatusActive, ModelMapping: map[string]map[string]string{PlatformOpenAI: {"Team*": "gpt-5.4"}}}
	out, err := newPlazaFromRecords(groups, []Channel{ch}, accounts, routes).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 2)
	for _, group := range out {
		require.Len(t, group.Models, 1)
		require.Equal(t, "TeamBlue", group.Models[0].Name)
		require.NotNil(t, group.Models[0].Pricing)
	}
}

func TestPlazaMiniMaxOrdinaryAccountPreservesCatalogSpelling(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformMiniMax, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"minimax-m3", "OtherModel"}}}
	a := plazaAccount(1, 1, PlatformMiniMax, nil)
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "MiniMax-M3", out[0].Models[0].Name)
}

func TestPlazaPartialCapabilitiesKeepOrdinaryPlatformModels(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformAnthropic, ModelAllowlist: GroupModelAllowlist{
		Enabled: true, Models: []string{"claude-opus-4-6", "claude-sonnet-4-6", "RegistryOnly"},
	}}
	a := plazaAccount(1, 1, PlatformAnthropic, nil)
	a.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"RegistryOnly": {ContextWindow: 200000},
	}})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	models := plazaModelsByName(out[0].Models)
	require.Len(t, models, 3)
	require.NotNil(t, models["claude-opus-4-6"].Pricing)
	require.NotNil(t, models["claude-sonnet-4-6"].Pricing)
	require.Contains(t, models, "RegistryOnly")
}

func TestPlazaPinnedAliasPricesIncludeOtherServingAccounts(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{1}}}
	pinned := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"TeamChat": "claude-opus-4-6"})
	pinned.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"claude-opus-4-6": {ID: "claude-opus-4-6"},
	}})
	other := plazaAccount(2, 1, PlatformOpenAI, map[string]any{"TeamChat": "claude-sonnet-4-6", "OtherOnly": "claude-sonnet-4-6"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {pinned, other}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	prices := make(map[string][]float64)
	for _, m := range out[0].Models {
		require.NotNil(t, m.Pricing)
		require.NotNil(t, m.Pricing.InputPrice)
		prices[m.Name] = append(prices[m.Name], *m.Pricing.InputPrice)
	}
	require.Equal(t, map[string][]float64{"TeamChat": {5e-6, 3e-6}, "OtherOnly": {3e-6}}, prices)
}

func TestPlazaAllowlistCannotCreateLongContextSupport(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformAnthropic, ModelAllowlist: GroupModelAllowlist{
		Enabled: true, Models: []string{"claude-sonnet-4-6", "claude-sonnet-4-6[1m]"},
	}}
	a := plazaAccount(1, 1, PlatformAnthropic, map[string]any{"claude-sonnet-4-6": "claude-sonnet-4-6"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "claude-sonnet-4-6", out[0].Models[0].Name)
}

func TestPlazaPinnedCatalogueCanBeServedByHealthyPeer(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{1}}}
	pinned := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"TeamChat": "claude-opus-4-6"})
	pinned.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"claude-opus-4-6": {ID: "claude-opus-4-6"},
	}})
	pinned.OverloadUntil = new(time.Now().Add(time.Hour))
	other := plazaAccount(2, 1, PlatformOpenAI, map[string]any{"Team*": "claude-sonnet-4-6"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {pinned, other}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "TeamChat", out[0].Models[0].Name)
	require.Equal(t, 3e-6, *out[0].Models[0].Pricing.InputPrice)
}

func TestPlazaMessagesDispatchKeepsNormalRoutesAndUsesForwardedModel(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI, AllowMessagesDispatch: true,
		MessagesDispatchModelConfig: OpenAIMessagesDispatchModelConfig{ExactModelMappings: map[string]string{"TeamChat": "gpt-5.4"}},
		ModelAllowlist:              GroupModelAllowlist{Enabled: true, Models: []string{"TeamChat"}},
	}
	normal := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"TeamChat": "claude-opus-4-6"})
	both := plazaAccount(2, 1, PlatformOpenAI, map[string]any{"TeamChat": "claude-sonnet-4-6", "gpt-5.4": "claude-fable-5-2"})
	out, err := newPlazaFromRecords([]Group{g}, nil, &plazaAccountRecords{accounts: map[int64][]Account{1: {normal, both}}}, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	var prices []float64
	for _, m := range out[0].Models {
		require.Equal(t, "TeamChat", m.Name)
		require.NotNil(t, m.Pricing)
		prices = append(prices, *m.Pricing.InputPrice)
	}
	require.ElementsMatch(t, []float64{5e-6, 3e-6}, prices)
}

func TestPlazaCompositeMessagesRouteRequiresOpenAIDispatch(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformComposite,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"MessagesOnly"}},
	}
	a := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"gpt-5.4": "gpt-5.4"})
	routes := []CompositeModelRoute{{GroupID: 1, PublicModel: "MessagesOnly", TargetPlatform: PlatformOpenAI,
		UpstreamModel: "gpt-5.4", Endpoint: CompositeRouteEndpointMessages, Enabled: true}}
	repo := &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}
	out, err := newPlazaFromRecords([]Group{g}, nil, repo, routes).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Empty(t, out)
	g.AllowMessagesDispatch = true
	out, err = newPlazaFromRecords([]Group{g}, nil, repo, routes).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Equal(t, "MessagesOnly", out[0].Models[0].Name)
}

func TestPlazaChecksChannelRestrictionsOnOpenAISchedulingModel(t *testing.T) {
	g := Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"Team"}}}
	a := plazaAccount(1, 1, PlatformOpenAI, map[string]any{"gpt-5.4": "gpt-5.4"})
	ch := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{1}, RestrictModels: true, BillingModelSource: BillingModelSourceRequested,
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {"Team": "gpt-5.4"}},
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}, InputPrice: new(0.000007)}},
	}
	repo := &plazaAccountRecords{accounts: map[int64][]Account{1: {a}}}
	// Responses passes the channel-mapped body model to the scheduler.
	out, err := newPlazaFromRecords([]Group{g}, []Channel{ch}, repo, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Equal(t, "Team", out[0].Models[0].Name)
	ch.ModelPricing[0].Models = []string{"Team"}
	out, err = newPlazaFromRecords([]Group{g}, []Channel{ch}, repo, nil).ListGroups(context.Background(), PlazaViewer{})
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestPlazaShowsDefaultImageTokenPriceWithAndWithoutSpecialTokenPricing(t *testing.T) {
	const model = "doubao-embedding-vision"
	group := Group{ID: 1, Platform: PlatformOpenAI}
	account := plazaAccount(1, 1, PlatformOpenAI, map[string]any{model: model})
	special, free := 0.2e-6, 0.0
	channel := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{1}, ModelPricing: []ChannelModelPricing{
		{Platform: PlatformOpenAI, Models: []string{model}, InputPrice: &special, ImageOutputPrice: &free},
	}}
	for _, tc := range []struct {
		name            string
		channels        []Channel
		textPrice       float64
		freeImageOutput bool
	}{
		{"default", nil, 0.098e-6, false}, {"partial channel override", []Channel{channel}, special, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newPlazaFromRecords([]Group{group}, tc.channels, &plazaAccountRecords{accounts: map[int64][]Account{1: {account}}}, nil)
			groups, err := svc.ListGroups(context.Background(), PlazaViewer{})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Models, 1)
			card := groups[0].Models[0].Pricing
			require.NotNil(t, card)
			require.Equal(t, &tc.textPrice, card.InputPrice)
			require.NotNil(t, card.ImageInputPrice)
			require.Equal(t, 0.252e-6, *card.ImageInputPrice)
			if tc.freeImageOutput {
				require.Equal(t, &free, card.ImageOutputPrice)
			} else {
				require.Nil(t, card.ImageOutputPrice)
			}
		})
	}
}

func TestPlazaLegacyVideoCardUsesVideoMultiplierAndActualTierUnit(t *testing.T) {
	const public, upstream = "StudioVideo", "grok-imagine-video"
	g := Group{ID: 1, Platform: PlatformGrok, AllowImageGeneration: true, RateMultiplier: 2,
		VideoRateIndependent: true, VideoRateMultiplier: 0.25, VideoPrice720P: new(0.4)}
	account := plazaAccount(1, g.ID, PlatformGrok, map[string]any{public: upstream})
	for _, mode := range []BillingMode{BillingModePerRequest, BillingModeImage} {
		t.Run(string(mode), func(t *testing.T) {
			ch := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{1}, BillingModelSource: BillingModelSourceRequested, ModelPricing: []ChannelModelPricing{
				{Platform: g.Platform, Models: []string{public}, BillingMode: mode, PerRequestPrice: new(0.12)},
			}}
			svc := newPlazaFromRecords([]Group{g}, []Channel{ch}, &plazaAccountRecords{accounts: map[int64][]Account{g.ID: {account}}}, nil)
			svc.openAIGateway.billingService = svc.billingService
			groups, err := svc.ListGroups(context.Background(), PlazaViewer{})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			model := plazaModelsByName(groups[0].Models)[public]
			require.NotNil(t, model.Pricing)
			require.Equal(t, BillingModeVideo, model.Pricing.BillingMode)
			require.Equal(t, []string{VideoBillingResolution480P, VideoBillingResolution1080P}, model.PerVideoTiers)
			apiKey := &APIKey{Group: &g, GroupID: &g.ID}
			for _, tc := range []struct {
				size     string
				perVideo bool
				price    float64
			}{
				{"480p", true, 0.12}, {"720p", false, 0.4}, {"1080p", true, 0.12},
			} {
				tier := model.Pricing.GetTierByLabel(tc.size)
				require.NotNil(t, tier)
				require.Equal(t, &tc.price, tier.PerRequestPrice)
				// A three-second video distinguishes the two units when compared with settlement.
				result := &OpenAIForwardResult{VideoCount: 1, VideoDurationSeconds: 3, VideoResolution: tc.size}
				ctx := WithResolvedTargetPlatform(context.Background(), g.Platform)
				cost := svc.openAIGateway.calculateOpenAIVideoCost(ctx, public, apiKey, result, resolveVideoRateMultiplier(apiKey, 2))
				units := 3.0
				if tc.perVideo {
					units = 1
				}
				require.InDelta(t, tc.price*0.25*units, cost.ActualCost, 1e-10)
			}
		})
	}
}
