//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func checkClaudeStreamUsage(t *testing.T, frames []string, want [8]int) {
	t.Helper()
	for _, parser := range []string{"A", "B", "C", "T1", "T2"} {
		t.Run(parser, func(t *testing.T) {
			var u ClaudeUsage
			for i, frame := range frames {
				event := `{"type":"message_delta","usage":` + frame + `}`
				if i == 0 {
					event = `{"type":"message_start","message":{"usage":` + frame + `}}`
				}
				switch parser {
				case "A":
					(&GatewayService{}).parseSSEUsage(event, &u)
				case "B":
					parseSSEUsagePassthrough(event, &u)
				case "C":
					(&AntigravityGatewayService{}).extractSSEUsage("data: "+event, &u)
				default:
					var typed apicompat.AnthropicStreamEvent
					require.NoError(t, json.Unmarshal([]byte(event), &typed))
					src := typed.Usage
					if typed.Message != nil {
						src = &typed.Message.Usage
					}
					if parser == "T1" {
						mergeAnthropicUsage(&u, *src, typed.Type)
					} else {
						mergeAnthropicUsage(&u, *src)
					}
				}
			}
			got := [8]int{u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.CacheCreation5mTokens, u.CacheCreation1hTokens, u.CacheCreation30mTokens, u.CacheCreation12hTokens}
			require.Equal(t, want, got)
		})
	}
}

func TestClaudeUsageKeepsNativeInputAcrossFivePaths(t *testing.T) {
	checkClaudeStreamUsage(t, []string{
		`{"input_tokens":100}`,
		`{"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20}`,
		`{"input_tokens":25,"output_tokens":7}`,
	}, [8]int{100, 7, 30, 20, 20, 0})
	for _, read := range []int{45, 1000} {
		t.Run(fmt.Sprint(read), func(t *testing.T) {
			checkClaudeStreamUsage(t, []string{
				fmt.Sprintf(`{"input_tokens":100,"cache_read_input_tokens":%d,"output_tokens":1}`, read),
				fmt.Sprintf(`{"input_tokens":60,"prompt_cache_hit_tokens":%d,"output_tokens":5}`, read),
			}, [8]int{100, 5, read, 0, 0, 0})
		})
	}
}

func TestClaudeUsageCapsTTLAtLargestFrameAcrossFivePaths(t *testing.T) {
	for _, tc := range []struct {
		name, start, delta string
		want               [8]int
	}{
		{"complete switch", `{"input_tokens":10,"cache_creation_input_tokens":463184,"cache_creation":{"ephemeral_1h_input_tokens":463184,"ephemeral_5m_input_tokens":0}}`, `{"output_tokens":5,"cache_creation_input_tokens":463184,"cache_creation":{"ephemeral_5m_input_tokens":463184,"ephemeral_1h_input_tokens":0}}`, [8]int{10, 5, 0, 463184, 0, 463184}},
		{"sparse switch", `{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}}`, `{"cache_creation":{"ephemeral_5m_input_tokens":20}}`, [8]int{0, 0, 0, 20, 0, 20}},
		{"partial switch", `{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":0}}`, `{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":60}}`, [8]int{0, 0, 0, 100, 40, 60}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkClaudeStreamUsage(t, []string{tc.start, tc.delta}, tc.want) })
	}
}

func TestClaudeUsageSparsePromptMissAcrossFivePaths(t *testing.T) {
	frames := []string{
		`{"prompt_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":20}}`,
		`{"prompt_tokens":100,"prompt_cache_miss_tokens":40}`,
		`{"cache_creation":{"ephemeral_1h_input_tokens":30}}`,
	}
	// No complete frame. The successive cache totals are 20, 20, and 50.
	for i, want := range [][8]int{{80, 0, 0, 20, 20}, {80, 0, 0, 20, 20}, {50, 0, 0, 50, 20, 30}} {
		t.Run(fmt.Sprint(i), func(t *testing.T) { checkClaudeStreamUsage(t, frames[:i+1], want) })
	}
}

