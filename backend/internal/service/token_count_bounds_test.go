//go:build unit

package service

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/stretchr/testify/require"
	"github.com/tiktoken-go/tokenizer"
)

func TestSafeTokenCountMatchesCorpus(t *testing.T) {
	samples := streamMeterCorpus(t)
	for _, model := range []string{"gpt-4", "gpt-5"} {
		raw, err := tokenizer.Get(openAIInputTokensEncodingForModel(model))
		require.NoError(t, err)
		safe, err := openAIInputTokensCounterForModel(model)
		require.NoError(t, err)
		for name, sample := range samples {
			want, err := raw.Count(sample)
			require.NoError(t, err)
			got, err := safe.Count(sample)
			require.NoError(t, err)
			require.Equal(t, want, got, "%s/%s", model, name)
		}
		t.Logf("%s matched all %d samples", model, len(samples))
	}
}

func longTokenSamples() map[string]string {
	return map[string]string{
		"letters":  strings.Repeat("a", 1<<20),
		"hyphens":  strings.Repeat("-", 1<<20),
		"bases":    strings.Repeat("ACGT", 1<<18),
		"brackets": strings.Repeat("[", 200000) + strings.Repeat("]", 200000),
	}
}

func longTokenOperations(t testing.TB, model, text string) map[string]func() (int, error) {
	t.Helper()
	msg, err := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": text}}})
	require.NoError(t, err)
	raw, err := json.Marshal(text)
	require.NoError(t, err)
	req := openAIInputTokensCountRequest{Model: model, Input: raw}
	event := []byte(`{"type":"content_block_delta","delta":{"text":` + string(raw) + `}}`)
	operations := map[string]func() (int, error){
		"input": func() (int, error) { return EstimateFailurePromptTokensForModel(PlatformAnthropic, model, msg), nil },
		"output": func() (int, error) {
			m := StreamOutputMeter{budget: &processStreamBuffers}
			defer m.Release()
			m.observeAnthropic(event)
			return m.SnapshotForModel(model).MeteredOutputTokens, nil
		},
		"count_tokens": func() (int, error) {
			return estimateAnthropicCountTokensLocally(msg, model)
		},
		"input_tokens": func() (int, error) {
			return estimatePreparedInputTokens(&openAIInputTokensCountPrepared{UpstreamModel: model, Request: req})
		},
	}
	if strings.HasPrefix(text, "[") {
		body := []byte(text)
		operations["raw_input"] = func() (int, error) { return EstimateFailurePromptTokensForModel(PlatformOpenAI, model, body), nil }
	}
	if strings.HasPrefix(model, "claude-") {
		operations["ctok_text"] = func() (int, error) {
			return claudetok.CountText(text, claudetok.FamilyV48)
		}
	}
	return operations
}

func TestLongTokenCountsWithinOneSecond(t *testing.T) {
	for _, model := range []string{"gpt-5", "claude-opus-5"} {
		countStreamPrefix("Warm the vocabulary.", model)
		for sample, text := range longTokenSamples() {
			for operation, run := range longTokenOperations(t, model, text) {
				t.Run(model+"/"+sample+"/"+operation, func(t *testing.T) {
					start := time.Now()
					n, err := run()
					elapsed := time.Since(start)
					require.NoError(t, err)
					require.Positive(t, n)
					require.Less(t, elapsed, time.Second)
				})
			}
		}
	}
}

func BenchmarkLongTokenCounts(b *testing.B) {
	for _, model := range []string{"gpt-5", "claude-opus-5"} {
		countStreamPrefix("Warm the vocabulary.", model)
		for sample, text := range longTokenSamples() {
			for operation, run := range longTokenOperations(b, model, text) {
				b.Run(model+"/"+sample+"/"+operation, func(b *testing.B) {
					b.SetBytes(int64(len(text)))
					for b.Loop() {
						if n, err := run(); err != nil || n <= 0 {
							b.Fatalf("count=%d error=%v", n, err)
						}
					}
				})
			}
		}
	}
}

func TestClaudeOverflowUsesPrefixRatio(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		capacity, prefixSize int
		scaled               bool
	}{
		{"stream_limit", streamBufferLimit * 2, streamBufferLimit, true},
		{"budget_limit", 8192, 8192, true},
		{"short_prefix", 2048, 2048, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := streamBufferBudget{limit: int64(tc.capacity)}
			m := StreamOutputMeter{budget: &budget}
			defer m.Release()
			prefix := strings.Repeat("a", tc.prefixSize)
			suffix := strings.Repeat("a", 16384)
			meterClaudeText(&m, prefix)
			meterClaudeText(&m, suffix)
			n, err := claudetok.CountText(prefix, claudetok.FamilyV48)
			require.NoError(t, err)
			tail := estimateCalibratedText(suffix)
			if tc.scaled {
				proxy := estimateCalibratedText(prefix)
				tail = (tail*n + proxy/2) / proxy
			}
			require.Equal(t, n+tail, m.SnapshotForModel("claude-opus-5").MeteredOutputTokens)
		})
	}
}

func TestStreamMeterConcurrentObserveSnapshotRelease(t *testing.T) {
	m := StreamOutputMeter{budget: &streamBufferBudget{limit: 2 * streamBufferLimit}}
	meterClaudeText(&m, strings.Repeat("concurrent ", 512))
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 40 {
			meterClaudeText(&m, "more output ")
		}
	})
	for _, model := range []string{"gpt-4", "gpt-5", "claude-opus-5"} {
		wg.Go(func() {
			for range 15 {
				s := m.SnapshotForModel(model)
				if s.MeteredOutputTokens < s.ContentEvents {
					t.Errorf("tokens=%d events=%d", s.MeteredOutputTokens, s.ContentEvents)
				}
			}
		})
	}
	wg.Go(m.Release)
	wg.Wait()
	require.Zero(t, m.budget.used.Load())
}

func TestSafeTokenCountKeepsUTF8AtChunkBoundaries(t *testing.T) {
	raw, err := tokenizer.Get(tokenizer.O200kBase)
	require.NoError(t, err)
	safe, err := openAIInputTokensCounterForModel("gpt-5")
	require.NoError(t, err)
	for _, test := range []struct{ prefix, suffix string }{
		{"Prose before " + strings.Repeat("界", maxTiktokenRunBytes/3), "界界 prose after."},
		{"End" + strings.Repeat("/\n", maxTiktokenRunBytes/2), "— next"},
	} {
		left, err := raw.Count(test.prefix)
		require.NoError(t, err)
		right, err := raw.Count(test.suffix)
		require.NoError(t, err)
		got, err := safe.Count(test.prefix + test.suffix)
		require.NoError(t, err)
		require.Equal(t, left+right, got)
	}
}
