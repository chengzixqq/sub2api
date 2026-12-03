//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

func differentialPick(r *rand.Rand, absentWeight int, vals ...string) string {
	if r.IntN(absentWeight+len(vals)) < absentWeight {
		return ""
	}
	return vals[r.IntN(len(vals))]
}

func differentialUsage(r *rand.Rand, start bool) string {
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, `"`+k+`":`+v)
		}
	}
	if start {
		add("input_tokens", differentialPick(r, 1, "0", "50", "100", "100"))
	} else {
		add("input_tokens", differentialPick(r, 3, "0", "50", "100"))
	}
	add("output_tokens", differentialPick(r, 1, "0", "1", "7", "40"))
	add("cache_read_input_tokens", differentialPick(r, 3, "0", "30", "30"))
	add("cached_tokens", differentialPick(r, 8, "0", "30"))
	add("prompt_tokens_details", differentialPick(r, 12, `{"cached_tokens":30}`))
	add("prompt_cache_hit_tokens", differentialPick(r, 12, "30"))
	add("prompt_cache_miss_tokens", differentialPick(r, 12, "50"))
	add("prompt_tokens", differentialPick(r, 8, "0", "100", "100"))
	add("cache_creation_input_tokens", differentialPick(r, 3, "null", "0", "20", "20"))
	add("cache_creation", differentialPick(r, 5, `{"ephemeral_5m_input_tokens":20}`, `{"ephemeral_1h_input_tokens":20}`, `{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}`, `{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}`, `{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}`))
	return "{" + strings.Join(parts, ",") + "}"
}

func differentialWideUsage(r *rand.Rand, start bool) string {
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, `"`+k+`":`+v)
		}
	}
	if start {
		add("input_tokens", differentialPick(r, 1, "0", "40", "50", "70", "100", "100", "130"))
	} else {
		add("input_tokens", differentialPick(r, 4, "0", "10", "40", "50", "60", "70", "100", "130"))
	}
	add("output_tokens", differentialPick(r, 1, "0", "1", "7", "40"))
	add("cache_read_input_tokens", differentialPick(r, 4, "0", "10", "30", "50", "90"))
	add("cached_tokens", differentialPick(r, 10, "0", "30", "45"))
	add("prompt_tokens_details", differentialPick(r, 14, `{"cached_tokens":30}`, `{"cached_tokens":55}`))
	add("prompt_cache_hit_tokens", differentialPick(r, 8, "0", "10", "30", "50"))
	add("prompt_cache_miss_tokens", differentialPick(r, 10, "0", "20", "50", "70"))
	add("prompt_tokens", differentialPick(r, 8, "0", "80", "100", "100", "150"))
	add("cache_creation_input_tokens", differentialPick(r, 4, "null", "0", "10", "20", "20", "50"))
	add("cache_creation", differentialPick(r, 5,
		`{"ephemeral_5m_input_tokens":20}`,
		`{"ephemeral_1h_input_tokens":20}`,
		`{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":12}`,
		`{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}`,
		`{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}`,
		`{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":5}`,
		`{"ephemeral_5m_input_tokens":30,"ephemeral_1h_input_tokens":40}`,
		`{"ephemeral_1h_input_tokens":10}`,
		`{"ephemeral_5m_input_tokens":50}`))
	return "{" + strings.Join(parts, ",") + "}"
}

func differentialRow(u *ClaudeUsage) string {
	t := u.billingUsageTokens()
	created5m, created1h := normalizeCacheCreationBreakdown(t)
	return fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d", t.InputTokens, t.OutputTokens, t.CacheReadTokens, t.CacheCreationTokens, created5m, created1h, t.CacheCreation30mTokens, t.CacheCreation12hTokens)
}

