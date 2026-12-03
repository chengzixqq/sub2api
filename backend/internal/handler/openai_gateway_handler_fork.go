package handler

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/tidwall/sjson"
)

type openAIWSTurnPayloadFingerprint struct {
	mu   sync.Mutex
	hash string
}

func (p *openAIWSTurnPayloadFingerprint) freeze(payload []byte) {
	hash := service.HashUsageRequestPayload(payload)
	p.mu.Lock()
	p.hash = hash
	p.mu.Unlock()
}

func (p *openAIWSTurnPayloadFingerprint) current() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hash
}

type openAIWSSearchTurnState struct {
	attemptCounts   map[int]int
	nativeAttempts  map[int]int
	nativeTotal     int
	cumulative      int
	failureBillable bool
	settleFailure   func(int, int)
}

type openAIWSSearchLedger struct {
	mu    sync.Mutex
	turns map[int]*openAIWSSearchTurnState
}

type openAIWSSearchSnapshot struct {
	Turn                        int
	Attempt                     int
	AttemptSearchCount          int
	CumulativeSearchCount       int
	CumulativeNativeSearchCount int
	Saturated                   bool
}

func (l *openAIWSSearchLedger) observe(turn, attempt, searchCount, nativeCount int, failureBillable bool, settleFailure func(int, int)) openAIWSSearchSnapshot {
	if turn <= 0 {
		turn = 1
	}
	if attempt <= 0 {
		attempt = 1
	}
	searchCount = service.NormalizeSearchCount(searchCount)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.turns == nil {
		l.turns = make(map[int]*openAIWSSearchTurnState)
	}
	state := l.turns[turn]
	if state == nil {
		state = &openAIWSSearchTurnState{attemptCounts: make(map[int]int)}
		l.turns[turn] = state
	}
	previous := state.attemptCounts[attempt]
	saturated := false
	if searchCount > previous {
		delta := searchCount - previous
		state.attemptCounts[attempt] = searchCount
		state.cumulative, saturated = service.SaturatingSearchCountAdd(state.cumulative, delta)
	}
	if nativeCount > state.nativeAttempts[attempt] {
		if state.nativeAttempts == nil {
			state.nativeAttempts = make(map[int]int)
		}
		state.nativeTotal, _ = service.SaturatingSearchCountAdd(state.nativeTotal, nativeCount-state.nativeAttempts[attempt])
		state.nativeAttempts[attempt] = nativeCount
	}
	if settleFailure != nil {
		state.settleFailure = settleFailure
	}
	state.failureBillable = state.failureBillable || failureBillable
	return openAIWSSearchSnapshot{
		Turn:                        turn,
		Attempt:                     attempt,
		AttemptSearchCount:          state.attemptCounts[attempt],
		CumulativeSearchCount:       state.cumulative,
		CumulativeNativeSearchCount: state.nativeTotal,
		Saturated:                   saturated,
	}
}

func (l *openAIWSSearchLedger) consume(turn int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.turns[turn]
	if state == nil {
		return 0
	}
	delete(l.turns, turn)
	return state.cumulative
}

func (l *openAIWSSearchLedger) settleFailure(turn int) bool {
	l.mu.Lock()
	state := l.turns[turn]
	if state != nil {
		delete(l.turns, turn)
	}
	l.mu.Unlock()
	if state == nil || (state.cumulative <= 0 && state.nativeTotal <= 0 && !state.failureBillable) || state.settleFailure == nil {
		return false
	}
	state.settleFailure(state.cumulative, state.nativeTotal)
	return true
}

func (l *openAIWSSearchLedger) flush() {
	l.mu.Lock()
	states := make([]*openAIWSSearchTurnState, 0, len(l.turns))
	for turn, state := range l.turns {
		states = append(states, state)
		delete(l.turns, turn)
	}
	l.mu.Unlock()
	for _, state := range states {
		if state != nil && (state.cumulative > 0 || state.nativeTotal > 0 || state.failureBillable) && state.settleFailure != nil {
			state.settleFailure(state.cumulative, state.nativeTotal)
		}
	}
}

func openAIForwardResultHasActualBillableUsage(result *service.OpenAIForwardResult) bool {
	if result == nil {
		return false
	}
	u := result.Usage
	return u.HasAdvisorUsage() || u.HasCompactionUsage() || u.InputTokens > 0 || u.OutputTokens > 0 ||
		u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 ||
		u.ImageInputTokens > 0 || u.ImageOutputTokens > 0 ||
		result.ImageCount > 0 || result.VideoCount > 0 ||
		result.NativeSearchCount > 0 || result.SearchCount > 0 || result.WebSearchCalls > 0 || result.AudioUsage != nil
}

func openAIWSSettlementResult(ctx context.Context, account *service.Account, result *service.OpenAIForwardResult, body []byte) (*service.OpenAIForwardResult, *string) {
	if !account.IsOpenAI() || !result.NeedsContentEstimate() ||
		(result.UpstreamTerminalEvent != "response.completed" && result.UpstreamTerminalEvent != "response.done") ||
		failureBillingUpstreamUsageOnlySnapshot(ctx, nil) {
		return result, nil
	}
	// The response.create fields match the HTTP request apart from its discriminator.
	request, err := sjson.DeleteBytes(body, "type")
	if err != nil {
		request = body
	}
	model := result.UpstreamResponseModel
	if model == "" {
		model = result.UpstreamModel
	}
	output := 0
	if local := result.WSOutputEstimate; local != nil {
		model = local.Model
		output = local.Tokens
	}
	estimate := service.FailureBillingInput{OutputStarted: true, MeteredOutputTokens: output, EstimatedPromptTokens: service.EstimateFailurePromptTokensForModel(service.PlatformOpenAI, model, request)}
	return estimatedOpenAISettlementResult(result, estimate, 0, nil)
}

func openAIWSTurnRequestID(base string, turn int) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "ws-" + uuid.NewString()
	}
	if turn <= 0 {
		turn = 1
	}
	return fmt.Sprintf("%s:turn:%d", base, turn)
}
