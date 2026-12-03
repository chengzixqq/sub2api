package service

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const streamOutputMeterKey = "gateway.stream_output_meter"

// A Claude prelude can be sent before either content or a rejection. Keep the
// existing latency observation independent from the billing delivery flag.
func markClaudeContentDelivery(c *gin.Context, data string) {
	if c == nil || c.GetBool(GatewayUpstreamDeliveredKey) {
		return
	}
	if openAIClientEventHasContent(data) ||
		(gjson.Get(data, "type").Str == "message_start" && gjson.Valid(data) &&
			rawJSONView(strings.TrimSpace(data)).field("message.content").any(openAIMessageBlockHasContent)) {
		c.Set(GatewayUpstreamDeliveredKey, true)
	}
}

// StreamOutputMeter observes one upstream attempt. The lock makes a frame
// and its terminal/report flags visible together, including to shadow readers.
type StreamOutputMeter struct {
	// High-entropy ASCII identifiers (hex, base64, etc.) can approach one
	// token per byte. Keep runs across frames and retroactively include
	// their prefix when a run becomes identifiable.
	denseASCII, runLength int
	runLetters, runDigits bool
	runLowercase          bool
	runVowels             int
	runUppercaseCount     int
	runWordLength         int
	runWordBytes          [8]byte

	mu                                                          sync.Mutex
	ascii, asciiLetters, asciiWords, englishStopWords           int
	binarySymbols, bmp, cyrillic, astral, joins, chunks, events int
	class                                                       byte
	digits                                                      int
	accepted, terminal                                          bool
	reported                                                    int
}

type StreamOutputMeterSnapshot struct {
	MeteredOutputTokens   int
	ContentEvents         int
	ReportedPartialOutput int
	Accepted              bool
	TerminalUsageSeen     bool
}

func lookupStreamOutputMeter(c *gin.Context) *StreamOutputMeter {
	if c == nil {
		return nil
	}
	v, _ := c.Get(streamOutputMeterKey)
	m, _ := v.(*StreamOutputMeter)
	return m
}

func StreamOutputMeterFor(c *gin.Context) *StreamOutputMeter {
	if m := lookupStreamOutputMeter(c); m != nil || c == nil {
		return m
	}
	m := &StreamOutputMeter{}
	c.Set(streamOutputMeterKey, m)
	return m
}

// Replacing the pointer also isolates late frames from an old observer.
func ResetStreamOutputMeter(c *gin.Context) {
	if c != nil {
		c.Set(streamOutputMeterKey, &StreamOutputMeter{})
	}
}

