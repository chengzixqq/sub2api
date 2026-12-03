//go:build unit

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tiktoken-go/tokenizer"
)

func TestInterruptedEstimateUsesObservedModel(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	m := StreamOutputMeterFor(c)
	t.Cleanup(m.Release)
	observer := beginUpstreamResponseModelObservation(c)
	observer.ObserveAnthropic([]byte(`{"type":"message_start","message":{"model":"claude-opus-4-7"}}`))
	observer.ObserveAnthropic([]byte(`{"type":"content_block_delta","delta":{"thinking":"Please review "}}`))
	observer.ObserveAnthropic([]byte(`{"type":"content_block_delta","delta":{"partial_json":"the example."}}`))
	want, err := claudetok.CountText("Please review the example.", claudetok.FamilyV47)
	require.NoError(t, err)
	require.Equal(t, want, m.Snapshot().MeteredOutputTokens)
}

func TestFailureEstimateMappedClaude(t *testing.T) {
	body := []byte(`{"model":"client-alias","messages":[{"role":"user","content":" Hello!  \n"}]}`)
	want, err := claudetok.CountMessage(" Hello!  \n", claudetok.FamilyV48)
	require.NoError(t, err)
	require.Equal(t, want+2, EstimateFailurePromptTokensForModel(PlatformOpenAI, "claude-opus-5-5", body))
}

func TestFailureRawTextUsesMappedTokenizer(t *testing.T) {
	const raw = "请 summarize this 🎉"
	claude, err := claudetok.CountText(raw, claudetok.FamilyV47)
	require.NoError(t, err)
	require.Equal(t, claude, EstimateFailurePromptTokensForModel(PlatformOpenAI, "us.anthropic.claude-opus-4-7", []byte(raw)))
	codec, err := tokenizer.Get(tokenizer.Cl100kBase)
	require.NoError(t, err)
	gpt, err := codec.Count(raw)
	require.NoError(t, err)
	require.Equal(t, gpt, EstimateFailurePromptTokensForModel(PlatformOpenAI, "gpt-4", []byte(raw)))
}

func TestStreamEstimateOverflowAndRelease(t *testing.T) {
	budget := &streamBufferBudget{limit: streamBufferLimit * 2}
	m := &StreamOutputMeter{budget: budget}
	defer m.Release()
	prefix := strings.Repeat("hello ", streamBufferLimit/6)
	// Put a four-byte rune across the byte limit so the suffix starts with a whole rune.
	prefix += strings.Repeat("x", streamBufferLimit-len(prefix)-2)
	suffix := "🚀 suffix"
	meterClaudeText(m, prefix+suffix)
	count, err := claudetok.CountText(prefix, claudetok.FamilyV3)
	require.NoError(t, err)
	proxy := estimateCalibratedText(prefix)
	want := count + (estimateCalibratedText(suffix)*count+proxy/2)/proxy
	require.Equal(t, want, m.SnapshotForModel("claude-sonnet-4-6").MeteredOutputTokens)
	require.LessOrEqual(t, budget.used.Load(), int64(streamBufferLimit))
	require.Positive(t, budget.used.Load())
	m.Release()
	m.Release()
	meterClaudeText(m, "late frame")
	require.Zero(t, budget.used.Load())
}

func TestConcurrentStreamBufferBudget(t *testing.T) {
	budget := &streamBufferBudget{limit: streamBufferLimit * 2}
	text := strings.Repeat("hello! ", streamBufferLimit/7)
	exact, err := claudetok.CountText(text, claudetok.FamilyV3)
	require.NoError(t, err)
	var overflow StreamOutputMeter
	meterClaudeText(&overflow, text)
	fallback := overflow.Snapshot().MeteredOutputTokens
	require.NotEqual(t, exact, fallback)
	var meters [8]StreamOutputMeter
	var wg sync.WaitGroup
	for i := range meters {
		m := &meters[i]
		m.budget = budget
		wg.Go(func() { meterClaudeText(m, text) })
	}
	wg.Wait()
	require.LessOrEqual(t, budget.used.Load(), budget.limit)
	var buffered int
	for i := range meters {
		n := meters[i].SnapshotForModel("claude-sonnet-4-6").MeteredOutputTokens
		require.Contains(t, []int{exact, fallback}, n)
		if n == exact {
			buffered++
		}
	}
	require.Equal(t, 2, buffered)
	for i := range meters {
		m := &meters[i]
		wg.Go(m.Release)
	}
	wg.Wait()
	require.Zero(t, budget.used.Load())
}

