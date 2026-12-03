//go:build unit

package service

import (
	"context"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"github.com/tiktoken-go/tokenizer"
)

func meterTokenFrames(enc tokenizer.Codec, s string) []string {
	ids, _, _ := enc.Encode(s)
	var frames []string
	var pending []uint
	for _, id := range ids {
		pending = append(pending, id)
		piece, err := enc.Decode(pending)
		if err == nil && utf8.ValidString(piece) && !strings.ContainsRune(piece, utf8.RuneError) {
			frames = append(frames, piece)
			pending = pending[:0]
		}
	}
	if len(pending) > 0 {
		piece, _ := enc.Decode(pending)
		frames = append(frames, piece)
	}
	return frames
}

func TestStreamOutputMeterExpandedCorpus(t *testing.T) {
	cl, err := tokenizer.Get(tokenizer.Cl100kBase)
	require.NoError(t, err)
	o, err := tokenizer.Get(tokenizer.O200kBase)
	require.NoError(t, err)
	samples := map[string]string{
		"en_prose":    strings.Repeat("The quarterly report shows that revenue increased by twelve percent, while operating costs remained flat. We recommend continuing the current strategy and reviewing the results again next quarter. ", 6),
		"zh_prose":    strings.Repeat("根据本季度的报告，收入增长了百分之十二，而运营成本基本持平。我们建议继续执行当前策略，并在下个季度再次评估结果。", 6),
		"ja_prose":    strings.Repeat("今四半期の報告によると、売上は十二パーセント増加し、運営コストは横ばいでした。現在の戦略を継続することをお勧めします。", 6),
		"ko_prose":    strings.Repeat("이번 분기 보고서에 따르면 매출은 12퍼센트 증가했으며 운영 비용은 변동이 없었습니다. ", 6),
		"ru_prose":    strings.Repeat("Согласно отчёту за этот квартал, выручка выросла на двенадцать процентов, а операционные расходы остались на прежнем уровне. ", 6),
		"md_mixed":    strings.Repeat("## 结论\n\n- `GatewayService.Forward` 在 failover 时会重试 3 次\n- See https://example.org/docs/api/v1/items?limit=20&offset=35 for details\n\n| name | value |\n|---|---|\n| p99 | 123.45ms |\n", 4),
		"uuid_list":   strings.Repeat("3f2b8c1e-9a4d-4e7b-b1c2-5d6e7f8a9b0c\n", 12),
		"numbers_csv": strings.Repeat("1024,3.14159,-42,2026-12-03T08:13:55Z,0.000123,99.5%\n", 12),
		"whitespace":  strings.Repeat("if x:\n        return\n\n\n    else:\n        pass\n", 12),
		"punct":       strings.Repeat("=>!==&&||::->...?.;;{}[]()<><=>=+=-=*=/=%=^=~|&", 8),
		"emoji_zwj":   strings.Repeat("👨‍👩‍👧‍👦🏳️‍🌈👍🏽🧑🏻‍💻", 8),
		"long_idents": strings.Repeat("handleStreamingResponseAnthropicAPIKeyPassthrough(upstreamResponseModelObserverFromContext, billingSettlementGuardAttempt)\n", 8),
		"path_list":   strings.Repeat("backend/internal/service/gateway_upstream_response.go\nbackend/internal/handler/billing_settlement_guard.go\n", 8),
		"tool_json":   strings.Repeat(`{"command":"git diff 90acea872 HEAD -- backend/internal/service/gateway_usage_billing.go","description":"Read diff","timeout":120000}`, 6),
	}
	samples["go_code"] = strings.Repeat("func main() {\n\tfmt.Println(\"hello\")\n}\n", 20)
	samples["base64"] = strings.Repeat("7fXnR2pzBeGzJHkqZ0t1EeW3+vu/5Q==", 12)
	samples["hex"] = strings.Repeat("b71fae09d84c63f02b951ec4a673bf15", 12)
	extendedCorpus := extendedUsageCorpus()
	require.Len(t, extendedCorpus, 83)
	for name, sample := range extendedCorpus {
		samples["extended:"+name] = sample
	}
	type ratioSample struct {
		name  string
		ratio float64
	}
	extendedRatios := make([]ratioSample, 0, len(extendedCorpus))
	for _, path := range []string{
		"stream_output_meter.go",
		"../handler/billing_settlement_guard.go",
		"../../go.mod",
		"claude_usage_accumulator_test.go",
		"../../../docs/BILLING_FAILURE_PARITY.md",
	} {
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		samples["file:"+path] = string(content)
	}
	for name, s := range samples {
		var whole StreamOutputMeter
		meterClaudeText(&whole, s)
		a, _ := cl.Count(s)
		b, _ := o.Count(s)
		frames := meterTokenFrames(o, s)
		var tok StreamOutputMeter
		for _, f := range frames {
			if f != "" {
				meterClaudeText(&tok, f)
			}
		}
		ws, ts := whole.Snapshot(), tok.Snapshot()
		baseline := max(a, b)
		ratio := float64(ws.MeteredOutputTokens) / float64(baseline)
		if strings.HasPrefix(name, "extended:") {
			extendedRatios = append(extendedRatios, ratioSample{name, ratio})
		}
		t.Logf("%s cl100k=%d o200k=%d meter=%d ratio=%.2f replay=%d", name, a, b, ws.MeteredOutputTokens, ratio, ts.MeteredOutputTokens)
		if ws.MeteredOutputTokens < max(a, b) {
			t.Errorf("meter=%d is below tokenizer lower bound %d for %s", ws.MeteredOutputTokens, max(a, b), name)
		}
		if strings.Contains(name, "en_prose") {
			require.LessOrEqual(t, ratio, 2.2, name)
		}
		require.Equal(t, max(ws.MeteredOutputTokens, ts.ContentEvents), ts.MeteredOutputTokens, name)
		minFramed := ws.MeteredOutputTokens
		for _, enc := range []tokenizer.Codec{cl, o} {
			var framed StreamOutputMeter
			for _, frame := range meterTokenFrames(enc, s) {
				if frame != "" {
					meterClaudeText(&framed, frame)
				}
			}
			minFramed = min(minFramed, framed.Snapshot().MeteredOutputTokens)
		}
		var shortFrames StreamOutputMeter
		runes := []rune(s)
		for i := 0; i < len(runes); i += 5 {
			meterClaudeText(&shortFrames, string(runes[i:min(i+5, len(runes))]))
		}
		minFramed = min(minFramed, shortFrames.Snapshot().MeteredOutputTokens)
		if minFramed < baseline {
			t.Errorf("framed meter=%d is below tokenizer lower bound %d for %s", minFramed, baseline, name)
		}
	}
	sort.Slice(extendedRatios, func(i, j int) bool { return extendedRatios[i].ratio < extendedRatios[j].ratio })
	for i := 0; i < min(10, len(extendedRatios)); i++ {
		t.Logf("lowest extended corpus ratio %s %.2f", extendedRatios[i].name, extendedRatios[i].ratio)
	}
}