func (m *StreamOutputMeter) Snapshot() StreamOutputMeterSnapshot {
	if m == nil {
		return StreamOutputMeterSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	wordCount, stopWordCount := m.asciiWords, m.englishStopWords
	if m.runLetters && !m.runDigits {
		wordCount++
		if isEnglishMeterStopWord(m.runWordBytes[:min(m.runWordLength, len(m.runWordBytes))]) {
			stopWordCount++
		}
	}
	fragmentationFloor := 0
	if wordCount < 8 || stopWordCount*5 < wordCount {
		fragmentationFloor = (m.asciiLetters + 11) / 12
	}
	est := max(m.events, (m.ascii+2*(m.denseASCII+m.denseRunLength()+m.binarySymbols)+2)/3+3*m.bmp+m.cyrillic+4*m.astral+m.joins+fragmentationFloor, m.chunks)
	return StreamOutputMeterSnapshot{est, m.events, m.reported, m.accepted, m.terminal}
}

func (m *StreamOutputMeter) denseRunLength() int {
	randomWord := m.runLowercase && !m.runDigits && m.runLength >= 6 && m.runVowels <= 1
	if m.runLetters && (m.runLength >= 6 && (m.runDigits || m.runUppercaseCount >= 2) || m.runLength >= 128 || randomWord) {
		return m.runLength
	}
	return 0
}

func isEnglishMeterStopWord(word []byte) bool {
	switch string(word) {
	case "the", "that", "while", "we", "and", "by", "is", "are", "was", "were", "for", "with", "from", "this", "these", "those", "it", "its", "not", "but", "or", "if", "they", "them", "their", "you", "your", "our", "he", "she", "has", "have", "had", "be", "been", "being", "will", "would", "could", "should", "which", "who", "when", "where", "what", "because", "than", "then", "so", "as", "into", "over", "under", "after", "before", "again", "next":
		return true
	default:
		return false
	}
}

func (m *StreamOutputMeter) finishASCIIWord() {
	if !m.runLetters || m.runDigits {
		return
	}
	m.asciiWords++
	if isEnglishMeterStopWord(m.runWordBytes[:min(m.runWordLength, len(m.runWordBytes))]) {
		m.englishStopWords++
	}
}

func (m *StreamOutputMeter) countRune(r rune) {
	switch {
	case r < utf8.RuneSelf:
		m.ascii++
		if r == '/' || r == '+' || r == '=' {
			m.binarySymbols++
		}
	case unicode.In(r, unicode.Cyrillic):
		m.cyrillic++
	case r <= 0xffff:
		m.bmp++
		if r == 0x200d {
			m.joins++
		}
	default:
		m.astral++
	}
	var class byte
	switch {
	case unicode.IsLetter(r):
		class = 'l'
	case unicode.IsDigit(r):
		class = 'd'
	case r == '\n' || r == '\r':
		class = 'n'
	case unicode.IsSpace(r):
		class = 's'
	default:
		class = 'p'
	}
	if r < utf8.RuneSelf && (class == 'l' || class == 'd') {
		if m.runLength == 0 {
			m.runLowercase = true
			m.runVowels = 0
			m.runUppercaseCount = 0
			m.runWordLength = 0
		}
		m.runLength++
		m.runLetters = m.runLetters || class == 'l'
		m.runDigits = m.runDigits || class == 'd'
		if class == 'l' {
			m.asciiLetters++
			letter := byte(r)
			if letter >= 'A' && letter <= 'Z' {
				m.runUppercaseCount++
				letter += 'a' - 'A'
			}
			if m.runWordLength < len(m.runWordBytes) {
				m.runWordBytes[m.runWordLength] = letter
			}
			m.runWordLength++
		}
		if r < 'a' || r > 'z' {
			m.runLowercase = false
		}
		if r == 'a' || r == 'e' || r == 'i' || r == 'o' || r == 'u' {
			m.runVowels++
		}
	} else {
		m.denseASCII += m.denseRunLength()
		m.finishASCIIWord()
		m.runLength = 0
		m.runLetters, m.runDigits = false, false
		m.runLowercase = false
		m.runVowels = 0
		m.runUppercaseCount = 0
		m.runWordLength = 0
	}
	if class != m.class || class == 'd' && m.digits == 3 || class == 'p' {
		m.chunks++
		m.digits = 0
	}
	if class == 'd' {
		m.digits++
	}
	m.class = class
}

// Consume a validated JSON string directly. gjson's string accessor unescapes
// into a fresh buffer for escaped text. The borrowed view avoids that buffer.
func (m *StreamOutputMeter) text(v rawJSONView) bool {
	if !v.hasString() {
		return false
	}
	s := string(v[1 : len(v)-1])
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		s = s[n:]
		if r == '\\' {
			esc := s[0]
			s = s[1:]
			switch esc {
			case 'u':
				code, _ := strconv.ParseUint(s[:4], 16, 16)
				r = rune(code)
				s = s[4:]
				if r >= 0xd800 && r < 0xdc00 && len(s) >= 6 && strings.HasPrefix(s, `\u`) {
					low, _ := strconv.ParseUint(s[2:6], 16, 16)
					if low >= 0xdc00 && low < 0xe000 {
						r = utf16.DecodeRune(r, rune(low))
						s = s[6:]
					}
				}
			case 'n':
				r = '\n'
			case 'r':
				r = '\r'
			case 't':
				r = '\t'
			case 'f':
				r = '\f'
			case 'b':
				r = '\b'
			default:
				r = rune(esc)
			}
		}
		m.countRune(r)
	}
	return true
}