func TestConcurrentTokenizedSettlements(t *testing.T) {
	const text = "Correctly count the delivered output. 你好 🌷"
	models := []string{"claude-sonnet-4-6", "claude-opus-5", "gpt-4", "gpt-5"}
	budget := &streamBufferBudget{limit: 8 * 256}
	var wg sync.WaitGroup
	for _, model := range models {
		want := countStreamPrefix(text, model)
		for range 2 {
			wg.Go(func() {
				m := &StreamOutputMeter{budget: budget}
				defer m.Release()
				meterClaudeText(m, text)
				if got := m.SnapshotForModel(model).MeteredOutputTokens; got != want {
					t.Errorf("%s counted %d tokens, want %d", model, got, want)
				}
			})
		}
	}
	wg.Wait()
	require.Zero(t, budget.used.Load())
}

func TestClaudeStructuredPrompt(t *testing.T) {
	body := []byte(`{"model":"alias","system":[{"type":"text","text":"System notes \t"}],"messages":[{"role":"user","content":[{"type":"text","text":"A question\n"}]},{"role":"assistant","content":[{"type":"text","text":"I will check. "},{"type":"tool_use","name":"check","input":{ "a" : 1 }}]},{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"done\n"}]}]}],"tools":[{"name":"check","input_schema":{"type":"object"}}]}`)
	want := 4 * 6 // One system frame and three message frames.
	for _, part := range []string{"System notes", "A question", "I will check. ", `{"a":1}`, "done", `{"name":"check","input_schema":{"type":"object"}}`} {
		n, err := claudetok.CountText(part, claudetok.FamilyV48)
		require.NoError(t, err)
		want += n
	}
	require.Equal(t, want, EstimateFailurePromptTokensForModel(PlatformAnthropic, "claude-opus-5", body))
}

func TestNativeOpenAIFailurePrompt(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5","input":"请 summarize this 🎉"}`)
	for _, tc := range []struct {
		model string
		enc   tokenizer.Encoding
	}{
		{"gpt-4", tokenizer.Cl100kBase}, {"gpt-4o", tokenizer.O200kBase}, {"gpt-4.1-mini", tokenizer.O200kBase}, {"gpt-5", tokenizer.O200kBase}, {"codex-mini-latest", tokenizer.O200kBase}, {"chatgpt-latest", tokenizer.O200kBase}, {"o3-mini", tokenizer.O200kBase},
	} {
		codec, err := tokenizer.Get(tc.enc)
		require.NoError(t, err)
		count, err := codec.Count("请 summarize this 🎉")
		require.NoError(t, err)
		require.Equal(t, count, EstimateFailurePromptTokensForModel(PlatformOpenAI, tc.model, body), tc.model)
		m := &StreamOutputMeter{budget: &processStreamBuffers}
		meterClaudeText(m, "请 summarize this 🎉")
		require.Equal(t, count, m.SnapshotForModel(tc.model).MeteredOutputTokens, tc.model)
		m.Release()
		gemini := []byte(`{"contents":[{"parts":[{"text":"请 summarize this 🎉"}]}]}`)
		require.Equal(t, count, EstimateFailurePromptTokensForModel(PlatformGemini, tc.model, gemini), tc.model)
	}
}

func TestCountTokensUsesAccountMapping(t *testing.T) {
	const input = "请 summarize these notes.   \n"
	for _, tc := range []struct{ alias, upstream string }{
		{"client-chat", "us.anthropic.claude-opus-5[1m]"},
		{"claude-opus-5", "deepseek-chat"},
	} {
		body, err := json.Marshal(map[string]any{"model": tc.alias, "messages": []map[string]string{{"role": "user", "content": input}}})
		require.NoError(t, err)
		account := &Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{tc.alias: tc.upstream}}}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		svc := new(OpenAIGatewayService)
		require.NoError(t, svc.ForwardCountTokensAsAnthropic(t.Context(), c, account, body, ""))
		var want int
		if tc.alias == "client-chat" {
			want, err = claudetok.CountMessage("请 summarize these notes.", claudetok.FamilyV48)
		} else {
			want, err = EstimateGrokCountTokens(body)
		}
		require.NoError(t, err)
		require.Equal(t, want, int(gjson.GetBytes(rec.Body.Bytes(), "input_tokens").Int()))
	}
}

