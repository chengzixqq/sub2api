package service

import (
	"math"
	"strconv"
	"strings"
	"sync"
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
	mu                                      sync.Mutex
	budget                                  *streamBufferBudget
	buffer                                  []byte
	tail                                    textTokenEstimate
	released, overflow                      bool
	sentModel, model, countedModel          string
	countedBytes, prefixTokens, prefixProxy int
	events, reported                        int
	accepted, terminal                      bool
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
	m := &StreamOutputMeter{budget: &processStreamBuffers}
	c.Set(streamOutputMeterKey, m)
	return m
}

// Replacing the pointer also isolates late frames from an old observer.
func ResetStreamOutputMeter(c *gin.Context) {
	if c != nil {
		lookupStreamOutputMeter(c).Release()
		c.Set(streamOutputMeterKey, &StreamOutputMeter{budget: &processStreamBuffers})
	}
}

func (m *StreamOutputMeter) Snapshot() StreamOutputMeterSnapshot {
	return m.SnapshotForModel("")
}

// Status captures attempt flags without running a tokenizer on successful
// requests that will settle from upstream usage.
func (m *StreamOutputMeter) Status() StreamOutputMeterSnapshot {
	if m == nil {
		return StreamOutputMeterSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status()
}

func (m *StreamOutputMeter) status() StreamOutputMeterSnapshot {
	return StreamOutputMeterSnapshot{ContentEvents: m.events, ReportedPartialOutput: m.reported, Accepted: m.accepted, TerminalUsageSeen: m.terminal}
}

func (m *StreamOutputMeter) SnapshotForModel(model string) StreamOutputMeterSnapshot {
	if m == nil {
		return StreamOutputMeterSnapshot{}
	}
	m.mu.Lock()
	if model == "" {
		model = firstNonEmpty(m.model, m.sentModel)
	}
	s := m.status()
	tail := m.tail.count()
	size := len(m.buffer)
	prefix, proxy := 0, 0
	var text string
	if size > 0 {
		if m.countedBytes == size && m.countedModel == model {
			prefix, proxy = m.prefixTokens, m.prefixProxy
		} else {
			// Copy the bounded prefix together with its event and tail snapshot.
			// Observers and Release can proceed while the tokenizer is running.
			text = string(m.buffer)
		}
	}
	m.mu.Unlock()

	if text != "" {
		prefix = countStreamPrefix(text, model)
		if size >= 4<<10 && strings.HasPrefix(tokenModelName(model), "claude-") {
			proxy = estimateCalibratedText(text)
		}
		m.mu.Lock()
		if len(m.buffer) == size {
			m.countedModel, m.countedBytes = model, size
			m.prefixTokens, m.prefixProxy = prefix, proxy
		}
		m.mu.Unlock()
	}
	if proxy > 0 {
		tail = int(math.Round(float64(tail) * float64(prefix) / float64(proxy)))
	}
	s.MeteredOutputTokens = max(s.ContentEvents, prefix+tail)
	return s
}

func (m *StreamOutputMeter) observeModel(model string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.model = model
}

func setStreamSentModel(c *gin.Context, model string) {
	m := lookupStreamOutputMeter(c)
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentModel = model
}

func (m *StreamOutputMeter) EstimationModel(response, sent string) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return firstNonEmpty(response, m.model, m.sentModel, sent)
}

// Consume a validated JSON string directly. gjson's string accessor unescapes
// into a fresh buffer for escaped text. The borrowed view avoids that buffer.
func (m *StreamOutputMeter) text(v rawJSONView) bool {
	if !v.hasString() {
		return false
	}
	s := string(v[1 : len(v)-1])
	for len(s) > 0 {
		at := strings.IndexByte(s, '\\')
		if at < 0 {
			m.appendText(s)
			break
		}
		m.appendText(s[:at])
		s = s[at+1:]
		var r rune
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
		var buf [utf8.UTFMax]byte
		m.appendText(string(utf8.AppendRune(buf[:0], r)))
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
	}
	m.captureAnthropic(v)
}

func (m *StreamOutputMeter) captureAnthropic(v rawJSONView) {
	content := false
	addBlock := func(block rawJSONView) bool {
		for _, key := range []string{"text", "thinking", "partial_json"} {
			if m.text(block.field(key)) {
				content = true
			}
		}
		return false
	}
	switch v.field("type") {
	case `"message_start"`:
		v.field("message.content").any(addBlock)
	case `"content_block_start"`:
		addBlock(v.field("content_block"))
	case `"content_block_delta"`:
		addBlock(v.field("delta"))
	}
	if content {
		m.accepted = true
		m.events++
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
		delta := v.field("delta")
		if m.text(delta) {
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
				m.appendText(string(args))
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
