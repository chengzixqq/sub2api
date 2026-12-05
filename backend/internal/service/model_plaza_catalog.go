package service

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/typesafe"
)

// A public ID can be rewritten by a composite route before channel mapping
// and account selection. Keep these IDs separate from the name in the DTO.
type plazaRoute struct {
	platform string
	model    string
	// /messages can select by a group fallback while forwarding an account's
	// explicit mapping of the original body model.
	messagesFallback string
	// Account-owned composite aliases must stay on explicitly claiming accounts.
	claimed bool
}

type plazaAccountSource struct {
	account     *Account
	credentials *Account
	metadata    *UpstreamModelMetadataSnapshot
	// Finite model IDs declared by this account or its platform catalogue.
	ids map[string]struct{}
	// A complete upstream list can rule out missing targets. Persisted
	// capability metadata on ordinary accounts is only a partial catalogue.
	upstreamIDs map[string]struct{}
	// Accounts accepting arbitrary names provide evidence only for their own
	// published targets (or a group route explicitly assigned to the account).
	unrestricted bool
}

type plazaForwardModels struct {
	billing, upstream    string
	account, credentials *Account
}

func plazaConcreteID(id string) bool {
	return id != "" && !strings.Contains(id, "*")
}

// FilterForListing returns an administrator's spelling for exact allowlist
// entries. Account mappings and composite routes can be case-sensitive, so
// retain the original spellings of matching concrete catalogue entries.
func plazaListedIDs(allowlist GroupModelAllowlist, ids map[string]struct{}) []string {
	source := slices.Sorted(maps.Keys(ids))
	if !allowlist.Enabled {
		return source
	}
	byName := make(map[string][]string, len(source))
	for _, id := range source {
		key := strings.ToLower(id)
		byName[key] = append(byName[key], id)
	}
	// Exact group selections also provide finite public names for prefix
	// composite routes and wildcard channel/account mappings. Routing proves
	// availability after this projection.
	for _, id := range allowlist.Models {
		id = strings.TrimSpace(id)
		if _, known := byName[strings.ToLower(id)]; !known && plazaConcreteID(id) {
			source = append(source, id)
		}
	}
	var listed []string
	for _, id := range allowlist.FilterForListing(source) {
		if actual := byName[strings.ToLower(id)]; len(actual) != 0 {
			listed = append(listed, actual...)
		} else {
			listed = append(listed, id)
		}
	}
	return listed
}

// cachedPlazaModelIDs only reads the already populated raw upstream cache. Use
// the same URL, credential headers, proxy and format as the original request.
// Agent identity auth can create a task and shadow auth requires a parent
// lookup; their persisted account snapshots remain available to discovery.
func (s *OpenAIGatewayService) cachedPlazaModelIDs(ctx context.Context, a *Account) []string {
	if s == nil || !a.IsOpenAI() || a.IsShadow() || a.IsOpenAIAgentIdentity() {
		return nil
	}
	read := func(r *openAIModelsRequest, err error) []string {
		if err != nil {
			return nil
		}
		cached, _ := s.openAIModelsCache.get(buildOpenAIModelsCacheKey(*r), time.Now())
		if cached == nil {
			return nil
		}
		ids, _ := extractUpstreamModelIDsWithSelector(cached.Body, func(entry upstreamModelEntry) string {
			if r.standardModelsList {
				return entry.ID
			}
			return entry.Slug
		})
		return ids
	}
	if a.IsOpenAIApiKey() {
		if ids := read(s.standardModelsRequest(ctx, a, a)); ids != nil {
			return ids
		}
	}
	version := CodexCanonicalClientVersion()
	if s.settingService != nil {
		version = s.settingService.GetOpenAICodexClientVersion(ctx)
	}
	return read(s.codexModelsRequest(ctx, a, a, version))
}

type plazaObservation struct {
	ids      []string
	complete bool
	metadata *UpstreamModelMetadataSnapshot
}

func (s *ModelPlazaService) observedModelIDs(ctx context.Context, a *Account) plazaObservation {
	snapshot := a.GetUpstreamModelMetadataSnapshot()
	if ids := s.openAIGateway.cachedPlazaModelIDs(ctx, a); ids != nil {
		return plazaObservation{ids: ids, complete: true, metadata: snapshot}
	}
	if snapshot != nil {
		return plazaObservation{ids: slices.Collect(maps.Keys(snapshot.Models)), metadata: snapshot}
	}
	return plazaObservation{}
}