func TestEstimateBodyAndTextLimits(t *testing.T) {
	for _, tc := range []struct{ model, format string }{
		{"claude-opus-5", `{"model":"alias","messages":[{"role":"user","content":"%s"}]}`},
		{"gpt-5", `{"model":"alias","input":"%s"}`},
		{"gemini-pro", `{"contents":[{"parts":[{"text":"%s"}]}]}`},
	} {
		body := []byte(fmt.Sprintf(tc.format, strings.Repeat("x", maxEstimableTextBytes+1)))
		require.Zero(t, EstimateFailurePromptTokensForModel("", tc.model, body), tc.model)
	}
	body := make([]byte, maxEstimableBodyBytes+1)
	require.Zero(t, EstimateFailurePromptTokensForModel("", "claude-opus-5", body))
}

func TestNativeClaudeMeterIncludesDrainedContent(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: "second"}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		m := StreamOutputMeterFor(c)
		defer m.Release()
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(anthropicStreamWithMidStreamText()))}
		s := newToolNameSplitGatewayService()
		const model = "claude-sonnet-4-6"
		if passthrough {
			_, _ = s.handleStreamingResponseAnthropicAPIKeyPassthrough(t.Context(), resp, c, &Account{}, time.Now(), model)
		} else {
			_, _ = s.handleStreamingResponse(t.Context(), resp, c, &Account{}, time.Now(), model, model, false)
		}
		want, err := claudetok.CountText("firstsecond", claudetok.FamilyV3)
		require.NoError(t, err)
		snap := m.Snapshot()
		require.True(t, writer.failed)
		require.Equal(t, 2, snap.ContentEvents)
		require.Equal(t, want, snap.MeteredOutputTokens)
		require.Equal(t, 42, snap.ReportedPartialOutput)
	}
}

func TestOpenAIMeterCountsObservedContentAndDrainsUsage(t *testing.T) {
	const first = "Please check the first result. 统计"
	const second = "discard the second result"
	encode := func(payload any) string {
		t.Helper()
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		return "data: " + string(data) + "\n\n"
	}
	for _, route := range []string{"responses", "passthrough", "chat"} {
		t.Run(route, func(t *testing.T) {
			writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: second}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			m := StreamOutputMeterFor(c)
			t.Cleanup(m.Release)
			svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
			var stream strings.Builder
			for _, delta := range []string{first, second} {
				if route == "chat" {
					stream.WriteString(encode(map[string]any{"model": "gpt-4", "choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": delta}}}}))
				} else {
					stream.WriteString("event: response.output_text.delta\n")
					stream.WriteString(encode(map[string]string{"delta": delta}))
				}
			}
			if route == "chat" {
				stream.WriteString("data: {\"model\":\"gpt-4\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":42}}\n\ndata: [DONE]\n\n")
			} else {
				stream.WriteString("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-4\",\"usage\":{\"input_tokens\":7,\"output_tokens\":42}}}\n\n")
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream.String()))}
			switch route {
			case "chat":
				_, _ = svc.streamRawChatCompletions(c, resp, account, "client-alias", "gpt-5", "gpt-5", nil, nil, time.Now(), 128)
			case "passthrough":
				_, _ = svc.handleStreamingResponsePassthrough(t.Context(), resp, c, account, time.Now(), "client-alias", "gpt-5")
			default:
				_, _ = svc.handleStreamingResponse(t.Context(), resp, c, account, time.Now(), "client-alias", "gpt-5")
			}
			require.True(t, writer.failed)
			require.Contains(t, writer.Body.String(), first)
			require.NotContains(t, writer.Body.String(), second)
			snap := m.Snapshot()
			codec, err := tokenizer.Get(tokenizer.Cl100kBase)
			require.NoError(t, err)
			want, err := codec.Count(first + second)
			require.NoError(t, err)
			require.Equal(t, 2, snap.ContentEvents)
			require.Equal(t, want, snap.MeteredOutputTokens)
			require.Equal(t, 42, snap.ReportedPartialOutput)
		})
	}
}

func BenchmarkStreamEstimateAppend(b *testing.B) {
	payload := []byte(`{"type":"content_block_delta","delta":{"text":"Please check the local estimate. "}}`)
	m := &StreamOutputMeter{budget: &processStreamBuffers}
	b.ReportAllocs()
	for b.Loop() {
		if len(m.buffer)+len(payload) > streamBufferLimit {
			m.Release()
			m = &StreamOutputMeter{budget: &processStreamBuffers}
		}
		m.observeAnthropic(payload)
	}
	m.Release()
}

