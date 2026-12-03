package service

import (
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
)

const streamBufferLimit = 128 << 10

type streamBufferBudget struct {
	used  atomic.Int64
	limit int64
}

var processStreamBuffers = streamBufferBudget{limit: 256 << 20}

func (b *streamBufferBudget) reserve(n int) bool {
	for {
		used := b.used.Load()
		if used+int64(n) > b.limit {
			return false
		}
		if b.used.CompareAndSwap(used, used+int64(n)) {
			return true
		}
	}
}

// Reserve the new backing array before allocating it. Both capacities count
// during copying. On budget pressure, keep as much of the prefix as fits
// so settlement can calibrate the unbuffered suffix against observed text.
func (m *StreamOutputMeter) appendText(text string) {
	if text == "" || m.released {
		return
	}
	if m.budget == nil || m.overflow {
		m.tail.add(text)
		return
	}
	size := min(streamBufferLimit, len(m.buffer)+len(text))
	if size > cap(m.buffer) {
		next := min(streamBufferLimit, max(256, 2*cap(m.buffer), size))
		// Round to a power of two so the budget tracks real backing capacity.
		capacity := 256
		for capacity < next {
			capacity *= 2
		}
		for ; capacity >= 256 && capacity > cap(m.buffer); capacity /= 2 {
			if m.budget.reserve(capacity) {
				buf := make([]byte, len(m.buffer), capacity)
				copy(buf, m.buffer)
				m.dropBuffer()
				m.buffer = buf
				break
			}
		}
	}
	n := min(len(text), cap(m.buffer)-len(m.buffer))
	if n < len(text) {
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		m.overflow = true
	}
	m.buffer = append(m.buffer, text[:n]...)
	m.tail.add(text[n:])
}

func (m *StreamOutputMeter) dropBuffer() {
	if cap(m.buffer) > 0 {
		m.budget.used.Add(-int64(cap(m.buffer)))
		m.buffer = nil
	}
}

// Release ends capture for an attempt. Late observer frames cannot reserve
// additional memory after a retry or the request's deferred settlement.
func (m *StreamOutputMeter) Release() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropBuffer()
	m.released = true
}

func tokenModelName(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if base, ok := strings.CutPrefix(s, "ft:"); ok {
		s, _, _ = strings.Cut(base, ":")
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	if _, name, ok := strings.Cut(s, "anthropic."); ok {
		s = name
	}
	return s
}

func isOpenAITokenModel(name string) bool {
	return strings.HasPrefix(name, "gpt-") || strings.HasPrefix(name, "chatgpt-") || strings.HasPrefix(name, "codex-") || strings.HasPrefix(name, "text-embedding-") ||
		len(name) >= 2 && name[0] == 'o' && name[1] >= '0' && name[1] <= '9'
}

func countStreamPrefix(text, model string) int {
	name := tokenModelName(model)
	switch {
	case strings.HasPrefix(name, "claude-"):
		if n, err := claudetok.CountText(text, claudetok.FamilyForModel(name)); err == nil {
			return n
		}
	case isOpenAITokenModel(name):
		if codec, err := openAIInputTokensCounterForModel(name); err == nil {
			if n, err := codec.Count(text); err == nil {
				return n
			}
		}
	}
	return estimateCalibratedText(text)
}