func TestClaudeUsageDifferentialCorpus(t *testing.T) {
	out := os.Getenv("USAGE_DIFF_OUT")
	f := io.Discard
	cases := 1000
	if out != "" {
		file, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}()
		f = file
		cases = 400000
	}
	r := rand.New(rand.NewPCG(20261203, 5))
	gs := &GatewayService{}
	ag := &AntigravityGatewayService{}
	parserDisagreements := 0
	fixed := [][]string{
		{`{"input_tokens":100}`, `{"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20,"output_tokens":5}`},
		{`{"input_tokens":100,"output_tokens":1}`, `{"input_tokens":50,"cache_read_input_tokens":30,"output_tokens":5}`},
		{`{"input_tokens":100,"output_tokens":1}`, `{"output_tokens":5}`},
		{`{"input_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0,"output_tokens":1}`, `{"input_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0,"output_tokens":50}`},
		{`{"input_tokens":100,"prompt_tokens":100}`, `{"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20,"output_tokens":5}`},
		{`{"input_tokens":100,"output_tokens":9}`, `{"input_tokens":100,"output_tokens":3}`},
	}
	for i := 0; i < cases+len(fixed); i++ {
		var frames []string
		if i < len(fixed) {
			frames = fixed[i]
		} else {
			frames = []string{differentialUsage(r, true)}
			for n := r.IntN(3); n > 0; n-- {
				frames = append(frames, differentialUsage(r, false))
			}
		}
		events := make([]string, len(frames))
		for j, u := range frames {
			if j == 0 {
				events[j] = `{"type":"message_start","message":{"usage":` + u + `}}`
			} else {
				events[j] = `{"type":"message_delta","usage":` + u + `}`
			}
		}
		a, b, c, t1, t2 := &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}
		for _, ev := range events {
			gs.parseSSEUsage(ev, a)
			parseSSEUsagePassthrough(ev, b)
			ag.extractSSEUsage("data: "+ev, c)
			var typed apicompat.AnthropicStreamEvent
			if json.Unmarshal([]byte(ev), &typed) == nil {
				observeClaudeIterationEvent(ev, t1)
				if typed.Message != nil {
					mergeAnthropicUsage(t1, typed.Message.Usage, typed.Type)
					mergeAnthropicUsage(t2, typed.Message.Usage)
				} else if typed.Usage != nil {
					mergeAnthropicUsage(t1, *typed.Usage, typed.Type)
					mergeAnthropicUsage(t2, *typed.Usage)
				}
			}
		}
		if differentialRow(a) != differentialRow(b) || differentialRow(a) != differentialRow(c) {
			parserDisagreements++
			if out == "" {
				t.Fatalf("stream parser disagreement for %v", frames)
			}
		}
		// Response-body parsers see the last snapshot only.
		body := `{"type":"message","usage":` + frames[len(frames)-1] + `}`
		d := parseClaudeUsageFromResponseBody([]byte(body))
		e := ag.extractClaudeUsage([]byte(body))
		if _, err := fmt.Fprintf(f, "%d\t%s\tA\t%s\tB\t%s\tC\t%s\tT1\t%s\tT2\t%s\tD\t%s\tE\t%s\n", i, strings.Join(frames, " || "), differentialRow(a), differentialRow(b), differentialRow(c), differentialRow(t1), differentialRow(t2), differentialRow(d), differentialRow(e)); err != nil {
			t.Fatal(err)
		}
	}
	if parserDisagreements > 0 {
		t.Logf("stream parser disagreements during corpus generation: %d", parserDisagreements)
	}
}

func TestClaudeUsageDifferentialWideCorpus(t *testing.T) {
	out := os.Getenv("USAGE_DIFF_WIDE_OUT")
	if out == "" {
		t.Skip("set USAGE_DIFF_WIDE_OUT to write the 600,000-row wide corpus")
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()

	// Keep this seed and field distribution stable for baseline comparisons.
	r := rand.New(rand.NewPCG(77001203, 9))
	gs := &GatewayService{}
	ag := &AntigravityGatewayService{}
	for i := 0; i < 600000; i++ {
		frames := []string{differentialWideUsage(r, true)}
		for n := r.IntN(4); n > 0; n-- {
			frames = append(frames, differentialWideUsage(r, false))
		}
		events := make([]string, len(frames))
		for j, usage := range frames {
			if j == 0 {
				events[j] = `{"type":"message_start","message":{"usage":` + usage + `}}`
			} else {
				events[j] = `{"type":"message_delta","usage":` + usage + `}`
			}
		}
		a, b, c, t1, t2 := &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}, &ClaudeUsage{}
		for _, event := range events {
			gs.parseSSEUsage(event, a)
			parseSSEUsagePassthrough(event, b)
			ag.extractSSEUsage("data: "+event, c)
			var typed apicompat.AnthropicStreamEvent
			if err := json.Unmarshal([]byte(event), &typed); err != nil {
				t.Fatal(err)
			}
			observeClaudeIterationEvent(event, t1)
			if typed.Message != nil {
				mergeAnthropicUsage(t1, typed.Message.Usage, typed.Type)
				mergeAnthropicUsage(t2, typed.Message.Usage)
			} else if typed.Usage != nil {
				mergeAnthropicUsage(t1, *typed.Usage, typed.Type)
				mergeAnthropicUsage(t2, *typed.Usage)
			}
		}
		body := `{"type":"message","usage":` + frames[len(frames)-1] + `}`
		d := parseClaudeUsageFromResponseBody([]byte(body))
		e := ag.extractClaudeUsage([]byte(body))
		_, err := fmt.Fprintf(f, "%d\t%s\tA\t%s\tB\t%s\tC\t%s\tT1\t%s\tT2\t%s\tD\t%s\tE\t%s\n",
			i, strings.Join(frames, " || "), differentialRow(a), differentialRow(b), differentialRow(c),
			differentialRow(t1), differentialRow(t2), differentialRow(d), differentialRow(e))
		if err != nil {
			t.Fatal(err)
		}
	}
}