func BenchmarkStreamEstimateSettlement(b *testing.B) {
	text := strings.Repeat("统计 the delivered output. ", 4096)
	for _, model := range []string{"claude-opus-5", "gpt-5", "gemini-pro"} {
		b.Run(model, func(b *testing.B) {
			m := &StreamOutputMeter{budget: &processStreamBuffers}
			defer m.Release()
			meterClaudeText(m, text)
			m.SnapshotForModel(model) // Warm the immutable vocabulary.
			b.ReportAllocs()
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				m.countedBytes = 0 // A cold settlement of the same bounded prefix.
				m.SnapshotForModel(model)
			}
		})
	}
}

func TestBudgetDenialDuringGrowth(t *testing.T) {
	budget := &streamBufferBudget{limit: 256}
	m := &StreamOutputMeter{budget: budget}
	prefix := strings.Repeat("alpha ", 30)
	meterClaudeText(m, prefix)
	require.Equal(t, int64(256), budget.used.Load())
	suffix := strings.Repeat("beta ", 90)
	meterClaudeText(m, suffix)
	require.Equal(t, int64(256), budget.used.Load())
	full := prefix + suffix
	codec, err := tokenizer.Get(tokenizer.O200kBase)
	require.NoError(t, err)
	want, err := codec.Count(full[:256])
	require.NoError(t, err)
	require.Equal(t, want+estimateCalibratedText(full[256:]), m.SnapshotForModel("gpt-5").MeteredOutputTokens)
	m.Release()
	require.Zero(t, budget.used.Load())
}

func TestResetReleasesAttemptBuffer(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	budget := &streamBufferBudget{limit: 512}
	old := &StreamOutputMeter{budget: budget}
	c.Set(streamOutputMeterKey, old)
	meterClaudeText(old, "a captured prefix")
	require.Positive(t, budget.used.Load())
	ResetStreamOutputMeter(c)
	meterClaudeText(old, "late frame")
	require.Zero(t, budget.used.Load())
	require.Empty(t, StreamOutputMeterFor(c).Snapshot())
}