func TestClaudeUsageFourTTLsAcrossFivePaths(t *testing.T) {
	checkClaudeStreamUsage(t, []string{
		`{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":30,"ephemeral_30m_input_tokens":30}}`,
		`{"cache_creation":{"ephemeral_12h_input_tokens":50}}`,
	}, [8]int{0, 0, 0, 100, 0, 30, 20, 50})
}

func TestClaudeUsagePreservesComparableInputAcrossFivePaths(t *testing.T) {
	checkClaudeStreamUsage(t, []string{
		`{"prompt_tokens":100,"input_tokens":75,"cache_read_input_tokens":30}`,
		`{"prompt_tokens":100,"input_tokens":40,"prompt_cache_miss_tokens":40}`,
	}, [8]int{75, 0, 30})
}

func TestClaudeUsageLateTotalOnlyReclassifiesMatchingInput(t *testing.T) {
	for _, tail := range [][]string{
		{`{"prompt_tokens":100,"cache_read_input_tokens":70}`},
		{`{"prompt_tokens":100,"cache_read_input_tokens":70,"prompt_cache_miss_tokens":40}`},
		{`{"prompt_cache_miss_tokens":40}`, `{"prompt_tokens":100,"cache_read_input_tokens":70}`},
	} {
		frames := append([]string{`{"input_tokens":100}`, `{"input_tokens":80}`}, tail...)
		checkClaudeStreamUsage(t, frames, [8]int{80, 0, 70})
	}
}

func TestClaudeUsageCacheWriteTTLDetailAliasesAcrossFivePaths(t *testing.T) {
	checkClaudeStreamUsage(t, []string{
		`{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":30},"input_tokens_details":{"cache_write_tokens_details":{"ttl_12h_tokens":50}}}`,
		`{"prompt_tokens_details":{"cache_write_tokens_details":{"ttl_30m_tokens":40}}}`,
	}, [8]int{0, 0, 0, 100, 0, 30, 20, 50})
}

func TestClaudeUsageResumesFromSparseMaterializedCache(t *testing.T) {
	usage := ClaudeUsage{CacheCreation1hTokens: 30}
	accumulateClaudeUsage(`{"type":"message_delta","usage":{"cache_creation":{"ephemeral_5m_input_tokens":20}}}`, &usage)
	require.Equal(t, [3]int{50, 20, 30}, [3]int{usage.CacheCreationInputTokens, usage.CacheCreation5mTokens, usage.CacheCreation1hTokens})
}

func TestClaudeUsageRetainsTTLMaximaWhenCapGrows(t *testing.T) {
	checkClaudeStreamUsage(t, []string{
		`{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":20}}`,
		`{"cache_creation":{"ephemeral_12h_input_tokens":20}}`,
		`{"cache_creation_input_tokens":45}`,
	}, [8]int{0, 0, 0, 45, 5, 20, 0, 20})
}

func TestClaudeUsageTypedSnapshotsAfterEmptyPrelude(t *testing.T) {
	var u ClaudeUsage
	for _, input := range []int{0, 100, 50} {
		mergeAnthropicUsage(&u, apicompat.AnthropicUsage{InputTokens: input})
	}
	require.Equal(t, 100, u.InputTokens)
}

func TestClaudeUsageTTLRegressionPreservesLongBucket(t *testing.T) {
	for _, delta := range []string{
		`{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":0}}`,
		`{"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":0}}`,
		`{"cache_creation":{"ephemeral_5m_input_tokens":20}}`,
	} {
		var u ClaudeUsage
		accumulateClaudeUsage(`{"type":"message_start","message":{"usage":{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}}}}`, &u)
		accumulateClaudeUsage(`{"type":"message_delta","usage":`+delta+`}`, &u)
		short, long := normalizeCacheCreationBreakdown(u.billingUsageTokens())
		require.Equal(t, [3]int{20, 8, 12}, [3]int{u.CacheCreationInputTokens, short, long}, delta)
	}
}

