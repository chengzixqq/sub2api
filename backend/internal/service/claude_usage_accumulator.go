package service

import (
	"math"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

type sseUsagePatch struct {
	imageInput, imageRead, imageOutput int
	thinking                           int
	hasThinking                        bool
	promptTokens                       int
	promptCacheMissTokens              *int
	inputTokens                        int
	outputTokens                       int

	cacheCreationInputTokens int
	hasCacheCreationInput    bool
	cacheReadInputTokens     int
	cacheCreation5mTokens    int
	hasCacheCreation5m       bool
	cacheCreation1hTokens    int
	hasCacheCreation1h       bool
	cacheCreation30mTokens   int
	cacheCreation12hTokens   int
}

// ClaudeStopDetails retains the upstream metadata alongside ForwardResult.Usage.
type ClaudeStopDetails struct {
	Type        string
	Category    string
	Explanation string
}

func observeClaudeStop(event gjson.Result, usage *ClaudeUsage) {
	node := event
	switch event.Get("type").Str {
	case "message_delta":
		node = event.Get("delta")
	case "message", "":
	default:
		return
	}
	if reason := node.Get("stop_reason"); reason.Type == gjson.String && reason.Str != "" {
		usage.StopReason = reason.Str
		// A completed response can correct an initial output estimate downward.
		// Sparse or non-positive terminal counters retain observed partial usage.
		if output, ok := claudeCount(event.Get("usage.output_tokens")); ok && output > 0 {
			usage.OutputTokens = output
		}
	}
	details := node.Get("stop_details")
	if !details.IsObject() {
		details = event.Get("stop_details")
	}
	if details.IsObject() {
		usage.StopDetails = &ClaudeStopDetails{Type: details.Get("type").Str, Category: details.Get("category").Str, Explanation: details.Get("explanation").Str}
	}
}

func accumulateClaudeUsage(data string, usage *ClaudeUsage) {
	if usage == nil || !gjson.Valid(data) {
		return
	}
	observeClaudeIterationEvent(data, usage)
	event := gjson.Parse(data)
	mergeSSEUsagePatch(usage, claudeEventUsagePatch(event))
}

func claudeCount(v gjson.Result) (int, bool) {
	switch v.Type {
	case gjson.Number:
		return max(int(v.Int()), 0), true
	case gjson.String:
		n, err := strconv.Atoi(strings.TrimSpace(v.Str))
		return max(n, 0), err == nil
	default:
		return 0, false
	}
}

func claudeEventUsagePatch(event gjson.Result) *sseUsagePatch {
	typ := event.Get("type").Str
	node := event.Get("usage")
	if typ == "message_start" || !node.IsObject() {
		node = event.Get("message.usage")
	}
	if !node.IsObject() {
		return nil
	}
	p := &sseUsagePatch{}
	p.inputTokens, _ = claudeCount(node.Get("input_tokens"))
	p.outputTokens, _ = claudeCount(node.Get("output_tokens"))
	p.cacheCreationInputTokens, p.hasCacheCreationInput = claudeCount(node.Get("cache_creation_input_tokens"))
	p.cacheCreation5mTokens, p.hasCacheCreation5m = claudeCount(node.Get("cache_creation.ephemeral_5m_input_tokens"))
	p.cacheCreation1hTokens, p.hasCacheCreation1h = claudeCount(node.Get("cache_creation.ephemeral_1h_input_tokens"))
	p.cacheCreation30mTokens, _ = claudeCount(node.Get("cache_creation.ephemeral_30m_input_tokens"))
	p.cacheCreation12hTokens, _ = claudeCount(node.Get("cache_creation.ephemeral_12h_input_tokens"))
	for _, field := range []string{"input_tokens_details", "prompt_tokens_details"} {
		if detail := node.Get(field + ".cache_write_tokens_details"); detail.IsObject() {
			short, _ := claudeCount(detail.Get("ttl_30m_tokens"))
			long, _ := claudeCount(detail.Get("ttl_12h_tokens"))
			p.cacheCreation30mTokens = max(p.cacheCreation30mTokens, short)
			p.cacheCreation12hTokens = max(p.cacheCreation12hTokens, long)
		}
	}
	for _, key := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if n, ok := claudeCount(node.Get(key)); ok && n > 0 {
			p.cacheReadInputTokens = n
			break
		}
	}
	p.promptTokens, _ = claudeCount(node.Get("prompt_tokens"))
	if n, ok := claudeCount(node.Get("prompt_cache_miss_tokens")); ok {
		p.promptCacheMissTokens = &n
	}
	p.imageInput, _ = claudeCount(node.Get("image_input_tokens"))
	p.imageRead, _ = claudeCount(node.Get("image_cache_read_tokens"))
	p.imageOutput, _ = claudeCount(node.Get("image_output_tokens"))
	p.thinking, p.hasThinking = claudeCount(node.Get("output_tokens_details.thinking_tokens"))
	return p
}

