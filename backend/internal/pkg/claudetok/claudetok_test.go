// Ported from ctok by Sander Land, MIT license.
package claudetok

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMessageHello(t *testing.T) {
	got, err := CountMessage("hello, world", FamilyV3)
	if err != nil || got != 10 {
		t.Fatalf("got %d, %v; want 10", got, err)
	}
}

func TestFamiliesForModel(t *testing.T) {
	tests := []struct {
		model string
		want  Family
	}{
		{"claude-3-5-sonnet-20241022", FamilyV3}, {"claude-sonnet-4-5-20250929", FamilyV3}, {"claude-opus-4-6", FamilyV3}, {"claude-opus-4-7", FamilyV47}, {"claude-opus-4-8", FamilyV48}, {"anthropic/claude-opus-5.5", FamilyV48}, {"us.anthropic.claude-sonnet-5-5-thinking", FamilyV48}, {"claude-fable-5", FamilyV48}, {"claude-mythos-5-2", FamilyV48},
	}
	for _, tt := range tests {
		got := FamiliesForModel(tt.model)
		if len(got) != 1 || got[0] != tt.want {
			t.Errorf("%s = %v want %s", tt.model, got, tt.want)
		}
	}
	if got := FamiliesForModel("claude-unknown-4-7"); len(got) != 3 {
		t.Errorf("unknown = %v", got)
	}
}

func BenchmarkCountText(b *testing.B) {
	for _, n := range []int{1024, 100 * 1024, 1024 * 1024} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			text := strings.Repeat("Hello, world! 中文 text 12345.\n", n/len("Hello, world! 中文 text 12345.\n")+1)[:n]
			if _, err := CountText(text, FamilyV3); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(n))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := CountText(text, FamilyV3); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
func TestLoadMetrics(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	a, err := loadVocabulary(dataV3)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadVocabulary(dataV47)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(a)
	runtime.KeepAlive(b)
	t.Logf("both vocabularies retained heap delta=%d bytes load=%s", int64(after.HeapAlloc)-int64(before.HeapAlloc), elapsed)
}

func TestContentAndUnknownFamily(t *testing.T) {
	got, err := CountText("hello, world", FamilyV3)
	if err != nil || got != 3 {
		t.Fatalf("CountText = %d, %v; want 3", got, err)
	}
	got, err = CountTextMax("hello, world", "unknown")
	if err != nil || got != 4 {
		t.Fatalf("CountTextMax = %d, %v; want 4", got, err)
	}
	if _, err = CountMessage("hello", Family("invalid")); err == nil {
		t.Fatal("invalid family accepted")
	}
}

func TestModelMessageRules(t *testing.T) {
	for _, tc := range []struct {
		model  string
		family Family
		frame  int
		trim   bool
	}{
		{"claude-3-5-sonnet-20241022", FamilyV3, 7, false},
		{"claude-sonnet-4-20250514", FamilyV3, 7, false},
		{"us.anthropic.claude-opus-4-7[1m]", FamilyV47, 11, false},
		{"claude-opus-4-8-20261201", FamilyV48, 6, false},
		{"claude-opus-5", FamilyV48, 6, true},
		{"us.anthropic.claude-opus-5-20261001-v1:0", FamilyV48, 6, true},
		{"claude-opus-5-5", FamilyV48, 8, false},
		{"claude-sonnet-5-5", FamilyV48, 8, false},
		{"anthropic/claude-sonnet-5.5-20261201[1m]", FamilyV48, 8, false},
		{"claude-haiku-5-5", FamilyV48, 8, false},
		{"claude-fable-5-1", FamilyV48, 8, false},
		{"claude-sonnet-5", FamilyV48, 6, false},
		{"claude-unknown", FamilyV48, 6, false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			rules := MessageRulesForModel(tc.model)
			if FamilyForModel(tc.model) != tc.family || rules.Frame != tc.frame {
				t.Fatalf("rules = %+v, family = %v", rules, FamilyForModel(tc.model))
			}
			text := " x\u00a0 \r\n\t\f\v"
			for _, role := range []string{"user", "system", "assistant"} {
				want := text
				if tc.trim && role != "assistant" {
					want = " x\u00a0"
				}
				if got := rules.Text(role, text); got != want {
					t.Fatalf("%s = %q, want %q", role, got, want)
				}
			}
		})
	}
}