func TestClaudeUsageContradictoryTTLSnapshotsPreserveExpensiveBucket(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":5}}}}`,
		`{"type":"message_delta","usage":{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}

	short, long := normalizeCacheCreationBreakdown(usage.billingUsageTokens())
	require.GreaterOrEqual(t, long, 10)
	require.GreaterOrEqual(t, usage.CacheCreationInputTokens, long)
	require.GreaterOrEqual(t, usage.CacheCreationInputTokens, 20)
	require.Equal(t, usage.CacheCreationInputTokens, short+long)
}

func TestClaudeUsageSparseTTLSnapshotsPreserveBilledBuckets(t *testing.T) {
	for _, tc := range []struct {
		name, start, delta string
		want5m, want1h     int
	}{
		{
			name:   "sparse long bucket update",
			start:  `{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}}`,
			delta:  `{"cache_creation":{"ephemeral_1h_input_tokens":20}}`,
			want5m: 0, want1h: 20,
		},
		{
			name:   "sparse short bucket update",
			start:  `{"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}}`,
			delta:  `{"cache_creation":{"ephemeral_5m_input_tokens":20}}`,
			want5m: 0, want1h: 20,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage ClaudeUsage
			accumulateClaudeUsage(`{"type":"message_start","message":{"usage":`+tc.start+`}}`, &usage)
			accumulateClaudeUsage(`{"type":"message_delta","usage":`+tc.delta+`}`, &usage)
			got5m, got1h := normalizeCacheCreationBreakdown(usage.billingUsageTokens())
			require.Equal(t, tc.want5m, got5m)
			require.Equal(t, tc.want1h, got1h)
		})
	}
}

func TestClaudeUsagePromptDeductionReevaluatesAfterLaterCacheBucketsAcrossFivePaths(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":100}}}`,
		`{"type":"message_delta","usage":{"prompt_cache_miss_tokens":50}}`,
		`{"type":"message_delta","usage":{"input_tokens":0,"cache_read_input_tokens":50}}`,
	}
	for _, parser := range []string{"native", "passthrough", "antigravity", "typed_event", "typed_snapshot"} {
		t.Run(parser, func(t *testing.T) {
			var usage ClaudeUsage
			for _, event := range events {
				switch parser {
				case "native":
					(&GatewayService{}).parseSSEUsage(event, &usage)
				case "passthrough":
					parseSSEUsagePassthrough(event, &usage)
				case "antigravity":
					(&AntigravityGatewayService{}).extractSSEUsage("data: "+event, &usage)
				default:
					var typed apicompat.AnthropicStreamEvent
					require.NoError(t, json.Unmarshal([]byte(event), &typed))
					src := typed.Usage
					if typed.Message != nil {
						src = &typed.Message.Usage
					}
					if parser == "typed_event" {
						mergeAnthropicUsage(&usage, *src, typed.Type)
					} else {
						mergeAnthropicUsage(&usage, *src)
					}
				}
			}
			require.Equal(t, 50, usage.InputTokens)
			require.Equal(t, 50, usage.CacheReadInputTokens)
		})
	}
}

func TestClaudeUsagePromptDeductionAccumulatesCacheBucketsAcrossFrames(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":100,"prompt_tokens":100}}}`,
		`{"type":"message_delta","usage":{"input_tokens":0,"prompt_cache_miss_tokens":50,"cache_read_input_tokens":30}}`,
		`{"type":"message_delta","usage":{"input_tokens":0,"cache_creation_input_tokens":20}}`,
	}
	for _, parser := range []string{"native", "passthrough", "antigravity", "typed_event", "typed_snapshot"} {
		t.Run(parser, func(t *testing.T) {
			var usage ClaudeUsage
			for _, event := range events {
				switch parser {
				case "native":
					(&GatewayService{}).parseSSEUsage(event, &usage)
				case "passthrough":
					parseSSEUsagePassthrough(event, &usage)
				case "antigravity":
					(&AntigravityGatewayService{}).extractSSEUsage("data: "+event, &usage)
				default:
					var typed apicompat.AnthropicStreamEvent
					require.NoError(t, json.Unmarshal([]byte(event), &typed))
					source := typed.Usage
					if typed.Message != nil {
						source = &typed.Message.Usage
					}
					if parser == "typed_event" {
						mergeAnthropicUsage(&usage, *source, typed.Type)
					} else {
						mergeAnthropicUsage(&usage, *source)
					}
				}
			}
			require.Equal(t, 50, usage.InputTokens)
			require.Equal(t, 30, usage.CacheReadInputTokens)
			require.Equal(t, 20, usage.CacheCreationInputTokens)
		})
	}
}