func plazaAccountModelSource(a, credentials *Account, observed plazaObservation, forPinnedList bool) plazaAccountSource {
	src := plazaAccountSource{account: a, credentials: credentials, metadata: observed.metadata, ids: make(map[string]struct{})}
	add := func(id string) {
		if id = strings.TrimSpace(id); plazaConcreteID(id) {
			src.ids[id] = struct{}{}
		}
	}
	for _, id := range observed.ids {
		add(id)
	}
	// A pin can publish the names its partial snapshot confirms. Inference
	// can rule out an unlisted target only with a complete upstream list.
	if observed.complete || forPinnedList {
		src.upstreamIDs = maps.Clone(src.ids)
	} else {
		defaults := StaticPlatformModelIDs(a.Platform)
		switch a.Platform {
		case PlatformDeepseek:
			defaults = deepseekServableModels
		case PlatformMiniMax:
			defaults = MiniMaxModelIDs()
		}
		for _, id := range defaults {
			add(id)
		}
	}
	if a.IsBedrock() {
		for id := range domain.DefaultBedrockModelMapping {
			add(id)
		}
	}
	if a.IsOpenAIPassthroughEnabled() && !a.IsOpenAIPassthroughModelFilterEnabled() {
		src.unrestricted = true
		return src
	}
	mapping := a.GetModelMapping()
	src.unrestricted = len(mapping) == 0
	for id := range mapping {
		add(id)
	}
	return src
}

type plazaCompositeRoutes struct {
	routes    []CompositeModelRoute
	endpoints []string
	ownership map[string]CompositeModelOwnership
}

func (s *ModelPlazaService) compositeCatalog(ctx context.Context, g *Group) (plazaCompositeRoutes, error) {
	var catalog plazaCompositeRoutes
	if g.Platform != PlatformComposite {
		return catalog, nil
	}
	routes, err := s.routeRepo.ListByGroup(ctx, g.ID, false)
	if err != nil {
		return catalog, err
	}
	catalog.endpoints = []string{CompositeRouteEndpointAny, CompositeRouteEndpointMessages}
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		catalog.routes = append(catalog.routes, route)
		endpoint := normalizeCompositeRouteEndpoint(route.Endpoint)
		if !slices.Contains(catalog.endpoints, endpoint) {
			catalog.endpoints = append(catalog.endpoints, endpoint)
		}
	}
	// As in Resolve, ownership depends on persistent group membership, including
	// temporarily unavailable accounts. Only viewer-authorized accounts supply IDs.
	members, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, &g.ID, domain.ConcretePlatformIDs(), false)
	if err != nil {
		return catalog, err
	}
	catalog.ownership = make(map[string]CompositeModelOwnership)
	for i := range members {
		for model, target := range stringMappingFromRaw(members[i].Credentials["model_mapping"]) {
			if !plazaConcreteID(model) || strings.TrimSpace(target) == "" {
				continue
			}
			owner := catalog.ownership[model]
			owner.addClaim(&members[i])
			catalog.ownership[model] = owner
		}
	}
	return catalog, nil
}

