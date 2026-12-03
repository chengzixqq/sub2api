package service

// GatewayUpstreamDeliveredKey 是 gin.Context 里标记「本请求上游已向客户端投递过真实推理内容」的 key。
// service 层在向客户端交付首个内容帧时设置标记，handler 层据此判定是否计费。
//
// 之所以要显式传标记而不是让 handler 自己看 writer 字节数：sub2api 自己在流式读循环挂死时也会写
// SSE 帧(keepalive ping、stream_timeout/stream_read_error 等 sendErrorEvent 错误帧),handler 层区分
// 不了这些自造帧和上游真实投递的帧,只有 service 层的读循环自己知道这个事实。
const GatewayUpstreamDeliveredKey = "gateway.upstream_delivered"

// BillingProvenance 标记用量行的计费来源与成败,写入 usage_logs.billing_provenance。
// 空值表示成功且用量来自上游,与历史行一致。
type BillingProvenance string

const (
	// BillingProvenanceEstimated 成功请求,但上游未给 usage 帧,用量为本地估算。
	BillingProvenanceEstimated BillingProvenance = "estimated"
	// BillingProvenanceFailedUpstream 失败请求,但拿到了上游真实 usage。
	BillingProvenanceFailedUpstream BillingProvenance = "failed_upstream"
	// BillingProvenanceFailedEstimated 失败请求,用量为本地估算。
	// 用于已接受、已交付或仅报告部分用量的失败请求。
	BillingProvenanceFailedEstimated BillingProvenance = "failed_estimated"
)

// FailureBillingMetadata snapshots the final attempt's effective pricing fields.
// Values, rather than response pointers, prevent retries from changing a prior
// observation after it has been handed to the settlement guard.
type FailureBillingMetadata struct {
	ReasoningEffort               string
	RequestedReasoningEffort      string
	ServiceTier                   string
	UpstreamResponseModel         string
	UpstreamResponseModelConflict bool
	UpstreamResponseServiceTier   string
	UpstreamPriceMultiplier       float64
}

// FailureBillingAttribution retains request routing values at the end of an attempt.
type FailureBillingAttribution struct {
	AttributionCaptured  bool
	UpstreamEndpoint     string
	RequestedPublicModel string
}

// FailureBillingInput contains only values needed for a failure settlement;
// it must never retain a Gin context or live upstream response.
type FailureBillingInput struct {
	FailureBillingAttribution
	FailureBillingMetadata
	RequestID              string
	BillingModel           string
	UpstreamModel          string
	Usage                  ClaudeUsage
	SearchCount            int
	NativeSearchCount      int
	ImageCount             int
	ImageSize              string
	ImageInputSize         string
	ImageOutputSize        string
	ImageOutputSizes       []string
	ImageSizeSource        string
	ImageSizeBreakdown     map[string]int
	Err                    *UpstreamFailoverError
	EstimatedPromptTokens  int
	OutputStarted          bool
	ObservedResponseEvents int
	MeteredOutputTokens    int
	ReportedPartialOutput  int
	UpstreamAccepted       bool
	TerminalUsageSeen      bool
	ClientDisconnect       bool
	// UpstreamUsageOnly disables local estimated settlement. When enabled,
	// failure billing is limited to explicit upstream token/image usage or
	// another explicit billable upstream action such as a completed search.
	UpstreamUsageOnly bool
}

// FailureBillingDecision 是决策结果。Billable 为 false 时其余字段无意义。
type FailureBillingDecision struct {
	FailureBillingAttribution
	FailureBillingMetadata
	Billable           bool
	RequestID          string
	BillingModel       string
	UpstreamModel      string
	Usage              ClaudeUsage
	SearchCount        int
	NativeSearchCount  int
	ImageCount         int
	ImageSize          string
	ImageInputSize     string
	ImageOutputSize    string
	ImageOutputSizes   []string
	ImageSizeSource    string
	ImageSizeBreakdown map[string]int
	Provenance         BillingProvenance
	Reason             string
}

