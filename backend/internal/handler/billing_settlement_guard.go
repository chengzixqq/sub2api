package handler

import (
	"context"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// failureSettlementSink 由各 handler 家族提供，负责把决策落成自己家族的
// RecordUsageInput / OpenAIRecordUsageInput 并提交到 worker 池。
type failureSettlementSink func(service.FailureBillingDecision, *service.Account)

type guardDeps struct {
	attemptContext     *gin.Context
	openAIFamily       bool
	captureAttribution func(*service.Account) service.FailureBillingAttribution
	meter              func() service.StreamOutputMeterSnapshot
	attemptBase        string
	// estimatedPromptTokens 惰性求值：估算要扫描整个请求体（180KB body 实测
	// 15.5 ms/op、12.1 MB、216106 allocs/op），绝大多数请求是成功的，不该在
	// 热路径上无条件付这个成本。只有真的走到失败兜底计费时才调用。nil 按 0 处理。
	estimatedPromptTokens func(string) int
	observedEvents        func() int
	sink                  failureSettlementSink
	resetAttemptOutput    func()
	// upstreamUsageOnly is a request-start snapshot. The guard must not read
	// mutable settings during deferred Flush, after the request may have ended.
	upstreamUsageOnly bool
}

// failureBillingUpstreamUsageOnlySnapshot resolves the policy once while a
// request is being wired. OpenAI handlers do not carry a SettingService field;
// they use the service registered by NewGatewayHandler through the existing
// probe-settings registration path. Missing settings fail closed to false.
func failureBillingUpstreamUsageOnlySnapshot(ctx context.Context, settings *service.SettingService) bool {
	if settings == nil {
		settings = defaultProbeSettings.Load()
	}
	if settings == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return settings.GetFailureBillingUpstreamUsageOnlyCached(ctx)
}

// billingSettlementGuard 保证每个请求恰好结算一次。
//
// 网关有 73 个失败早退点（handleFailoverExhausted 36 / failoverClientGone 28 /
// *ForwardErrorAlreadyCommunicated 9），分布在 10 个文件、两个 handler 家族。
// 逐点挂钩漏一处就静默漏钱，且编译器发现不了；上游每次新增早退点还会重新漏。
// 因此改为请求内注册一次 defer：无论从哪个 return 退出都必然执行，新增早退点
// 默认被覆盖而不是默认漏钱。
type billingSettlementGuard struct {
	deps            guardDeps
	snapshot        service.StreamOutputMeterSnapshot
	videoCount      int
	pendingAttempts []pendingBillingAttempt
	attemptSink     failureSettlementSink
	settled         bool
	flushed         bool
	account         *service.Account
	ferr            *service.UpstreamFailoverError

	// forwardErr 是 Forward 返回的原始错误快照（含非 UpstreamFailoverError）。
	// 计费判定本身只用 ferr + outputStarted，这里留原始错误是为了排查
	// 「这笔失败计费到底因为什么」时不必反推，也用于区分部分结果的估算来源。
	forwardErr          error
	reportedOutputFloor int  // partial usage for the current OpenAI attempt only
	responseDelivered   bool // confirmed downstream write in this OpenAI HTTP attempt
	// outputStarted 在 Forward 返回的那一刻定格，不可惰性求值，理由见
	// ObserveForwardOutcome 的文档。
	outputStarted      bool
	usage              service.ClaudeUsage
	requestID          string
	billingModel       string
	upstreamModel      string
	imageCount         int
	imageSize          string
	imageInputSize     string
	imageOutputSize    string
	imageOutputSizes   []string
	imageSizeSource    string
	imageSizeBreakdown map[string]int
	clientDisconnect   bool
	billingMetadata    service.FailureBillingMetadata
	attribution        service.FailureBillingAttribution

	// Search calls are real upstream work and may be charged on every retry.
	// Token usage intentionally remains attempt-scoped, while search calls are
	// accumulated for the whole downstream request and settled exactly once.
	attemptNo                   int
	attemptSearchCount          int
	cumulativeSearchCount       int
	attemptNativeSearchCount    int
	cumulativeNativeSearchCount int
}

type billingSearchAttemptSnapshot struct {
	Attempt                     int
	AttemptSearchCount          int
	CumulativeSearchCount       int
	CumulativeNativeSearchCount int
}

func newBillingSettlementGuard(deps guardDeps) *billingSettlementGuard {
	if c := deps.attemptContext; c != nil {
		deps.resetAttemptOutput = billingAttemptOutputReset(c)
		deps.meter = func() service.StreamOutputMeterSnapshot { return service.StreamOutputMeterFor(c).Status() }
		if c.Request != nil {
			deps.attemptBase = service.FailureBillingAttemptBase(c.Request.Context())
		}
		openAIFamily := deps.openAIFamily
		deps.captureAttribution = func(account *service.Account) service.FailureBillingAttribution {
			endpoint := GetUpstreamEndpoint(c, account.Platform)
			if openAIFamily {
				endpoint = resolveOpenAIUpstreamEndpoint(c, account, nil)
			}
			return service.FailureBillingAttribution{AttributionCaptured: true, UpstreamEndpoint: endpoint, RequestedPublicModel: clientRequestedModel(c, "")}
		}
	}
	if deps.attemptBase == "" {
		deps.attemptBase = service.FailureBillingAttemptBase(context.Background())
	}
	deps.attemptBase += ":" + uuid.NewString()
	return &billingSettlementGuard{deps: deps}
}

// ObserveAttempt 在转发循环内每次选定账号后调用。
func (g *billingSettlementGuard) ObserveAttempt(account *service.Account) {
	if g != nil {
		g.stashAttemptSettlement()
		g.snapshot = service.StreamOutputMeterSnapshot{}
		g.videoCount = 0
		if g.deps.resetAttemptOutput != nil {
			g.deps.resetAttemptOutput()
		}
		g.account = account
		g.attemptSink = g.deps.sink
		g.ferr = nil
		g.forwardErr = nil
		g.outputStarted = false
		g.responseDelivered = false
		g.reportedOutputFloor = 0
		g.usage = service.ClaudeUsage{}
		g.requestID = ""
		g.billingModel = ""
		g.upstreamModel = ""
		g.imageCount = 0
		g.imageSize = ""
		g.imageInputSize = ""
		g.imageOutputSize = ""
		g.imageOutputSizes = nil
		g.imageSizeSource = ""
		g.imageSizeBreakdown = nil
		g.clientDisconnect = false
		g.billingMetadata = service.FailureBillingMetadata{}
		g.attribution = service.FailureBillingAttribution{}
		g.attemptNo++
		g.attemptSearchCount = 0
		g.attemptNativeSearchCount = 0
	}
}

func billingAttemptOutputReset(c *gin.Context) func() {
	return func() {
		if c != nil {
			service.ResetStreamOutputMeter(c)
			c.Set(service.GatewayUpstreamDeliveredKey, false)
		}
	}
}

// ObserveForwardOutcome 在 Forward 返回后立刻调用，同步快照两件事：
//
//   - 失败原因。必须收下全部错误，而不只是 *UpstreamFailoverError：
//     BetaBlockedError / PromptTooLongError / 「empty request」这类失败
//     ferr 为 nil，若只在 errors.As 分支里记录，Flush 会把它们当成
//     「没有错误」直接落到估算分支计费，而上游根本没收到过这个请求。
//
//   - outputStarted 必须在此刻定格。handler 后续写的错误响应体同样会让
//     c.Writer.Size() 增长，而 Flush 由 defer 触发、必然晚于那次写入；
//     惰性求值会把错误体本身误判成「上游已投递推理内容」，让 429 免计费
//     豁免 100% 失效，并把 completion 从 0 抬到 1。
//
// outputStarted 请用 forwardDeliveredStreamContent(c) 计算，不要直接传
// c.Writer.Size() != writerSizeBeforeForward——handler 层区分不了「上游投递的帧」
// 与「sub2api 自造的 keepalive ping / 错误事件帧」，只有读 service 层显式设置的
// service.GatewayUpstreamDeliveredKey 标记才准确，理由见该函数文档。
func (g *billingSettlementGuard) ObserveForwardOutcome(err error, outputStarted bool) {
	if g == nil {
		return
	}
	if g.deps.meter != nil {
		g.snapshot = g.deps.meter()
	}
	if g.deps.captureAttribution != nil && g.account != nil {
		g.attribution = g.deps.captureAttribution(g.account)
	}
	g.forwardErr = err
	g.outputStarted = outputStarted || g.responseDelivered
	if errors.Is(err, context.Canceled) {
		g.clientDisconnect = true
	}
	g.ferr = nil
	var ferr *service.UpstreamFailoverError
	if errors.As(err, &ferr) {
		g.ferr = ferr
	}
}

// ObservePartialUsage stages usage observed during the current attempt. A
// subsequent ObserveAttempt freezes reported work under a separate billing ID.
func (g *billingSettlementGuard) ObservePartialUsage(usage service.ClaudeUsage) {
	if g != nil {
		g.usage = usage.Clone()
	}
}

func (g *billingSettlementGuard) ObserveForwardResult(result *service.ForwardResult) {
	if g != nil && result != nil {
		g.ObservePartialUsage(result.Usage)
		g.imageCount = max(result.ImageCount, 0)
		g.imageSize = result.ImageSize
		g.imageInputSize = result.ImageInputSize
		g.imageOutputSize = result.ImageOutputSize
		g.imageOutputSizes = append([]string(nil), result.ImageOutputSizes...)
		g.imageSizeSource = result.ImageSizeSource
		g.imageSizeBreakdown = cloneBillingImageSizeBreakdown(result.ImageSizeBreakdown)
		g.clientDisconnect = g.clientDisconnect || result.ClientDisconnect
		g.requestID = result.RequestID
		g.upstreamModel = result.UpstreamModel
		g.billingMetadata = service.FailureBillingMetadata{
			ReasoningEffort:               failureBillingStringValue(result.ReasoningEffort),
			RequestedReasoningEffort:      failureBillingStringValue(result.RequestedReasoningEffort),
			ServiceTier:                   failureBillingStringValue(result.ServiceTier),
			UpstreamResponseModel:         result.UpstreamResponseModel,
			UpstreamResponseModelConflict: result.UpstreamResponseModelConflict,
			UpstreamResponseServiceTier:   result.UpstreamResponseServiceTier,
			UpstreamPriceMultiplier:       result.UpstreamPriceMultiplier,
		}
	}
}

func (g *billingSettlementGuard) ObserveOpenAIForwardResult(result *service.OpenAIForwardResult) billingSearchAttemptSnapshot {
	if result == nil {
		return g.searchAttemptSnapshot()
	}
	g.ObservePartialUsage(service.ClaudeUsage{
		InputTokens:              result.Usage.InputTokens,
		OutputTokens:             result.Usage.OutputTokens,
		CacheReadInputTokens:     result.Usage.CacheReadInputTokens,
		CacheCreationInputTokens: result.Usage.CacheCreationInputTokens,
		CacheCreation5mTokens:    result.Usage.CacheCreation5mTokens,
		CacheCreation1hTokens:    result.Usage.CacheCreation1hTokens,
		CacheCreation30mTokens:   result.Usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens:   result.Usage.CacheCreation12hInputTokens,
		IterationUsage:           result.Usage.IterationUsage,
		ImageInputTokens:         result.Usage.ImageInputTokens,
		ImageCacheReadTokens:     result.Usage.ImageCacheReadTokens,
		ImageOutputTokens:        result.Usage.ImageOutputTokens,
	})
	g.videoCount = result.VideoCount
	g.responseDelivered = false
	g.reportedOutputFloor = 0
	floorWithoutDelivery := result.Usage.ReportedOutputFloor > 0 && !result.Usage.RetainedAfterZero
	if (result.ClientContentDelivered || floorWithoutDelivery) &&
		!g.deps.upstreamUsageOnly && g.account != nil && !g.account.IsAnthropic() && result.ImageCount <= 0 {
		observed := g.usage
		if result.Usage.OutputFromUnclassifiedUsage {
			observed.OutputTokens = 0
		}
		if !hasFailureBillingUsage(observed) {
			g.usage = observed
			g.responseDelivered = result.ClientContentDelivered
			g.reportedOutputFloor = result.Usage.ReportedOutputFloor
		}
	}
	g.imageCount = result.ImageCount
	if g.imageCount < 0 {
		g.imageCount = 0
	}
	g.imageSize = result.ImageSize
	g.imageInputSize = result.ImageInputSize
	g.imageOutputSize = result.ImageOutputSize
	g.imageOutputSizes = append([]string(nil), result.ImageOutputSizes...)
	g.imageSizeSource = result.ImageSizeSource
	g.imageSizeBreakdown = cloneBillingImageSizeBreakdown(result.ImageSizeBreakdown)
	g.clientDisconnect = g.clientDisconnect || result.ClientDisconnect
	g.requestID = result.RequestID
	g.billingModel = result.BillingModel
	g.upstreamModel = result.UpstreamModel
	g.billingMetadata = service.FailureBillingMetadata{
		ReasoningEffort:               failureBillingStringValue(result.ReasoningEffort),
		RequestedReasoningEffort:      failureBillingStringValue(result.RequestedReasoningEffort),
		ServiceTier:                   failureBillingStringValue(result.ServiceTier),
		UpstreamResponseModel:         result.UpstreamResponseModel,
		UpstreamResponseModelConflict: result.UpstreamResponseModelConflict,
		UpstreamResponseServiceTier:   result.UpstreamResponseServiceTier,
	}

	if count := result.NativeSearchCount; count > g.attemptNativeSearchCount {
		g.cumulativeNativeSearchCount, _ = service.SaturatingSearchCountAdd(g.cumulativeNativeSearchCount, count-g.attemptNativeSearchCount)
		g.attemptNativeSearchCount = count
	}
	searchCount := service.NormalizeSearchCount(result.SearchCount)
	if result.SearchCount < 0 {
		logger.L().Warn("openai.search_count_negative_clamped",
			zap.Int("search_count", result.SearchCount),
			zap.Int("attempt", g.attemptNo),
		)
	}
	if searchCount > g.attemptSearchCount {
		delta := searchCount - g.attemptSearchCount
		g.attemptSearchCount = searchCount
		var saturated bool
		g.cumulativeSearchCount, saturated = service.SaturatingSearchCountAdd(g.cumulativeSearchCount, delta)
		if saturated {
			logger.L().Warn("openai.search_count_overflow_saturated",
				zap.Int("attempt", g.attemptNo),
				zap.Int("attempt_search_count", searchCount),
			)
		}
	}
	return g.searchAttemptSnapshot()
}

func (g *billingSettlementGuard) searchAttemptSnapshot() billingSearchAttemptSnapshot {
	if g == nil {
		return billingSearchAttemptSnapshot{}
	}
	return billingSearchAttemptSnapshot{
		Attempt:                     g.attemptNo,
		AttemptSearchCount:          g.attemptSearchCount,
		CumulativeSearchCount:       g.cumulativeSearchCount,
		CumulativeNativeSearchCount: g.cumulativeNativeSearchCount,
	}
}

func (g *billingSettlementGuard) CumulativeSearchCount() int {
	if g == nil {
		return 0
	}
	return g.cumulativeSearchCount
}

func logBillingSearchAttempt(log *zap.Logger, accountID int64, snapshot billingSearchAttemptSnapshot, forwardErr error) {
	if snapshot.AttemptSearchCount <= 0 {
		return
	}
	if log == nil {
		log = logger.L()
	}
	log.Info("openai.search_attempt_observed",
		zap.Int64("account_id", accountID),
		zap.Int("attempt", snapshot.Attempt),
		zap.Int("attempt_search_count", snapshot.AttemptSearchCount),
		zap.Int("cumulative_search_count", snapshot.CumulativeSearchCount),
		zap.Bool("forward_failed", forwardErr != nil),
	)
}

// forwardDeliveredStreamContent 判定 Forward 期间上游是否真的向客户端投递过推理内容。
//
// 只信任 service 层在观测到「上游第一帧真实内容」时设置的 service.GatewayUpstreamDeliveredKey 标记，
// 不看 writer 字节数——handler 层区分不了「上游投递的帧」与「sub2api 自造的 keepalive ping /
// 错误事件帧」(gateway_upstream_response.go 的 stream_timeout/stream_read_error 等 sendErrorEvent
// 写入点，以及 keepalive ping)，用字节启发式必然把后者误判成投递，导致挂死、零投递的上游请求也被
// 按整个估算 prompt 计费。
// 此标记仅描述投递；上游接受、部分用量及终态用量由 guard 独立观察。
func forwardDeliveredStreamContent(c *gin.Context) bool {
	if c == nil {
		return false
	}
	return c.GetBool(service.GatewayUpstreamDeliveredKey)
}

// A disconnected Anthropic compatibility stream can finish forwarding with
// partial usage and no error. Estimate the missing usage for the ledger while
// leaving the raw forward result available to the probe.
func (g *billingSettlementGuard) anthropicDisconnectSettlementResult(result *service.ForwardResult) (*service.ForwardResult, *string) {
	if result == nil || !result.ClientDisconnect || g.deps.upstreamUsageOnly || g.account == nil || !g.account.IsAnthropic() {
		return result, nil
	}
	g.ObserveForwardOutcome(nil, forwardDeliveredStreamContent(g.deps.attemptContext))
	if g.snapshot.ContentEvents == 0 || g.snapshot.TerminalUsageSeen {
		return result, nil
	}
	g.ObserveForwardResult(result)
	in := g.failureBillingInput()
	g.addEstimateInputs(&in)
	d := service.DecideFailureBilling(in)
	if d.Provenance != service.BillingProvenanceFailedEstimated {
		return result, nil
	}
	billed := *result
	billed.Usage = d.Usage
	provenance := string(d.Provenance)
	return &billed, &provenance
}

// openAISettlementResult substitutes estimated tokens only in the billing
// snapshot. Scheduling, probe observation and client bytes use the upstream
// result. The caller submits the same single usage record as before.
func (g *billingSettlementGuard) openAISettlementResult(result *service.OpenAIForwardResult) (*service.OpenAIForwardResult, *string) {
	if result == nil {
		return nil, nil
	}
	if g.forwardErr != nil && hasFailureBillingUsage(g.usage) && !result.Usage.RetainedAfterZero {
		in := g.failureBillingInput()
		if !in.UpstreamUsageOnly {
			g.addEstimateInputs(&in)
		}
		d := service.DecideFailureBilling(in)
		billed := *result
		billed.Usage.InputTokens = max(billed.Usage.InputTokens, d.Usage.InputTokens)
		billed.Usage.OutputTokens = max(billed.Usage.OutputTokens, d.Usage.OutputTokens)
		provenance := string(d.Provenance)
		return &billed, &provenance
	}
	if g.deps.upstreamUsageOnly {
		return result, nil
	}
	retained := result.Usage.RetainedAfterZero && result.ClientContentDelivered && g.account != nil && !g.account.IsAnthropic()
	if !retained && ((!g.responseDelivered && g.reportedOutputFloor <= 0) || hasFailureBillingUsage(g.usage)) {
		return result, nil
	}
	in := service.FailureBillingInput{OutputStarted: true}
	g.addEstimateInputs(&in)
	if retained {
		// An empty terminal was already classified as a placeholder by the
		// OpenAI parser. Preserve its ordinary-token floor and media subsets.
		in.TerminalUsageSeen = false
		in.ReportedPartialOutput = 0
	}
	return estimatedOpenAISettlementResult(result, in, g.reportedOutputFloor, g.forwardErr)
}

func estimatedOpenAISettlementResult(result *service.OpenAIForwardResult, in service.FailureBillingInput, reportedOutputFloor int, forwardErr error) (*service.OpenAIForwardResult, *string) {
	estimate := service.DecideFailureBilling(in)
	billed := *result
	billed.Usage.InputTokens = estimate.Usage.InputTokens
	billed.Usage.OutputTokens = max(estimate.Usage.OutputTokens, reportedOutputFloor)
	if result.Usage.RetainedAfterZero {
		billed.Usage = result.Usage.WithOrdinaryTokenFloor(estimate.Usage.InputTokens, estimate.Usage.OutputTokens)
		billed.Usage.OutputTokens = max(billed.Usage.OutputTokens, reportedOutputFloor, result.Usage.ReportedOutputFloor)
		if billed.Usage.InputTokens == result.Usage.InputTokens && billed.Usage.OutputTokens == result.Usage.OutputTokens {
			return result, nil
		}
	}
	provenance := string(service.BillingProvenanceEstimated)
	if forwardErr != nil {
		provenance = string(estimate.Provenance)
	}
	return &billed, &provenance
}

func (g *billingSettlementGuard) addEstimateInputs(in *service.FailureBillingInput) {
	model := g.billingMetadata.UpstreamResponseModel
	if c := g.deps.attemptContext; c != nil {
		m := service.StreamOutputMeterFor(c)
		model = m.EstimationModel(model, g.upstreamModel)
		g.snapshot = m.SnapshotForModel(model)
	} else if model == "" {
		model = g.upstreamModel
	}
	in.MeteredOutputTokens = g.snapshot.MeteredOutputTokens
	in.ReportedPartialOutput = g.snapshot.ReportedPartialOutput
	in.UpstreamAccepted = g.snapshot.Accepted
	in.TerminalUsageSeen = g.snapshot.TerminalUsageSeen && g.snapshot.ReportedPartialOutput > 0
	if g.deps.estimatedPromptTokens != nil {
		in.EstimatedPromptTokens = g.deps.estimatedPromptTokens(model)
	}
	if g.deps.observedEvents != nil {
		in.ObservedResponseEvents = g.deps.observedEvents()
	}
}

// MarkSettled 由成功路径调用，表示已提交正常 RecordUsage。
func (g *billingSettlementGuard) MarkSettled() {
	if g != nil {
		g.flushAttempts()
		g.settled = true
	}
}

// Flush 以 defer 方式调用。幂等。
func (g *billingSettlementGuard) Flush() {
	if g == nil || g.flushed {
		return
	}
	g.flushed = true
	if c := g.deps.attemptContext; c != nil {
		defer service.StreamOutputMeterFor(c).Release()
	}
	g.flushAttempts()
	if g.settled {
		return
	}

	// 从未选到账号 = 从未接触上游，上游不会计费。
	if g.account == nil || g.attemptSink == nil {
		return
	}

	// 上游既没返回可识别的失败响应，也没投递任何内容 = 请求没到上游或被本地拒绝，
	// 上游不会计费。BetaBlockedError 这类本地策略拒绝走这里。
	//
	// 反过来不能简化成「ferr == nil 一律不计费」：gateway_forward.go:846
	// 是流式已开始后中断的路径，ferr 为 nil 但上游已经投递过 token，
	// 那是本特性最该计费的场景，由 outputStarted 兜住。
	if !g.snapshot.Accepted && g.snapshot.ReportedPartialOutput == 0 && g.ferr == nil && !g.outputStarted && !g.clientDisconnect && !hasFailureBillingUsage(g.usage) && g.imageCount == 0 && g.cumulativeSearchCount == 0 && g.cumulativeNativeSearchCount == 0 && g.reportedOutputFloor <= 0 {
		return
	}

	in := g.failureBillingInput()
	if !in.UpstreamUsageOnly {
		g.addEstimateInputs(&in)
	}

	partialUsage := g.reportedOutputFloor > 0 && !hasFailureBillingUsage(g.usage) && g.imageCount == 0
	if partialUsage {
		// Upstream reported real work even if the transport failed before a write.
		in.Usage.InputTokens = max(in.EstimatedPromptTokens, 0)
		in.Usage.OutputTokens = max(in.ObservedResponseEvents, g.reportedOutputFloor)
	}
	decision := service.DecideFailureBilling(in)
	if partialUsage {
		decision.Provenance = service.BillingProvenanceFailedEstimated
	}
	if !decision.Billable {
		return
	}

	g.attemptSink(decision, g.account)
}

func (g *billingSettlementGuard) failureBillingInput() service.FailureBillingInput {
	return service.FailureBillingInput{
		FailureBillingMetadata:    g.billingMetadata,
		FailureBillingAttribution: g.attribution,
		RequestID:                 g.requestID,
		BillingModel:              g.billingModel,
		UpstreamModel:             g.upstreamModel,
		Usage:                     g.usage,
		SearchCount:               g.cumulativeSearchCount,
		NativeSearchCount:         g.cumulativeNativeSearchCount,
		ImageCount:                g.imageCount,
		ImageSize:                 g.imageSize,
		ImageInputSize:            g.imageInputSize,
		ImageOutputSize:           g.imageOutputSize,
		ImageOutputSizes:          append([]string(nil), g.imageOutputSizes...),
		ImageSizeSource:           g.imageSizeSource,
		ImageSizeBreakdown:        cloneBillingImageSizeBreakdown(g.imageSizeBreakdown),
		Err:                       g.ferr,
		OutputStarted:             g.outputStarted,
		ClientDisconnect:          g.clientDisconnect,
		UpstreamUsageOnly:         g.deps.upstreamUsageOnly,
		UpstreamAccepted:          g.snapshot.Accepted,
		ReportedPartialOutput:     g.snapshot.ReportedPartialOutput,
		TerminalUsageSeen:         g.snapshot.TerminalUsageSeen && g.snapshot.ReportedPartialOutput > 0,
	}
}

func cloneBillingImageSizeBreakdown(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for size, count := range in {
		out[size] = count
	}
	return out
}

func hasFailureBillingUsage(usage service.ClaudeUsage) bool {
	return usage.HasAdvisorUsage() || usage.HasCompactionUsage() || usage.InputTokens > 0 || usage.OutputTokens > 0 ||
		usage.CacheReadInputTokens > 0 || usage.CacheCreationInputTokens > 0 ||
		usage.CacheCreation5mTokens > 0 || usage.CacheCreation1hTokens > 0 ||
		usage.CacheCreation30mTokens > 0 || usage.CacheCreation12hTokens > 0 ||
		usage.ImageInputTokens > 0 || usage.ImageCacheReadTokens > 0 || usage.ImageOutputTokens > 0
}

func failureBillingStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func failureBillingStringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// claudeFailureSink 把失败计费决策落成 Claude 家族的 RecordUsageInput，
// 复用与成功路径完全相同的 RecordUsage 计费管线，不新增第二套费用计算。
//
// 成功路径可能携带切号时的 ForceCacheBilling 快照；本失败管线沿用既有策略，
// 不补该标志。相同原始 usage 在缓存计费策略生效时可能与成功路径费用不同。
func (h *GatewayHandler) claudeFailureSink(
	c *gin.Context, apiKey *service.APIKey, subscription *service.UserSubscription,
	reqModel string, channelMapping service.ChannelMappingResult, body []byte,
) failureSettlementSink {
	// 在请求 goroutine 内取快照，worker 池中不得访问 gin.Context。
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	inboundEndpoint := GetInboundEndpoint(c)
	sessionID := service.ExtractClientSessionID(c)
	requestPayloadHash := service.HashUsageRequestPayload(body)
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	pricingAt := service.GatewayTokenRequestPricingAtFromContext(c.Request.Context())
	requestedEffort := failureBillingStringValue(service.RequestedReasoningEffortFromContext(c.Request.Context()))
	return func(d service.FailureBillingDecision, account *service.Account) {
		provenance := string(d.Provenance)
		requestID := strings.TrimSpace(d.RequestID)
		if requestID == "" {
			requestID = c.Writer.Header().Get("X-Request-Id")
		}
		if d.RequestedReasoningEffort == "" {
			d.RequestedReasoningEffort = requestedEffort
		}
		result := &service.ForwardResult{
			RequestID:                     requestID,
			Usage:                         d.Usage,
			ImageCount:                    d.ImageCount,
			ImageSize:                     d.ImageSize,
			ImageInputSize:                d.ImageInputSize,
			ImageOutputSize:               d.ImageOutputSize,
			ImageOutputSizes:              append([]string(nil), d.ImageOutputSizes...),
			ImageSizeSource:               d.ImageSizeSource,
			ImageSizeBreakdown:            cloneBillingImageSizeBreakdown(d.ImageSizeBreakdown),
			Model:                         reqModel,
			UpstreamModel:                 d.UpstreamModel,
			ReasoningEffort:               failureBillingStringPointer(d.ReasoningEffort),
			RequestedReasoningEffort:      failureBillingStringPointer(d.RequestedReasoningEffort),
			ServiceTier:                   failureBillingStringPointer(d.ServiceTier),
			UpstreamResponseModel:         d.UpstreamResponseModel,
			UpstreamResponseModelConflict: d.UpstreamResponseModelConflict,
			UpstreamResponseServiceTier:   d.UpstreamResponseServiceTier,
			UpstreamPriceMultiplier:       d.UpstreamPriceMultiplier,
		}
		upstreamEndpoint := d.UpstreamEndpoint
		channelUsageFields := channelMapping.ToUsageFields(d.RequestedPublicModel, d.UpstreamModel)
		if !d.AttributionCaptured {
			upstreamEndpoint = GetUpstreamEndpoint(c, account.Platform)
			channelUsageFields = clientRequestedUsageFields(c, channelMapping, reqModel, d.UpstreamModel)
		} else if d.RequestedPublicModel == "" {
			channelUsageFields = channelMapping.ToUsageFields(reqModel, d.UpstreamModel)
		}
		logger.FromContext(c.Request.Context()).Warn("gateway.failure_billed",
			zap.String("reason", d.Reason),
			zap.String("provenance", provenance),
			zap.Int("input_tokens", d.Usage.InputTokens),
			zap.Int("output_tokens", d.Usage.OutputTokens),
		)
		h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
			if err := h.gatewayService.RecordUsage(ctx, &service.RecordUsageInput{
				Result:             result,
				APIKey:             apiKey,
				User:               apiKey.User,
				Account:            account,
				Subscription:       subscription,
				PricingAt:          pricingAt,
				InboundEndpoint:    inboundEndpoint,
				UpstreamEndpoint:   upstreamEndpoint,
				UserAgent:          userAgent,
				IPAddress:          clientIP,
				SessionID:          sessionID,
				RequestPayloadHash: requestPayloadHash,
				QuotaPlatform:      quotaPlatform,
				APIKeyService:      h.apiKeyService,
				BillingProvenance:  &provenance,
				ChannelUsageFields: channelUsageFields,
			}); err != nil {
				logger.FromContext(ctx).Log(usageBillingLogLevel(err), "gateway.failure_usage_record_failed", zap.Error(err))
			}
		})
	}
}
