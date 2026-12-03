//go:build unit

package service

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tiktoken-go/tokenizer"
)

func meterClaudeText(m *StreamOutputMeter, s string) {
	payload, _ := json.Marshal(s)
	m.observeAnthropic([]byte(`{"type":"content_block_delta","delta":{"text":` + string(payload) + `}}`))
}

func TestStreamOutputMeterZeroUsageKeepsInterruptedContentBillable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		observe   func(*StreamOutputMeter)
		input     int
		wantInput int
	}{
		{"claude", func(m *StreamOutputMeter) {
			meterClaudeText(m, "Hello there, this is delivered text.")
			m.observeAnthropic([]byte(`{"type":"message_delta","usage":{"output_tokens":0}}`))
		}, 0, 1000},
		{"chat_zero", func(m *StreamOutputMeter) {
			m.observeOpenAI([]byte(`{"choices":[{"delta":{"content":"Hello there, this is delivered text."}}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`), "")
		}, 0, 1000},
		{"responses_failed", func(m *StreamOutputMeter) {
			m.observeOpenAI([]byte(`{"type":"response.output_text.delta","delta":"Hello there, this is delivered text."}`), "")
			m.observeOpenAI([]byte(`{"type":"response.failed","response":{"usage":{"output_tokens":0}}}`), "")
		}, 0, 1000},
		{"chat_partial_input", func(m *StreamOutputMeter) {
			m.observeOpenAI([]byte(`{"choices":[{"delta":{"content":"Hello there, this is delivered text."}}],"usage":{"prompt_tokens":123,"completion_tokens":0}}`), "")
		}, 123, 123},
		{"chat_partial_output", func(m *StreamOutputMeter) {
			m.observeOpenAI([]byte(`{"choices":[{"delta":{"content":"Hello there, this is delivered text."}}],"usage":{"prompt_tokens":123,"completion_tokens":1}}`), "")
		}, 123, 123},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m StreamOutputMeter
			tc.observe(&m)
			s := m.Snapshot()
			require.False(t, s.TerminalUsageSeen)
			terminals := []bool{s.TerminalUsageSeen}
			if tc.input == 0 {
				terminals = append(terminals, true)
			}
			for _, terminal := range terminals {
				d := DecideFailureBilling(FailureBillingInput{Usage: ClaudeUsage{InputTokens: tc.input}, OutputStarted: true, EstimatedPromptTokens: 1000,
					MeteredOutputTokens: s.MeteredOutputTokens, ReportedPartialOutput: s.ReportedPartialOutput, TerminalUsageSeen: terminal})
				require.True(t, d.Billable)
				require.Equal(t, tc.wantInput, d.Usage.InputTokens)
				require.Equal(t, s.MeteredOutputTokens, d.Usage.OutputTokens)
			}
		})
	}
}

func TestStreamOutputMeterTokenizers(t *testing.T) {
	cl, err := tokenizer.Get(tokenizer.Cl100kBase)
	require.NoError(t, err)
	o, err := tokenizer.Get(tokenizer.O200kBase)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, s string
	}{
		{"english", "The train leaves at seven. Please meet me by the station entrance."},
		{"chinese", "今天下雨了，我们一起去图书馆看书，等天气晴了再回家。"},
		{"mixed", "The server 返回了两条消息 and one warning."},
		{"go", "func main() {\n\tfmt.Println(\"hello\")\n}\n"},
		{"json", `{"id":12345,"ok":true,"tags":["alpha","beta"]}`},
		{"python", "for i in range(10):\n    print(i * i)\n"},
		{"digits", "123456789012345678901234567890"},
		{"url", "https://example.org/api/v1/items?limit=20&offset=35"},
		{"hex", "b71fae09d84c63f02b951ec4a673bf15"},
		{"base64", "7fXnR2pzBeGzJHkqZ0t1EeW3+vu/5Q=="},
		{"emoji", "🙂🎉🍊🚀🙃"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := cl.Count(tc.s)
			require.NoError(t, err)
			b, err := o.Count(tc.s)
			require.NoError(t, err)
			claude, err := claudetok.CountText(tc.s, claudetok.FamilyV48)
			require.NoError(t, err)
			for model, ref := range map[string]int{"gpt-4": a, "gpt-5": b, "claude-opus-5": claude} {
				runes := []rune(tc.s)
				for width := 1; width <= len(runes); width++ {
					m := &StreamOutputMeter{budget: &processStreamBuffers}
					for start := 0; start < len(runes); start += width {
						meterClaudeText(m, string(runes[start:min(start+width, len(runes))]))
					}
					snap := m.SnapshotForModel(model)
					m.Release()
					require.Equal(t, max(ref, snap.ContentEvents), snap.MeteredOutputTokens, "%s width %d", model, width)
				}
			}
		})
	}
}