func mergeAnthropicUsage(dst *ClaudeUsage, src apicompat.AnthropicUsage, _ ...string) {
	p := sseUsagePatch{inputTokens: src.InputTokens,
		outputTokens: src.OutputTokens,
		promptTokens: src.PromptTokens, promptCacheMissTokens: src.PromptCacheMissTokens,
		cacheCreationInputTokens: src.CacheCreationInputTokens, hasCacheCreationInput: src.HasCacheCreationInputTokens(),
		cacheReadInputTokens: max(src.CacheReadInputTokens, 0)}
	if p.cacheReadInputTokens == 0 {
		p.cacheReadInputTokens = max(src.CachedTokens, 0)
	}
	if p.cacheReadInputTokens == 0 && src.PromptTokensDetails != nil {
		p.cacheReadInputTokens = max(src.PromptTokensDetails.CachedTokens, 0)
	}
	if p.cacheReadInputTokens == 0 && src.PromptCacheHitTokens != nil {
		p.cacheReadInputTokens = max(*src.PromptCacheHitTokens, 0)
	}
	if cc := src.CacheCreation; cc != nil {
		if n := cc.Ephemeral5mInputTokens; n != nil {
			p.cacheCreation5mTokens, p.hasCacheCreation5m = max(*n, 0), true
		}
		if n := cc.Ephemeral1hInputTokens; n != nil {
			p.cacheCreation1hTokens, p.hasCacheCreation1h = max(*n, 0), true
		}
		if n := cc.Ephemeral30mInputTokens; n != nil {
			p.cacheCreation30mTokens = max(*n, 0)
		}
		if n := cc.Ephemeral12hInputTokens; n != nil {
			p.cacheCreation12hTokens = max(*n, 0)
		}
	}
	for _, detail := range []*apicompat.AnthropicPromptTokensDetails{src.InputTokensDetails, src.PromptTokensDetails} {
		if detail != nil && detail.CacheWriteTokensDetails != nil {
			p.cacheCreation30mTokens = max(p.cacheCreation30mTokens, detail.CacheWriteTokensDetails.TTL30mTokens)
			p.cacheCreation12hTokens = max(p.cacheCreation12hTokens, detail.CacheWriteTokensDetails.TTL12hTokens)
		}
	}
	if src.OutputTokensDetails != nil {
		p.thinking, p.hasThinking = src.OutputTokensDetails.ThinkingTokens, true
	}
	mergeSSEUsagePatch(dst, &p)
}

// Keep the raw cumulative observations separate from their billable allocation.
// In particular, a 5m remainder assigned from an aggregate is not a 5m report.
type claudeCreationSnapshots struct {
	aggregate, largestFrame    int
	five, thirty, hour, twelve int
	complete                   bool
}

func creationSum(counts ...int) int {
	total := 0
	for _, n := range counts {
		total += min(max(n, 0), math.MaxInt-total)
	}
	return total
}

func (u *ClaudeUsage) mergeCreation(p *sseUsagePatch) {
	s := &u.creationSnapshots
	// Callers may resume accumulation from a materialized usage snapshot.
	if s.largestFrame == 0 {
		s.five, s.thirty = u.CacheCreation5mTokens, u.CacheCreation30mTokens
		s.hour, s.twelve = u.CacheCreation1hTokens, u.CacheCreation12hTokens
		s.largestFrame = max(u.CacheCreationInputTokens, creationSum(s.five, s.thirty, s.hour, s.twelve))
		if !u.cacheCreationInputTokensFromDetails {
			s.aggregate = max(u.CacheCreationInputTokens, 0)
		}
		s.complete = s.complete || u.cacheCreationInputTokensPresent || s.aggregate > 0 || (s.five > 0 && s.hour > 0)
	}
	s.aggregate = max(s.aggregate, p.cacheCreationInputTokens)
	s.complete = s.complete || p.hasCacheCreationInput || (p.hasCacheCreation5m && p.hasCacheCreation1h)
	frameSum := creationSum(p.cacheCreation5mTokens, p.cacheCreation30mTokens, p.cacheCreation1hTokens, p.cacheCreation12hTokens)
	s.largestFrame = max(s.largestFrame, p.cacheCreationInputTokens, frameSum)
	s.five = max(s.five, p.cacheCreation5mTokens)
	s.thirty = max(s.thirty, p.cacheCreation30mTokens)
	s.hour = max(s.hour, p.cacheCreation1hTokens)
	s.twelve = max(s.twelve, p.cacheCreation12hTokens)

	total := creationSum(s.five, s.thirty, s.hour, s.twelve)
	if s.complete {
		total = min(total, s.largestFrame)
	}
	u.CacheCreationInputTokens = max(total, s.aggregate)
	remaining := u.CacheCreationInputTokens
	u.CacheCreation12hTokens = min(s.twelve, remaining)
	remaining -= u.CacheCreation12hTokens
	u.CacheCreation1hTokens = min(s.hour, remaining)
	remaining -= u.CacheCreation1hTokens
	u.CacheCreation30mTokens = min(s.thirty, remaining)
	u.CacheCreation5mTokens = remaining - u.CacheCreation30mTokens
	if state := u.IterationUsage; state != nil {
		default5m := max(u.CacheCreation5mTokens-s.five, 0)
		if state.default5mTokens != default5m {
			updated := *state
			updated.default5mTokens = default5m
			u.IterationUsage = &updated
		}
	}
	u.cacheCreationInputTokensPresent = u.cacheCreationInputTokensPresent || p.hasCacheCreationInput
	u.cacheCreationInputTokensFromDetails = !u.cacheCreationInputTokensPresent && u.CacheCreationInputTokens > 0
}