func BenchmarkStreamOutputMeterLargeFrames(b *testing.B) {
	small := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" the quarterly report"}}`)
	big := []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"` + strings.Repeat(`{\"path\":\"backend/internal/service/x.go\",\"n\":12345}`, 400) + `"}}`)
	gem := []byte(`{"response":{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 40000) + `"}},{"text":"done"}]}}]}}`)
	for _, tc := range []struct {
		name    string
		payload []byte
		observe func(*StreamOutputMeter, []byte)
	}{
		{"claude_small_100B", small, (*StreamOutputMeter).observeAnthropic},
		{"claude_tooljson_21KB", big, (*StreamOutputMeter).observeAnthropic},
		{"gemini_inline_image_1MB", gem, (*StreamOutputMeter).observeGemini},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var m StreamOutputMeter
			b.SetBytes(int64(len(tc.payload)))
			b.ReportAllocs()
			for b.Loop() {
				tc.observe(&m, tc.payload)
			}
		})
	}
}

func TestStreamOutputMeterZeroAllocations(t *testing.T) {
	// AllocsPerRun includes background goroutines in the process.
	const childEnv = "SUB2API_STREAM_METER_ALLOC_TEST_CHILD"
	if os.Getenv(childEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		executable, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestStreamOutputMeterZeroAllocations$", "-test.count=1")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "isolated allocation test failed:\n%s", output)
		return
	}
	for _, tc := range []struct {
		name, payload string
		observe       func(*StreamOutputMeter, []byte)
	}{
		{"claude", `{"type":"content_block_delta","delta":{"text":"hello"}}`, (*StreamOutputMeter).observeAnthropic},
		{"responses", `{"type":"response.output_text.delta","delta":"hello"}`, func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }},
		{"chat", `{"choices":[{"delta":{"content":"hello"}}]}`, func(m *StreamOutputMeter, p []byte) { m.observeOpenAI(p, "") }},
		{"gemini", `{"candidates":[{"content":{"parts":[{"inlineData":{"data":"` + strings.Repeat("a", 1<<20) + `"}},{"text":"hello"}]}}]}`, (*StreamOutputMeter).observeGemini},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(tc.payload)
			var m StreamOutputMeter
			require.Zero(t, testing.AllocsPerRun(100, func() { tc.observe(&m, payload) }))
			require.Greater(t, m.Snapshot().ContentEvents, 0)
		})
	}
}