func TestStreamOutputMeterEscapesAndSplits(t *testing.T) {
	var m, split StreamOutputMeter
	m.observeAnthropic([]byte(`{"type":"content_block_delta","delta":{"thinking":"ab\u4e2d\u6587\ud83d\ude80\n\t\"cd"}}`))
	for _, s := range []string{"ab", "中文", "🚀", "\n\t", "\"cd"} {
		meterClaudeText(&split, s)
	}
	require.Equal(t, m.Snapshot().MeteredOutputTokens, split.Snapshot().MeteredOutputTokens)
	require.GreaterOrEqual(t, m.Snapshot().MeteredOutputTokens, split.Snapshot().ContentEvents)
}
func TestStreamOutputMeterProtocols(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		observe                func(*StreamOutputMeter, []byte)
		start, delta, terminal string
	}{
		{"claude", (*StreamOutputMeter).observeAnthropic, `{"type":"message_start","message":{"usage":{"output_tokens":1}}}`, `{"type":"content_block_delta","delta":{"partial_json":"123456"}}`, `{"type":"message_delta","usage":{"output_tokens":9}}`},
		{"responses", func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }, `{"type":"response.created"}`, `{"type":"response.function_call_arguments.delta","delta":"123456"}`, `{"type":"response.incomplete","response":{"usage":{"output_tokens":9}}}`},
		{"chat", func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }, `{"choices":[{"delta":{"role":"assistant"}}]}`, `{"choices":[{"delta":{"reasoning_content":"123","tool_calls":[{"function":{"arguments":"456"}}]}}]}`, `{"choices":[],"usage":{"completion_tokens":9}}`},
		{"gemini", (*StreamOutputMeter).observeGemini, `{"candidates":[{}]}`, `{"candidates":[{"content":{"parts":[{"thought":true,"text":"123456"},{"functionCall":{"args":{"x":1}}}]}}]}`, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":9}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m StreamOutputMeter
			for _, bad := range []string{`{"type":"error","choices":[{"delta":{"content":"xxx"}}]}`, `{"error":{},"candidates":[{}],"type":"message_start"}`, `{"type":"ping"}`, "{"} {
				tc.observe(nil, []byte(bad))
				tc.observe(&m, []byte(bad))
			}
			require.Equal(t, StreamOutputMeterSnapshot{}, m.Snapshot())
			tc.observe(&m, []byte(tc.start))
			require.True(t, m.Snapshot().Accepted)
			require.False(t, m.Snapshot().TerminalUsageSeen)
			tc.observe(&m, []byte(tc.delta))
			require.GreaterOrEqual(t, m.Snapshot().MeteredOutputTokens, 2)
			tc.observe(&m, []byte(tc.terminal))
			require.True(t, m.Snapshot().TerminalUsageSeen)
			require.Equal(t, 9, m.Snapshot().ReportedPartialOutput)
		})
	}
}

func BenchmarkStreamOutputMeter(b *testing.B) {
	for _, tc := range []struct {
		name, payload string
		observe       func(*StreamOutputMeter, []byte)
	}{
		{"Claude", `{"type":"content_block_delta","delta":{"thinking":"hello\n\ud83d\ude80"}}`, (*StreamOutputMeter).observeAnthropic},
		{"Responses", `{"type":"response.reasoning_summary_text.delta","delta":"hello\n\ud83d\ude80"}`, func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }},
		{"Chat", `{"choices":[{"delta":{"content":"hello\n\ud83d\ude80","tool_calls":[{"function":{"arguments":"{\"x\":1}"}}]}}]}`, func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }},
		{"Gemini", `{"response":{"candidates":[{"content":{"parts":[{"text":"hello\n\ud83d\ude80"},{"functionCall":{"args":{"x":1}}}]}}]}}`, (*StreamOutputMeter).observeGemini},
	} {
		b.Run(tc.name, func(b *testing.B) {
			payload := []byte(tc.payload)
			var m StreamOutputMeter
			b.ReportAllocs()
			for b.Loop() {
				tc.observe(&m, payload)
			}
			if m.Snapshot().ContentEvents == 0 {
				b.Fatal("fixture produced no content")
			}
		})
	}
}

func TestStreamOutputMeterSplitDigitRuns(t *testing.T) {
	text := strings.Repeat("12345", 30)
	var whole StreamOutputMeter
	meterClaudeText(&whole, text)
	for width := 3; width <= 11; width++ {
		var split StreamOutputMeter
		for i := 0; i < len(text); i += width {
			meterClaudeText(&split, text[i:min(i+width, len(text))])
		}
		require.Equal(t, whole.Snapshot().MeteredOutputTokens, split.Snapshot().MeteredOutputTokens)
	}
}

func TestResponsesMeterDeltaTypes(t *testing.T) {
	for _, typ := range []string{"response.output_text.delta", "response.refusal.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta"} {
		var m StreamOutputMeter
		m.observeOpenAI([]byte(`{"delta":"abcdef"}`), typ)
		require.Equal(t, 1, m.Snapshot().ContentEvents, typ)
	}
}

func TestAttemptMeterIsolatedFromLateFrames(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ResetStreamOutputMeter(c)
	previous := beginUpstreamResponseModelObservation(c)
	previous.ObserveAnthropic([]byte(`{"type":"message_start"}`))
	ResetStreamOutputMeter(c)
	current := beginUpstreamResponseModelObservation(c)
	previous.ObserveAnthropic([]byte(`{"type":"message_delta","usage":{"output_tokens":99}}`))
	current.ObserveAnthropic([]byte(`{"type":"content_block_delta","delta":{"text":"abcdef"}}`))
	snap := StreamOutputMeterFor(c).Snapshot()
	require.Equal(t, 1, snap.ContentEvents)
	require.True(t, snap.Accepted)
	require.False(t, snap.TerminalUsageSeen)
	require.Zero(t, snap.ReportedPartialOutput)
	StreamOutputMeterFor(c).Release()
	require.True(t, previous.meter.Snapshot().TerminalUsageSeen)
}

func TestStreamOutputMeterSplitEventFloor(t *testing.T) {
	text := "abcdef"
	var whole StreamOutputMeter
	meterClaudeText(&whole, text)
	count := whole.Snapshot().MeteredOutputTokens
	for mask := 0; mask < 1<<(len(text)-1); mask++ {
		var split StreamOutputMeter
		start := 0
		for i := 1; i < len(text); i++ {
			if mask&(1<<(i-1)) != 0 {
				meterClaudeText(&split, text[start:i])
				start = i
			}
		}
		meterClaudeText(&split, text[start:])
		s := split.Snapshot()
		require.Equal(t, max(count, s.ContentEvents), s.MeteredOutputTokens)
	}
}