// A matching input/prompt pair is an inclusive total. A differing input
// alongside a prompt is an independent uncached observation. A miss without
// a total can resolve an ambiguous input only when the billed cache covers it.
func (u *ClaudeUsage) mergePrompt(p *sseUsagePatch) {
	if u.promptReportedInputTokens == 0 && !u.promptTotalPresent && !u.promptMissPresent {
		u.promptReportedInputTokens = max(u.promptReportedInputTokens, u.InputTokens)
	}
	if p.promptTokens > 0 {
		if u.promptReportedInputTokens == p.promptTokens {
			u.promptReportedInputTokens = u.nextReportedInputTokens
		}
		// A late total identifies its matching native counter. All other
		// ordinary inputs still count, even when a miss arrives with the total.
		u.promptExplicitInputTokens = max(u.promptExplicitInputTokens, u.promptReportedInputTokens)
		u.promptReportedInputTokens, u.nextReportedInputTokens = 0, 0
		if u.missFrameInputTokens == p.promptTokens {
			u.missFrameInputTokens = 0
		}
		u.promptTotalTokens = max(u.promptTotalTokens, p.promptTokens)
		u.promptTotalPresent = true
	}
	if p.promptCacheMissTokens != nil {
		u.promptMissPresent = true
		u.promptCacheMissTokens = max(u.promptCacheMissTokens, *p.promptCacheMissTokens)
	}

	switch {
	case p.inputTokens <= 0:
	case p.promptTokens > 0:
		if p.inputTokens != p.promptTokens {
			u.promptExplicitInputTokens = max(u.promptExplicitInputTokens, p.inputTokens)
		}
	case p.promptCacheMissTokens != nil:
		u.missFrameInputTokens = max(u.missFrameInputTokens, p.inputTokens)
	case u.promptTotalPresent && p.inputTokens == u.promptTotalTokens:
		// Some compatible providers repeat their inclusive start counter.
	case u.promptTotalPresent || u.promptMissPresent:
		u.promptExplicitInputTokens = max(u.promptExplicitInputTokens, p.inputTokens)
	default:
		u.retainReportedInput(p.inputTokens)
	}

	billedCache := creationSum(u.CacheReadInputTokens, u.CacheCreationInputTokens)
	input := max(u.promptExplicitInputTokens, u.promptCacheMissTokens, u.promptTotalTokens-billedCache)
	ambiguous := max(u.promptReportedInputTokens, u.missFrameInputTokens)
	if !u.promptMissPresent || ambiguous-input > billedCache {
		input = max(input, ambiguous)
	}
	u.InputTokens = input
}

// Retain the largest distinct alternative in case a later prompt identifies
// the largest unresolved input as a repeated inclusive counter.
func (u *ClaudeUsage) retainReportedInput(input int) {
	if input > u.promptReportedInputTokens {
		u.nextReportedInputTokens = u.promptReportedInputTokens
		u.promptReportedInputTokens = input
	} else if input < u.promptReportedInputTokens {
		u.nextReportedInputTokens = max(u.nextReportedInputTokens, input)
	}
}

func mergeSSEUsagePatch(u *ClaudeUsage, p *sseUsagePatch) {
	if u == nil || p == nil {
		return
	}
	u.CacheReadInputTokens = max(u.CacheReadInputTokens, p.cacheReadInputTokens)
	u.mergeCreation(p)
	u.mergePrompt(p)
	u.OutputTokens = max(u.OutputTokens, p.outputTokens)
	u.ImageInputTokens = max(u.ImageInputTokens, p.imageInput)
	u.ImageCacheReadTokens = max(u.ImageCacheReadTokens, p.imageRead)
	u.ImageOutputTokens = max(u.ImageOutputTokens, p.imageOutput)
	if p.hasThinking {
		u.thinkingTokensPresent = true
		u.thinkingTokens = max(u.thinkingTokens, p.thinking)
	}
}

// Bedrock invocation metrics describe the entire prompt, while Claude input
// excludes reads and writes. Keep executor snapshots separate for compaction.
func accumulateBedrockStreamUsage(wire, raw []byte, metrics gjson.Result, typ string, u *ClaudeUsage) {
	if typ != "message_stop" || !metrics.IsObject() || gjson.GetBytes(raw, "usage").IsObject() {
		accumulateClaudeUsage(string(wire), u)
		return
	}
	accumulateClaudeUsage(string(raw), u)
	if !u.HasCompactionUsage() {
		input := max(int(metrics.Get("inputTokenCount").Int())-u.CacheReadInputTokens, 0) - u.CacheCreationInputTokens
		u.InputTokens = max(u.InputTokens, input)
		u.OutputTokens = max(u.OutputTokens, int(metrics.Get("outputTokenCount").Int()))
	}
}