func TestClaudeUsageLaterPromptTotalReconcilesEarlierCacheMiss(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":30,"prompt_cache_miss_tokens":50}}}`,
		`{"type":"message_delta","usage":{"cache_read_input_tokens":30,"prompt_tokens":100}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}

	require.Equal(t, 70, usage.InputTokens)
	require.Equal(t, 30, usage.CacheReadInputTokens)
}

func TestClaudeUsagePromptCacheMissWithoutBilledBucketsRetainsPromptInput(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":0,"prompt_cache_miss_tokens":50}}}`,
		`{"type":"message_delta","usage":{"prompt_tokens":100}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}

	require.Equal(t, 100, usage.InputTokens)
}

func TestClaudeUsagePromptCacheMissAndPromptTotalRequireBilledBuckets(t *testing.T) {
	var usage ClaudeUsage
	accumulateClaudeUsage(`{"type":"message_start","message":{"usage":{"input_tokens":0,"prompt_cache_miss_tokens":50,"prompt_tokens":100}}}`, &usage)

	require.Equal(t, 100, usage.InputTokens)
}

func TestClaudeUsagePromptDeductionUsesMergedBilledCacheBuckets(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":0,"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}}}}`,
		`{"type":"message_delta","usage":{"input_tokens":50,"prompt_cache_miss_tokens":50,"cache_creation_input_tokens":null}}`,
		`{"type":"message_delta","usage":{"input_tokens":0,"prompt_tokens":100,"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":20}}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}

	require.Equal(t, 80, usage.InputTokens)
	require.Equal(t, 20, usage.CacheCreationInputTokens)
}

func TestClaudeUsageLaterPromptTotalSupersedesEarlierMissCandidate(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_delta","usage":{"output_tokens":7,"cache_creation":{"ephemeral_1h_input_tokens":20}}}`,
		`{"type":"message_delta","usage":{"output_tokens":40,"prompt_cache_miss_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}}}`,
		`{"type":"message_delta","usage":{"input_tokens":50,"prompt_tokens":100,"cache_creation_input_tokens":0}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}

	require.Equal(t, 80, usage.InputTokens)
	require.Equal(t, 20, usage.CacheCreationInputTokens)
}

func TestClaudeUsageCacheReadDoesNotDecreaseAcrossPromptSnapshots(t *testing.T) {
	var usage ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":100,"prompt_tokens":100,"cache_read_input_tokens":90}}}`,
		`{"type":"message_delta","usage":{"prompt_tokens":0,"cached_tokens":45}}`,
	} {
		accumulateClaudeUsage(event, &usage)
	}
	require.Equal(t, 90, usage.CacheReadInputTokens)
}

func TestClaudeUsageLateAggregatePreservesInferredLongTTL(t *testing.T) {
	var u ClaudeUsage
	for _, event := range []string{
		`{"type":"message_start","message":{"usage":{"cache_creation":{"ephemeral_5m_input_tokens":20}}}}`,
		`{"type":"message_delta","usage":{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}}}`,
		`{"type":"message_delta","usage":{"prompt_tokens":100,"cache_creation_input_tokens":20}}`,
	} {
		accumulateClaudeUsage(event, &u)
	}
	short, long := normalizeCacheCreationBreakdown(u.billingUsageTokens())
	require.Equal(t, [3]int{20, 0, 20}, [3]int{u.CacheCreationInputTokens, short, long})
}