// DecideFailureBilling settles explicit upstream work before applying failure estimates.
func DecideFailureBilling(in FailureBillingInput) FailureBillingDecision {
	searchCount := in.SearchCount
	if searchCount < 0 {
		searchCount = 0
	}

	// Real upstream usage is authoritative even when the terminal response is an
	// error. It must win over estimates and status-based no-charge heuristics.
	imageCount := in.ImageCount
	if imageCount < 0 {
		imageCount = 0
	}
	baseDecision := failureBillingDecisionBase(in, searchCount, imageCount)
	reportedOutput := in.Usage.OutputTokens
	in.Usage.OutputTokens = max(reportedOutput, in.ReportedPartialOutput)
	if in.Usage.InputTokens > 0 || in.Usage.OutputTokens > 0 ||
		in.Usage.CacheReadInputTokens > 0 || in.Usage.CacheCreationInputTokens > 0 ||
		in.Usage.CacheCreation5mTokens > 0 || in.Usage.CacheCreation1hTokens > 0 ||
		in.Usage.CacheCreation30mTokens > 0 || in.Usage.CacheCreation12hTokens > 0 ||
		in.Usage.ImageInputTokens > 0 || in.Usage.ImageCacheReadTokens > 0 ||
		in.Usage.ImageOutputTokens > 0 || in.Usage.HasAdvisorUsage() || in.Usage.HasCompactionUsage() || imageCount > 0 {
		baseDecision.Billable = true
		baseDecision.Usage = in.Usage.Clone()
		baseDecision.Provenance = BillingProvenanceFailedUpstream
		baseDecision.Reason = "upstream_usage"
		if !in.UpstreamUsageOnly && !in.TerminalUsageSeen && (in.OutputStarted || in.UpstreamAccepted || in.MeteredOutputTokens > 0 || in.ReportedPartialOutput > 0) {
			u := &baseDecision.Usage
			if !hasReportedFailureInput(*u) && imageCount == 0 && in.EstimatedPromptTokens > 0 {
				u.InputTokens = in.EstimatedPromptTokens
				baseDecision.Provenance = BillingProvenanceFailedEstimated
				baseDecision.Reason = "partial_usage_estimated_input"
			}
			if output := max(in.MeteredOutputTokens, in.ReportedPartialOutput); output > reportedOutput {
				u.OutputTokens = output
				baseDecision.Provenance = BillingProvenanceFailedEstimated
				baseDecision.Reason = "partial_usage_metered_output"
			}
		}
		return baseDecision
	}

	// A completed upstream search is a real billable action even when the
	// terminal response contains no token usage. If content was delivered (or
	// the client disconnected mid-stream), keep the existing conservative token
	// estimate and add the real search surcharge to the same settlement row.
	if (searchCount > 0 || in.NativeSearchCount > 0) && (!in.TerminalUsageSeen || in.OutputStarted || in.MeteredOutputTokens > 0) && (in.OutputStarted || in.ClientDisconnect) {
		if in.UpstreamUsageOnly {
			// The search itself is an explicit upstream billable action, but the
			// token portion would be locally estimated. Keep the action for the
			// settlement row and let the dedicated search branch below preserve
			// its real upstream provenance.
			baseDecision.Billable = true
			baseDecision.Provenance = BillingProvenanceFailedUpstream
			baseDecision.Reason = "upstream_search"
			return baseDecision
		}
		promptTokens := in.EstimatedPromptTokens
		if promptTokens < 0 {
			promptTokens = 0
		}
		completionTokens := max(in.ObservedResponseEvents, in.MeteredOutputTokens)
		if completionTokens < 1 {
			completionTokens = 1
		}
		baseDecision.Billable = true
		baseDecision.Usage = ClaudeUsage{InputTokens: promptTokens, OutputTokens: completionTokens}
		baseDecision.Provenance = BillingProvenanceFailedEstimated
		baseDecision.Reason = "interrupted_stream_with_upstream_search"
		return baseDecision
	}

	if searchCount > 0 || in.NativeSearchCount > 0 {
		baseDecision.Billable = true
		baseDecision.Provenance = BillingProvenanceFailedUpstream
		baseDecision.Reason = "upstream_search"
		return baseDecision
	}

	// 不计费边界:请求从未进入推理,上游不会计费。
	if in.Err != nil && !in.OutputStarted {
		switch {
		case in.Err.IsCredentialFailure():
			return FailureBillingDecision{Reason: "credential_failure"}
		case in.Err.Scope == GatewayFailureScopeRequest:
			return FailureBillingDecision{Reason: "request_rejected"}
		case in.Err.StatusCode == 401 || in.Err.StatusCode == 403:
			return FailureBillingDecision{Reason: "credential_failure"}
		case in.Err.StatusCode == 429 && !in.UpstreamAccepted:
			return FailureBillingDecision{Reason: "rate_limited_before_inference"}
		}
	}

	if in.TerminalUsageSeen && !in.OutputStarted && in.MeteredOutputTokens <= 0 {
		return FailureBillingDecision{Reason: "terminal_zero_usage"}
	}
	if !in.OutputStarted && !in.ClientDisconnect && !in.UpstreamAccepted {
		return FailureBillingDecision{Reason: "no_output_no_usage"}
	}
	if in.UpstreamUsageOnly {
		return FailureBillingDecision{Reason: "estimated_disabled"}
	}

	promptTokens := in.EstimatedPromptTokens
	if promptTokens < 0 {
		promptTokens = 0
	}

	// 到这里必然是「投递过内容但没拿到终止 usage 帧」的中断流:completion 下限为 1,
	// 防止一次已部分投递的响应变成免费请求(new-api conservativeInterruptedStreamUsage)。
	completionTokens := max(in.ObservedResponseEvents, in.MeteredOutputTokens)
	if completionTokens < 1 {
		completionTokens = 1
	}

	baseDecision.Billable = true
	baseDecision.Usage = ClaudeUsage{InputTokens: promptTokens, OutputTokens: completionTokens}
	baseDecision.Provenance = BillingProvenanceFailedEstimated
	baseDecision.Reason = "interrupted_stream"
	if !in.OutputStarted && !in.ClientDisconnect && in.UpstreamAccepted {
		baseDecision.Reason = "accepted_no_output"
		baseDecision.Usage.OutputTokens = max(in.MeteredOutputTokens, 1)
	}
	return baseDecision
}

func failureBillingDecisionBase(in FailureBillingInput, searchCount, imageCount int) FailureBillingDecision {
	return FailureBillingDecision{
		FailureBillingMetadata:    in.FailureBillingMetadata,
		FailureBillingAttribution: in.FailureBillingAttribution,
		RequestID:                 in.RequestID,
		BillingModel:              in.BillingModel,
		UpstreamModel:             in.UpstreamModel,
		SearchCount:               searchCount,
		NativeSearchCount:         in.NativeSearchCount,
		ImageCount:                imageCount,
		ImageSize:                 in.ImageSize,
		ImageInputSize:            in.ImageInputSize,
		ImageOutputSize:           in.ImageOutputSize,
		ImageOutputSizes:          append([]string(nil), in.ImageOutputSizes...),
		ImageSizeSource:           in.ImageSizeSource,
		ImageSizeBreakdown:        cloneFailureImageSizeBreakdown(in.ImageSizeBreakdown),
	}
}

func cloneFailureImageSizeBreakdown(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for size, count := range in {
		out[size] = count
	}
	return out
}