func (c plazaCompositeRoutes) resolve(g *Group, public string) []plazaRoute {
	if g.Platform != PlatformComposite {
		target := plazaRoute{platform: g.Platform, model: public}
		targets := []plazaRoute{target}
		if (g.Platform == PlatformOpenAI && g.AllowMessagesDispatch) || g.Platform == PlatformGrok {
			if dispatch := g.ResolveMessagesDispatchModel(public); dispatch != "" {
				target.messagesFallback = dispatch
				targets = append(targets, target)
			}
		}
		return targets
	}
	var targets []plazaRoute
	for _, endpoint := range c.endpoints {
		var target plazaRoute
		if route, matched := matchCompositeRoute(c.routes, public, endpoint); matched {
			target = plazaRoute{platform: route.TargetPlatform, model: strings.TrimSpace(route.UpstreamModel)}
			if target.model == "" {
				target.model = public
			}
		} else {
			decision := compositeFallbackDecision(CompositeRouteDecision{PublicModel: public}, c.ownership[public])
			if decision.OAuthAmbiguous() {
				continue
			}
			if !decision.Matched {
				// The HTTP handlers use the detector after a non-OAuth ambiguity.
				platform, ok := DetectModelPlatform(public)
				if !ok {
					continue
				}
				decision.TargetPlatform = platform
			}
			target = plazaRoute{platform: decision.TargetPlatform, model: public, claimed: decision.Source == CompositeRouteSourceAccount}
		}
		if endpoint == CompositeRouteEndpointMessages && target.platform == PlatformOpenAI {
			if !g.AllowMessagesDispatch {
				continue
			}
			target.messagesFallback = g.ResolveMessagesDispatchModel(target.model)
		}
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	return targets
}

// A pinned model list can supply additional declared names, including when
// a healthy peer serves the model for a temporarily overloaded pin.
func (s *ModelPlazaService) pinnedPlazaSources(ctx context.Context, g *Group, observed map[int64]plazaObservation) ([]plazaAccountSource, error) {
	cfg := g.CodexModelsManifestConfig
	if g.Platform != PlatformOpenAI || !cfg.Enabled {
		return nil, nil
	}
	members, err := s.accountRepo.ListByGroup(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	var pins []plazaAccountSource
	for i := range members {
		a := &members[i]
		if a.Platform != PlatformOpenAI || !slices.Contains(cfg.AccountIDs, a.ID) ||
			!isPinnedCodexModelsAccountUsable(a) || !accountDispatchAllows(ctx, a, &g.ID, true) {
			continue
		}
		observation, ok := observed[a.ID]
		if !ok {
			observation = s.observedModelIDs(ctx, a)
		}
		if observation.ids != nil {
			pins = append(pins, plazaAccountModelSource(a, a, observation, true))
		}
	}
	return pins, nil
}

func (src plazaAccountSource) publishes(model string) bool {
	target := model
	if !src.unrestricted {
		var matched bool
		target, matched = projectedOpenAIModelTarget(src.account, model)
		if !matched {
			return false
		}
	}
	_, listed := src.upstreamIDs[strings.TrimSpace(target)]
	return listed
}

func (s *ModelPlazaService) groupModels(ctx context.Context, g *Group, official map[string]*PlazaOfficialPricing) ([]PlazaModel, error) {
	ctx, err := withAccountDispatchSelection(ctx, s.accountRepo, &g.ID)
	if err != nil {
		return nil, err
	}
	base, err := s.accountRepo.ListSchedulableByGroupID(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	platform := g.Platform
	if platform == PlatformComposite {
		platform = ""
	}
	mixed := platform == PlatformAnthropic || platform == PlatformGemini
	accounts, err := accountDispatchCandidates(ctx, s.accountRepo, &g.ID, platform, base, mixed)
	if err != nil {
		return nil, err
	}
	if platform == PlatformOpenAI || platform == "" {
		ctx = s.openAIGateway.withOpenAIQuotaAutoPauseContext(ctx)
	}
	accounts = slices.DeleteFunc(accounts, func(a Account) bool {
		paused, _ := evaluateOpenAIQuotaAutoPause(ctx, &a)
		grokPaused, _ := shouldAutoPauseGrokAccountByQuota(&a)
		return !a.IsSchedulable() || paused || grokPaused ||
			(g.RequirePrivacySet && !a.IsPrivacySet()) || !isConcreteRequestPlatform(a.Platform) ||
			(platform != "" && a.Platform != platform && (!mixed || !a.IsMixedSchedulingEnabled()))
	})
	parents, err := s.shadowCredentialAccounts(ctx, accounts)
	if err != nil {
		return nil, err
	}
	accounts = slices.DeleteFunc(accounts, func(a Account) bool {
		return !parentHealthyForShadow(&a, func(id int64) *Account { return parents[id] })
	})
	if len(accounts) == 0 {
		return nil, nil
	}
	observed := make(map[int64]plazaObservation, len(accounts))
	for i := range accounts {
		observed[accounts[i].ID] = s.observedModelIDs(ctx, &accounts[i])
	}
	pins, err := s.pinnedPlazaSources(ctx, g, observed)
	if err != nil {
		return nil, err
	}
	routes, err := s.compositeCatalog(ctx, g)
	if err != nil {
		return nil, err
	}
	channels, err := s.resolver.channelService.loadCache(ctx)
	if err != nil {
		return nil, err
	}
	if channels.loadErr != nil {
		return nil, channels.loadErr
	}
	ch := channels.channelByGroupID[g.ID]
	if ch != nil && !ch.IsActive() {
		ch = nil
	}

	// Keep the public quote options in a stable order across repository reads.
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ID < accounts[j].ID })
	sources := make(map[string][]plazaAccountSource)
	ids := make(map[string]struct{})
	for i := range accounts {
		a := &accounts[i]
		p := g.Platform
		if p == PlatformComposite {
			p = a.Platform
		}
		credentials := a
		if a.IsShadow() {
			credentials = parents[*a.ParentAccountID]
		}
		src := plazaAccountModelSource(a, credentials, observed[a.ID], false)
		sources[p] = append(sources[p], src)
		maps.Copy(ids, src.ids)
	}
	for _, pin := range pins {
		for id := range pin.ids {
			if pin.publishes(id) {
				ids[id] = struct{}{}
			}
		}
	}
	// Only configured concrete names can expand a wildcard. Each candidate
	// must still reach an authorized account and its accepted target below.
	for _, card := range g.ModelPricing {
		for _, id := range card.Models {
			if plazaConcreteID(id) {
				ids[id] = struct{}{}
			}
		}
	}
	for p := range sources {
		if ch != nil {
			for id := range ch.ModelMapping[p] {
				ids[id] = struct{}{}
			}
			for _, card := range ch.ModelPricing {
				if card.Platform == p {
					for _, id := range card.Models {
						if plazaConcreteID(id) {
							ids[id] = struct{}{}
						}
					}
				}
			}
		}
	}
	for _, route := range routes.routes {
		if normalizeCompositeRouteMatchType(route.MatchType) == CompositeRouteMatchExact {
			ids[route.PublicModel] = struct{}{}
		}
	}
	if g.ModelRoutingEnabled {
		for id, accountIDs := range g.ModelRouting {
			if slices.ContainsFunc(accounts, func(a Account) bool { return slices.Contains(accountIDs, a.ID) }) {
				ids[id] = struct{}{}
			}
		}
	}
	if (g.Platform == PlatformOpenAI && g.AllowMessagesDispatch) || g.Platform == PlatformGrok {
		for id := range g.MessagesDispatchModelConfig.ExactModelMappings {
			ids[id] = struct{}{}
		}
		for _, id := range claude.DefaultModelIDs() {
			if g.ResolveMessagesDispatchModel(id) != "" {
				ids[id] = struct{}{}
			}
		}
	}
	var anthropic []Account
	for _, src := range sources[PlatformAnthropic] {
		if src.account.Platform == PlatformAnthropic {
			anthropic = append(anthropic, *src.account)
		}
	}
	variants := (ModelCatalog{accounts: anthropic}).AnthropicLongContextVariants(g, slices.Collect(maps.Keys(ids)))
	for _, id := range variants {
		ids[id] = struct{}{}
	}

	type key struct{ platform, public string }
	models := make(map[key][]PlazaModel)
	quotes := make(map[plazaQuoteKey]PlazaModel)
	for _, id := range plazaListedIDs(g.ModelAllowlist, ids) {
		public := strings.TrimSpace(id)
		if !plazaConcreteID(public) || !g.ModelAllowlist.Allows(public) {
			continue
		}
		for _, route := range routes.resolve(g, public) {
			request := route.model
			if route.platform == PlatformAnthropic {
				request = normalizeClaudeCodeLongContextModel(request)
			}
			mapping := ChannelMappingResult{MappedModel: request}
			var lookup *channelLookup
			if ch != nil {
				lookup = &channelLookup{channel: ch, cache: channels, platform: route.platform}
				mapping = resolveMapping(lookup, g.ID, request)
			}
			selectModel := request
			if domain.UsesOpenAIGateway(route.platform) {
				selectModel = mapping.MappedModel
			}
			if route.messagesFallback != "" {
				selectModel = route.messagesFallback
			}
			if lookup != nil && ch.RestrictModels {
				selectionMapping := resolveMapping(lookup, g.ID, selectModel)
				if basis := billingModelForRestriction(mapping.BillingModelSource, selectModel, selectionMapping.MappedModel); basis != "" && checkRestricted(lookup, g.ID, basis) {
					continue
				}
			}
			for _, src := range sources[route.platform] {
				forward, ok := src.serves(ctx, g, public, route, selectModel, mapping)
				if !ok {
					continue
				}
				if lookup != nil && ch.RestrictModels && mapping.BillingModelSource == BillingModelSourceUpstream {
					upstream := resolveAccountUpstreamModel(src.account, selectModel)
					if domain.UsesOpenAIGateway(route.platform) {
						upstream = resolveOpenAIAccountUpstreamModelForRequest(src.account, selectModel, false)
					}
					if checkRestricted(lookup, g.ID, upstream) {
						continue
					}
				}
				m := s.modelQuote(ctx, g, public, route.platform, mapping, forward, quotes, official)
				k := key{route.platform, public}
				if !slices.ContainsFunc(models[k], func(existing PlazaModel) bool { return reflect.DeepEqual(existing, m) }) {
					models[k] = append(models[k], m)
				}
			}
		}
	}
	out := make([]PlazaModel, 0, len(models))
	for _, options := range models {
		out = append(out, options...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].Platform < out[j].Platform
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Parent credentials affect a shadow's eligibility and billing rules. The
// parent's catalogue and dispatch permissions belong to the parent.
func (s *ModelPlazaService) shadowCredentialAccounts(ctx context.Context, accounts []Account) (map[int64]*Account, error) {
	ids := make(map[int64]struct{})
	for i := range accounts {
		if accounts[i].IsShadow() {
			ids[*accounts[i].ParentAccountID] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	parents, err := s.accountRepo.GetByIDs(ctx, slices.Collect(maps.Keys(ids)))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Account, len(parents))
	for _, parent := range parents {
		if parent != nil {
			byID[parent.ID] = parent
		}
	}
	return byID, nil
}

func (src plazaAccountSource) serves(ctx context.Context, g *Group, public string, route plazaRoute, selectModel string, mapping ChannelMappingResult) (plazaForwardModels, bool) {
	a := src.account
	if route.claimed && !explicitModelMappingClaims(*a, public) {
		return plazaForwardModels{}, false
	}
	forward := mapping.MappedModel
	if domain.UsesOpenAIGateway(route.platform) {
		if !a.IsModelSupported(selectModel) {
			return plazaForwardModels{}, false
		}
	} else if !gatewayAccountSupportsModel(a, selectModel) {
		return plazaForwardModels{}, false
	}
	if a.Platform != route.platform && route.platform == PlatformGemini && !mixedListingModelAllowed(route.platform, selectModel) {
		return plazaForwardModels{}, false
	}
	if src.unrestricted && !a.IsBedrock() {
		evidenceModel := forward
		if route.messagesFallback != "" {
			evidenceModel = selectModel
		}
		if _, known := src.ids[evidenceModel]; !known &&
			(!modelRoutingAppliesToTargetPlatform(route.platform) || !slices.Contains(g.GetRoutingAccountIDs(selectModel), a.ID)) {
			return plazaForwardModels{}, false
		}
	}
	if !a.IsSchedulableForModelWithContext(ctx, selectModel) {
		return plazaForwardModels{}, false
	}
	if a.IsTypeSafe() && forward != typesafe.JevLatestModel {
		return plazaForwardModels{}, false
	}
	billing := forward
	upstream := resolveAccountUpstreamModel(a, forward)
	if route.messagesFallback != "" {
		billing = resolveOpenAIForwardModel(a, NormalizeOpenAICompatRequestedModel(forward), route.messagesFallback)
		upstream = normalizeOpenAIModelForUpstream(a, billing)
	} else if domain.UsesOpenAIGateway(route.platform) {
		billing, upstream = resolveOpenAIForwardMappedModels(a, forward, false)
	}
	if a.IsBedrock() {
		if _, ok := ResolveBedrockModelID(a, forward); !ok {
			return plazaForwardModels{}, false
		}
	}
	if route.platform == PlatformAnthropic && route.model != selectModel {
		_, explicitlyListed := src.ids[route.model]
		if !explicitlyListed && !src.metadata.supportsAnthropicLongContext(upstream) {
			return plazaForwardModels{}, false
		}
	}
	if !plazaConcreteID(upstream) || (a.Platform == PlatformOpenCodeGo && IsOpenCodeUnsupportedModel(upstream)) {
		return plazaForwardModels{}, false
	}
	if a.IsGrok() && (isGrokImageGenerationModel(upstream) || isGrokVideoBillingModel(upstream)) {
		if eligible, _ := a.GrokMediaGenerationEligibility(); !eligible {
			return plazaForwardModels{}, false
		}
	}
	if !GroupAllowsImageGeneration(g) && domain.UsesOpenAIGateway(route.platform) &&
		(isOpenAIImageGenerationModel(public) || isOpenAIImageGenerationModel(upstream) || (route.platform == PlatformGrok && isGrokVideoBillingModel(upstream))) {
		return plazaForwardModels{}, false
	}
	if (route.platform == PlatformGemini || route.platform == PlatformAntigravity) && GeminiImageGenerationDenied(g, nil, public, selectModel, upstream) {
		return plazaForwardModels{}, false
	}
	if src.upstreamIDs != nil {
		if _, ok := src.upstreamIDs[upstream]; !ok {
			return plazaForwardModels{}, false
		}
	}
	return plazaForwardModels{billing: billing, upstream: upstream, account: a, credentials: src.credentials}, true
}