func TestClaudeUsagePromptDeductionRequiresAccountedCache(t *testing.T) {
	for _, tc := range []struct {
		name, start, delta string
		wantInput          int
	}{
		{"miss with matching read", `{"input_tokens":100,"prompt_cache_miss_tokens":50,"cache_read_input_tokens":50}`, "", 50},
		{"miss with matching hit", `{"input_tokens":100,"prompt_cache_miss_tokens":50,"prompt_cache_hit_tokens":50}`, "", 50},
		{"miss without hit preserves baseline", `{"input_tokens":100,"prompt_cache_miss_tokens":50}`, "", 100},
		{"miss with incomplete hit preserves baseline", `{"input_tokens":100,"prompt_cache_miss_tokens":50,"prompt_cache_hit_tokens":30}`, "", 100},
		{"delta with matching hit", `{"input_tokens":100}`, `{"input_tokens":50,"prompt_cache_hit_tokens":50}`, 100},
		{"delta with matching hit and creation", `{"input_tokens":100}`, `{"input_tokens":50,"prompt_cache_hit_tokens":30,"cache_creation_input_tokens":20}`, 100},
		{"delta with matching hit and creation details", `{"input_tokens":100}`, `{"input_tokens":50,"prompt_cache_hit_tokens":30,"cache_creation":{"ephemeral_1h_input_tokens":20}}`, 100},
		{"cache read from an earlier frame covers deduction", `{"input_tokens":100,"cache_read_input_tokens":60}`, `{"prompt_cache_miss_tokens":40}`, 40},
		{"miss with matching read in delta", `{"input_tokens":100}`, `{"prompt_cache_miss_tokens":40,"cache_read_input_tokens":60}`, 40},
		{"delta miss and hit can replace start input", `{"input_tokens":100}`, `{"input_tokens":40,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}`, 40},
		{"delta miss without input can replace start input", `{"input_tokens":100}`, `{"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}`, 40},
		{"delta cache read alias can replace start input", `{"input_tokens":100}`, `{"input_tokens":40,"cache_read_input_tokens":60,"prompt_cache_miss_tokens":40}`, 40},
		{"delta zero miss cannot erase start input", `{"input_tokens":130}`, `{"input_tokens":0,"prompt_cache_miss_tokens":0}`, 130},
		{"details cannot authorize deduction above merged creation total", `{"input_tokens":100,"cache_creation_input_tokens":10}`, `{"input_tokens":50,"prompt_cache_hit_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":20}}`, 100},
		{"explicit total survives later miss", `{"input_tokens":100,"prompt_tokens":150,"cache_read_input_tokens":50}`, `{"prompt_cache_miss_tokens":50}`, 100},
		{"prompt total retains derived uncached input", `{"prompt_tokens":100,"cache_read_input_tokens":60,"cache_creation_input_tokens":10}`, "", 30},
		{"delta with incomplete hit preserves baseline", `{"input_tokens":100}`, `{"input_tokens":50,"prompt_cache_hit_tokens":30}`, 100},
		{"prompt below input preserves baseline", `{"input_tokens":100,"prompt_tokens":50}`, "", 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{`{"type":"message_start","message":{"usage":` + tc.start + `}}`}
			if tc.delta != "" {
				events = append(events, `{"type":"message_delta","usage":`+tc.delta+`}`)
			}
			events = append(events, `{"type":"message_delta","usage":{"output_tokens":7}}`)
			var native, passthrough, antigravity, typed, snapshot ClaudeUsage
			for _, event := range events {
				(&GatewayService{}).parseSSEUsage(event, &native)
				parseSSEUsagePassthrough(event, &passthrough)
				(&AntigravityGatewayService{}).extractSSEUsage("data: "+event, &antigravity)
				var e apicompat.AnthropicStreamEvent
				require.NoError(t, json.Unmarshal([]byte(event), &e))
				u := e.Usage
				if e.Message != nil {
					u = &e.Message.Usage
				}
				mergeAnthropicUsage(&typed, *u, e.Type)
				mergeAnthropicUsage(&snapshot, *u)
			}
			for _, u := range []*ClaudeUsage{&native, &passthrough, &antigravity, &typed, &snapshot} {
				require.Equal(t, tc.wantInput, u.InputTokens)
			}
		})
	}
}