func meterPayload(payload []byte) rawJSONView {
	if !gjson.ValidBytes(payload) {
		return ""
	}
	v := rawJSONView(strings.TrimSpace(openAIWSPayloadStringView(payload)))
	typ := v.field("type")
	if v.field("error").hasValue() || typ == `"error"` || typ == `"ping"` {
		return ""
	}
	return v
}

func (m *StreamOutputMeter) report(value rawJSONView, terminal bool) {
	if value.hasString() {
		value = value[1 : len(value)-1]
	}
	n, ok := boundedJSONNonNegativeInt(gjson.Result{Type: gjson.Number, Raw: string(value)})
	if ok {
		m.reported = max(m.reported, n)
		m.terminal = m.terminal || (terminal && n > 0)
	}
}

func (m *StreamOutputMeter) observeAnthropic(payload []byte) {
	if m == nil {
		return
	}
	v := meterPayload(payload)
	if v == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch v.field("type") {
	case `"message_start"`:
		m.accepted = true
		m.report(v.field("message.usage.output_tokens"), false)
	case `"message_delta"`, `"message_stop"`:
		m.report(v.field("usage.output_tokens"), true)
	case `"message"`:
		m.report(v.field("usage.output_tokens"), true)
	case `"content_block_delta"`:
		content := false
		delta := v.field("delta")
		for _, key := range []string{"text", "thinking", "partial_json"} {
			if m.text(delta.field(key)) {
				content = true
			}
		}
		if content {
			m.accepted = true
			m.events++
		}
	}
}

func (m *StreamOutputMeter) observeOpenAI(payload []byte, eventType string) {
	if m == nil {
		return
	}
	v := meterPayload(payload)
	if v == "" || eventType == "error" || eventType == "ping" {
		return
	}
	if eventType == "" {
		var scratch [32]byte
		eventType = v.field("type").identifier(&scratch)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch eventType {
	case "response.created", "response.in_progress":
		m.accepted = true
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		if m.text(v.field("delta")) {
			m.accepted = true
			m.events++
		}
	case "response.completed", "response.incomplete", "response.failed", "response.done":
		m.report(v.field("response.usage.output_tokens"), true)
	default:
		choices := v.field("choices")
		if choices == "" {
			return
		}
		m.accepted = true
		content, terminal, sawChoice := false, false, false
		choices.any(func(choice rawJSONView) bool {
			sawChoice = true
			terminal = terminal || choice.field("finish_reason").hasString()
			delta := choice.field("delta")
			for _, key := range []string{"content", "reasoning_content", "reasoning", "refusal"} {
				if m.text(delta.field(key)) {
					content = true
				}
			}
			delta.field("tool_calls").any(func(call rawJSONView) bool {
				if m.text(call.field("function.arguments")) {
					content = true
				}
				return false
			})
			return false
		})
		if content {
			m.accepted = true
			m.events++
		}
		m.report(v.field("usage.completion_tokens"), terminal || !sawChoice)
	}
}

func (m *StreamOutputMeter) observeGemini(payload []byte) {
	if m == nil {
		return
	}
	v := meterPayload(payload)
	if v == "" {
		return
	}
	for range 2 {
		nested := v.field("response")
		if nested == "" {
			break
		}
		v = nested
	}
	candidates := v.field("candidates")
	m.mu.Lock()
	defer m.mu.Unlock()
	if candidates != "" {
		m.accepted = true
	}
	content, finished := false, false
	candidates.any(func(c rawJSONView) bool {
		finished = finished || c.field("finishReason").hasString()
		c.field("content.parts").any(func(part rawJSONView) bool {
			if m.text(part.field("text")) {
				content = true
			}
			if args := part.field("functionCall.args"); args.hasValue() {
				for _, r := range string(args) {
					m.countRune(r)
				}
				content = true
			}
			return false
		})
		return false
	})
	if content {
		m.accepted = true
		m.events++
	}
	m.report(v.field("usageMetadata.candidatesTokenCount"), finished)
}

func (o *upstreamResponseModelObserver) outputMeter() *StreamOutputMeter {
	if o == nil {
		return nil
	}
	return o.meter
}