func TestClaudePromptMediaContribution(t *testing.T) {
	for _, block := range []string{
		`{"type":"image","source":{"type":"url","url":"https://example.org/photo.png"}}`,
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}`,
		`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"YWJj"}}`,
	} {
		const format = `{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"image"}%s]}]}`
		bare, with := []byte(fmt.Sprintf(format, "")), []byte(fmt.Sprintf(format, ","+block))
		old, err := EstimateGrokCountTokens(bare)
		require.NoError(t, err)
		media, err := EstimateGrokCountTokens(with)
		require.NoError(t, err)
		require.Equal(t, media-old, EstimateFailurePromptTokensForModel(PlatformAnthropic, "claude-opus-5", with)-EstimateFailurePromptTokensForModel(PlatformAnthropic, "claude-opus-5", bare))
	}
}

func TestWSMeterPreservesTokenizedTurn(t *testing.T) {
	m := &StreamOutputMeter{budget: &processStreamBuffers}
	m.observeOpenAI([]byte(`{"type":"response.output_text.delta","delta":"你好 hello world"}`), "")
	result := &OpenAIForwardResult{UpstreamTerminalEvent: "response.completed", ClientContentDelivered: true, UpstreamResponseModel: "gpt-4o"}
	result.estimateWSTurnOutput(&Account{Platform: PlatformOpenAI}, m, "claude-opus-5")
	m.Release()
	codec, err := tokenizer.Get(tokenizer.O200kBase)
	require.NoError(t, err)
	want, err := codec.Count("你好 hello world")
	require.NoError(t, err)
	require.Equal(t, &WSOutputEstimate{Model: "gpt-4o", Tokens: want}, result.WSOutputEstimate)
}

func TestMappedClaudeGeminiCountTokens(t *testing.T) {
	body := []byte(`{"systemInstruction":{"parts":[{"text":"Read.  " }]},"contents":[{"role":"user","parts":[{"text":"Hi 🌷  "}]},{"role":"model","parts":[{"text":"Hi 🌷  "}]}]}`)
	want := 3 * 6
	for _, text := range []string{"Read.", "Hi 🌷", "Hi 🌷  "} {
		n, err := claudetok.CountText(text, claudetok.FamilyV48)
		require.NoError(t, err)
		want += n
	}
	require.Equal(t, want, estimateGeminiCountTokensForModel(body, "claude-opus-5"))
	require.Equal(t, want, EstimateFailurePromptTokensForModel(PlatformAntigravity, "claude-opus-5", body))
	require.Equal(t, estimateGeminiCountTokens(body), estimateGeminiCountTokensForModel(body, "gemini-pro"))
}

func TestSingleClaudeMessageUsesMeasuredFrame(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-6", "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-haiku-5-5"} {
		rules := claudetok.MessageRulesForModel(model)
		for _, input := range []string{"", "  ", "code{} 中文 🎉 \n"} {
			body, err := json.Marshal(map[string]any{"model": "alias", "messages": []map[string]string{{"role": "user", "content": input}}})
			require.NoError(t, err)
			n, err := claudetok.CountText(rules.Text("user", input), rules.Family)
			require.NoError(t, err)
			require.Equal(t, n+rules.Frame, EstimateFailurePromptTokensForModel(PlatformAnthropic, model, body), model)
		}
	}
}

func TestInterruptedAnthropicSettlementCountsObservedOutput(t *testing.T) {
	const model = "claude-sonnet-4-6"
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		for _, mode := range []string{"buffered", "client_disconnect"} {
			t.Run(route+"/"+mode, func(t *testing.T) {
				streaming := mode == "client_disconnect"
				events := 200
				if streaming {
					events++
				}
				var upstream, text strings.Builder
				upstream.WriteString("event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_example","model":"claude-sonnet-4-6","role":"assistant","content":[]}}` + "\n\n")
				upstream.WriteString("event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n")
				for i := range events {
					delta := fmt.Sprintf("Observed sample %03d. ", i)
					text.WriteString(delta)
					fmt.Fprintf(&upstream, "event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`+"\n\n", delta)
				}
				writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: "Observed sample 001."}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				m := StreamOutputMeterFor(c)
				t.Cleanup(m.Release)
				reader := &errAfterReader{strings.NewReader(upstream.String()), io.ErrUnexpectedEOF}
				resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(reader)}
				svc := newToolNameSplitGatewayService()
				var forwardErr error
				switch route {
				case "chat/completions":
					if streaming {
						_, forwardErr = svc.handleCCStreamingFromAnthropic(resp, c, model, model, nil, time.Now())
					} else {
						_, forwardErr = svc.handleCCBufferedFromAnthropic(resp, c, model, model, nil, time.Now())
					}
				case "responses":
					if streaming {
						_, forwardErr = svc.handleResponsesStreamingResponse(resp, c, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
					} else {
						_, forwardErr = svc.handleResponsesBufferedStreamingResponse(resp, c, model, model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
					}
				case "messages":
					if streaming {
						_, forwardErr = svc.handleStreamingResponse(t.Context(), resp, c, &Account{}, time.Now(), model, model, false)
					} else {
						_, forwardErr = svc.handleNonStreamingResponse(t.Context(), resp, c, &Account{}, model, model)
					}
				}
				require.Zero(t, reader.data.Len())
				if streaming {
					require.True(t, writer.failed)
					require.Contains(t, writer.Body.String(), "Observed sample 000.")
					require.NotContains(t, writer.Body.String(), "Observed sample 001.")
				} else {
					require.Error(t, forwardErr)
					require.NotContains(t, writer.Body.String(), "Observed sample")
				}
				snapshot := m.Snapshot()
				require.False(t, snapshot.TerminalUsageSeen)
				var failover *UpstreamFailoverError
				errors.As(forwardErr, &failover)
				decision := DecideFailureBilling(FailureBillingInput{
					Err:                   failover,
					OutputStarted:         c.GetBool(GatewayUpstreamDeliveredKey),
					ClientDisconnect:      writer.failed,
					UpstreamAccepted:      snapshot.Accepted,
					MeteredOutputTokens:   snapshot.MeteredOutputTokens,
					ReportedPartialOutput: snapshot.ReportedPartialOutput,
					TerminalUsageSeen:     snapshot.TerminalUsageSeen,
				})
				want, err := claudetok.CountText(text.String(), claudetok.FamilyV3)
				require.NoError(t, err)
				require.Greater(t, want, events)
				require.True(t, decision.Billable)
				require.Equal(t, want, decision.Usage.OutputTokens)
				require.Equal(t, events, snapshot.ContentEvents)
				t.Logf("events=%d output=%d", events, decision.Usage.OutputTokens)
			})
		}
	}
}