// All five entry points receive the same usage object inside their native
// wire envelope. The columns are input, output, read, creation, 5m, 1h, iterations.
func TestClaudeUsageParserParity(t *testing.T) {
	type counts [7]int
	for _, tc := range []struct {
		name string
		node string
		want counts
	}{
		{"native", `{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":4}`, counts{12, 3, 4}},
		{"ttl", `{"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":7}}`, counts{0, 0, 0, 15, 8, 7}},
		{"cached", `{"cached_tokens":9}`, counts{0, 0, 9}},
		{"details", `{"prompt_tokens_details":{"cached_tokens":9}}`, counts{0, 0, 9}},
		{"hit", `{"prompt_cache_hit_tokens":9}`, counts{0, 0, 9}},
		{"overloaded_total", `{"input_tokens":100,"prompt_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":20}`, counts{50, 0, 30, 20, 20}},
		{"total", `{"prompt_tokens":20,"cached_tokens":9}`, counts{11, 0, 9}},
		{"miss", `{"prompt_cache_miss_tokens":11,"prompt_cache_hit_tokens":9}`, counts{11, 0, 9}},
		{"numeric_string", `{"output_tokens":"12"}`, counts{0, 12}},
		{"iterations", `{"iterations":[{"type":"message","input_tokens":12,"output_tokens":3}]}`, counts{0, 0, 0, 0, 0, 0, 1}},
	} {
		for _, typ := range []string{"message_start", "message_delta"} {
			body := fmt.Sprintf(`{"type":"message","usage":%s}`, tc.node)
			event := fmt.Sprintf(`{"type":"message_delta","usage":%s}`, tc.node)
			if typ == "message_start" {
				event = fmt.Sprintf(`{"type":"message_start","message":%s}`, body)
			}
			var a, b, c ClaudeUsage
			var gateway GatewayService
			var ag AntigravityGatewayService
			gateway.parseSSEUsage(event, &a)
			parseSSEUsagePassthrough(event, &b)
			ag.extractSSEUsage("data: "+event, &c)
			var row [5]counts
			for i, u := range []*ClaudeUsage{&a, &b, &c, parseClaudeUsageFromResponseBody([]byte(body)), ag.extractClaudeUsage([]byte(body))} {
				got := counts{u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.CacheCreation5mTokens, u.CacheCreation1hTokens}
				if u.IterationUsage != nil {
					got[6] = len(u.IterationUsage.Iterations)
				}
				row[i] = got
				if got != tc.want {
					t.Errorf("%s/%s %c=%v want %v", tc.name, typ, 'A'+i, got, tc.want)
				}
			}
			t.Logf("%s/%s A=%v B=%v C=%v D=%v E=%v", tc.name, typ, row[0], row[1], row[2], row[3], row[4])
		}
	}
}

func TestClaudeUsageCumulativeSnapshots(t *testing.T) {
	var usage ClaudeUsage
	parseSSEUsagePassthrough(`{"type":"message_delta","usage":{"input_tokens":12,"output_tokens":7,"cached_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":8}}}`, &usage)
	parseSSEUsagePassthrough(`{"type":"message_delta","usage":{"input_tokens":6,"output_tokens":3,"cached_tokens":4,"cache_creation":{"ephemeral_5m_input_tokens":2}}}`, &usage)
	if usage.InputTokens != 12 || usage.OutputTokens != 7 || usage.CacheReadInputTokens != 9 || usage.CacheCreationInputTokens != 8 {
		t.Fatalf("regressing upstream snapshot erased usage: %+v", usage)
	}
}

func TestClaudeForwardUsageRetainsStopDetails(t *testing.T) {
	for _, wire := range []string{
		`{"type":"message","stop_reason":"refusal","stop_details":{"type":"refusal","category":"general_harms","explanation":"example"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"general_harms","explanation":"example"}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal"},"stop_details":{"type":"refusal","category":"general_harms","explanation":"example"}}`,
	} {
		result := ForwardResult{}
		accumulateClaudeUsage(wire, &result.Usage)
		accumulateClaudeUsage(`{"type":"message_stop"}`, &result.Usage)
		if result.Usage.StopReason != "refusal" || result.Usage.StopDetails == nil || *result.Usage.StopDetails != (ClaudeStopDetails{"refusal", "general_harms", "example"}) {
			t.Errorf("lost upstream stop metadata: %+v", result.Usage)
		}
	}
}
