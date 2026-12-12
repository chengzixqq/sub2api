package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// anthropicCompatDisconnectDrainInterval 是 gateway.stream_data_interval_timeout
// 未启用时，客户端断开后继续读取上游的读间隔上限，与该配置项的默认值一致。
var anthropicCompatDisconnectDrainInterval = 180 * time.Second

// anthropicCompatStream 是 Anthropic 上游经 chat/responses 兼容入口流式转发时的
// 上游读取状态。上游请求 ctx 与客户端解绑，客户端断开后调用方停止向下游写入、
// 继续读取上游以合并最终 usage。逐行读间隔受 gateway.stream_data_interval_timeout
// 限制；该配置未启用时，客户端断开后以 anthropicCompatDisconnectDrainInterval 限制。
type anthropicCompatStream struct {
	pump         *anthropicNativeLinePump
	body         io.Closer
	maxLineSize  int
	jsonLimits   *sseEventLimits
	logPrefix    string
	requestID    string
	bedrockUsage *bedrockStreamUsage
	// clientGone 是请求 ctx 的 Done，客户端断开后为 nil。
	clientGone <-chan struct{}

	clientDisconnected bool
	sawMessageStart    bool
	usageObserved      bool
	// sawTerminal 表示上游已发出 message_stop、带 stop_reason 的 message_delta 或 [DONE]。
	sawTerminal bool
	// upstreamErr* 记录上游流内的 error 事件；收到后调用方结束读取。
	upstreamErrType    string
	upstreamErrMessage string
	upstreamErrPayload string
	// readErr 是上游流结束的原因（io.EOF、读错误或 errAnthropicNativeStreamIdle）。
	readErr         error
	frames          openAICompatSSEFrameParser
	jsonBody        strings.Builder
	jsonMode        bool
	jsonDepth       int
	jsonInString    bool
	jsonEscaped     bool
	pendingLine     string
	hasPendingLine  bool
	sawSSE          bool
	payloadFinished bool
}

// anthropicCompatStreamFailure 描述客户端在线时上游流未正常结束的原因：
// err 返回给调用方，errType / message 写入下游的终止错误事件。
type anthropicCompatStreamFailure struct {
	err           error
	status        int
	errType       string
	message       string
	usageObserved bool
}

func (failure *anthropicCompatStreamFailure) Error() string {
	return failure.err.Error()
}

func (failure *anthropicCompatStreamFailure) Unwrap() error {
	return failure.err
}

// newAnthropicCompatStream 启动上游行泵；调用方 defer stop()。
func newAnthropicCompatStream(cfg *config.Config, c *gin.Context, resp *http.Response, logPrefix, requestID string) *anthropicCompatStream {
	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if cfg != nil && cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(cfg, maxLineSize, func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		if token != nil {
			return advance, data[:advance], err
		}
		return advance, nil, err
	}))
	stream := &anthropicCompatStream{
		pump:        newAnthropicNativeLinePump(scanner, anthropicNativeStreamInterval(cfg), cfg),
		body:        resp.Body,
		maxLineSize: maxLineSize,
		jsonLimits:  newSSEEventLimits(cfg, maxLineSize),
		logPrefix:   logPrefix,
		requestID:   requestID,
	}
	if _, ok := resp.Body.(*bedrockCompatBody); ok {
		stream.bedrockUsage = &bedrockStreamUsage{}
	}
	if c.Request != nil {
		stream.clientGone = c.Request.Context().Done()
	}
	return stream
}

func (st *anthropicCompatStream) stop() {
	st.pump.stop()
}

// markClientDisconnected 标记客户端已断开，此后调用方不再向下游写入；读间隔上限
// 未启用时以 anthropicCompatDisconnectDrainInterval 启用。
func (st *anthropicCompatStream) markClientDisconnected() {
	if st.clientDisconnected {
		return
	}
	st.clientDisconnected = true
	st.clientGone = nil
	st.pump.enableInterval(anthropicCompatDisconnectDrainInterval)
	logger.L().Info(st.logPrefix+" stream: client disconnected, continuing to drain upstream for billing",
		zap.String("request_id", st.requestID),
	)
}

// nextLine 返回上游下一行；ok=false 表示上游流已结束，原因记入 readErr。
// 读间隔超时时关闭 body，解除泵 goroutine 阻塞中的读并释放上游连接。
// 上游流结束时请求 ctx 已取消的，按客户端已断开收尾。
func (st *anthropicCompatStream) nextLine() (string, bool) {
	for {
		line, err := st.pump.nextOrClientGone(st.clientGone)
		if err == nil {
			trimmedLine := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if payload, ok := extractOpenAISSEDataLine(trimmedLine); ok && strings.TrimSpace(payload) == "[DONE]" {
				st.sawTerminal = true
			}
			return line, true
		}
		if errors.Is(err, errAnthropicNativeClientGone) {
			st.markClientDisconnected()
			continue
		}
		if st.clientGone != nil {
			select {
			case <-st.clientGone:
				st.clientDisconnected = true
				st.clientGone = nil
			default:
			}
		}
		st.readErr = err
		switch {
		case errors.Is(err, errAnthropicNativeStreamIdle):
			_ = st.body.Close()
			logger.L().Warn(st.logPrefix+" stream: data interval timeout",
				zap.String("request_id", st.requestID),
				zap.Duration("interval", st.pump.interval),
				zap.Bool("client_disconnected", st.clientDisconnected),
			)
		case errors.Is(err, io.EOF), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			// 正常收流或取消：不记日志。
		default:
			logger.L().Warn(st.logPrefix+" stream: read error",
				zap.Error(err),
				zap.String("request_id", st.requestID),
			)
		}
		return "", false
	}
}

// nextPayload shares framing across buffered and streaming compatibility readers.
// Finish dispatches the last complete data frame even when EOF has no blank line.
func (st *anthropicCompatStream) nextPayload() (string, bool) {
	for !st.payloadFinished {
		rawLine, ok := st.pendingLine, st.hasPendingLine
		if ok {
			st.pendingLine = ""
			st.hasPendingLine = false
		} else {
			rawLine, ok = st.nextLine()
		}
		if !ok {
			st.payloadFinished = true
			if st.jsonMode {
				return st.framePayload(openAICompatSSEFrame{Data: st.jsonBody.String()}), strings.TrimSpace(st.jsonBody.String()) != ""
			}
			frame, found := st.frames.Finish()
			return st.framePayload(frame), found
		}
		line := strings.TrimSuffix(strings.TrimSuffix(rawLine, "\n"), "\r")
		_, isEvent := extractOpenAISSEEventLine(line)
		_, isData := extractOpenAISSEDataLine(line)
		if st.jsonMode && (isEvent || isData) {
			st.jsonBody.Reset()
			st.jsonLimits.bytes, st.jsonLimits.lines = 0, 0
			st.jsonMode = false
			st.jsonDepth = 0
			st.jsonInString = false
			st.jsonEscaped = false
		}
		if !st.jsonMode && strings.HasPrefix(strings.TrimSpace(line), "{") {
			if frame, found := st.frames.Finish(); found {
				st.pendingLine, st.hasPendingLine = rawLine, true
				return st.framePayload(frame), true
			}
			st.jsonMode = true
		}
		if st.jsonMode {
			nonempty := len(strings.TrimRight(rawLine, "\r\n")) > 0
			if int64(len(rawLine)) > st.jsonLimits.maxBytes-st.jsonLimits.bytes || nonempty && st.jsonLimits.lines >= st.jsonLimits.maxLines {
				st.readErr = bufio.ErrTooLong
				st.payloadFinished = true
				_ = st.body.Close()
				return "", false
			}
			st.jsonLimits.bytes += int64(len(rawLine))
			if nonempty {
				st.jsonLimits.lines++
			}
			_, _ = st.jsonBody.WriteString(line)
			_ = st.jsonBody.WriteByte('\n')
			for _, char := range line {
				if st.jsonInString {
					switch {
					case st.jsonEscaped:
						st.jsonEscaped = false
					case char == '\\':
						st.jsonEscaped = true
					case char == '"':
						st.jsonInString = false
					}
					continue
				}
				switch char {
				case '"':
					st.jsonInString = true
				case '{', '[':
					st.jsonDepth++
				case '}', ']':
					st.jsonDepth--
				}
			}
			if st.jsonDepth <= 0 {
				payload := st.jsonBody.String()
				st.jsonBody.Reset()
				st.jsonLimits.bytes, st.jsonLimits.lines = 0, 0
				st.jsonMode = false
				st.jsonDepth = 0
				st.jsonInString = false
				st.jsonEscaped = false
				if json.Valid([]byte(payload)) && (!st.sawSSE || gjson.Get(payload, "type").String() == "error" || gjson.Get(payload, "error").IsObject()) {
					return st.framePayload(openAICompatSSEFrame{Data: payload}), true
				}
			}
			continue
		}
		if isEvent || isData {
			st.sawSSE = true
		}
		if frame, found := st.frames.AddLine(line); found {
			return st.framePayload(frame), true
		}
	}
	return "", false
}

func (st *anthropicCompatStream) framePayload(frame openAICompatSSEFrame) string {
	payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
	if st.bedrockUsage != nil {
		payload = string(st.bedrockUsage.observe([]byte(payload)))
	}
	if strings.TrimSpace(gjson.Get(payload, "type").String()) == "" && gjson.Get(payload, "error").IsObject() {
		payload = openAICompatPayloadWithEventType(payload, "error")
	}
	if gjson.Get(payload, "usage").IsObject() || gjson.Get(payload, "message.usage").IsObject() {
		st.usageObserved = true
	}
	return payload
}

// observeAnthropicCompatError handles errors independently of the typed usage
// schema, and preserves cumulative counters already observed on the stream.
func (s *GatewayService) observeAnthropicCompatError(st *anthropicCompatStream, payload string, usage *ClaudeUsage) bool {
	if !json.Valid([]byte(payload)) || gjson.Get(payload, "type").String() != "error" {
		return false
	}
	st.observe(&apicompat.AnthropicStreamEvent{Type: "error"}, payload)
	// Bedrock snapshots exclude nested error.usage, so merge it last.
	st.syncBedrockUsage(usage)
	s.mergeNativeMessagesErrorUsage(payload, usage)
	return true
}

func (st *anthropicCompatStream) syncBedrockUsage(usage *ClaudeUsage) {
	if st.bedrockUsage != nil {
		*usage = st.bedrockUsage.snapshot()
	}
}

// observe 记录决定收尾方式的上游事件。收到上游 error 事件时关闭上游 body，
// 调用方不再处理该事件并结束读取。
func (st *anthropicCompatStream) observe(event *apicompat.AnthropicStreamEvent, payload string) {
	switch event.Type {
	case "message_start":
		st.sawMessageStart = true
	case "message_stop":
		st.sawTerminal = true
	case "message_delta":
		if st.bedrockUsage == nil && event.Delta != nil && event.Delta.StopReason != "" {
			st.sawTerminal = true
		}
	case "error":
		st.upstreamErrPayload = payload
		st.upstreamErrType, st.upstreamErrMessage = AnthropicCompatStreamErrorFields(payload)
		_ = st.body.Close()
		logger.L().Warn(st.logPrefix+" stream: upstream error event",
			zap.String("request_id", st.requestID),
			zap.String("error_type", st.upstreamErrType),
			zap.String("error_message", st.upstreamErrMessage),
			zap.Bool("client_disconnected", st.clientDisconnected),
		)
	}
}

// AnthropicCompatStreamErrorFields returns the client error used in a converted stream.
func AnthropicCompatStreamErrorFields(payload string) (string, string) {
	return firstNonEmpty(gjson.Get(payload, "error.type").String(), "upstream_error"),
		firstNonEmpty(sanitizeUpstreamErrorMessage(gjson.Get(payload, "error.message").String()), "upstream stream error")
}

// PassthroughStreamHadErrorEvent reports whether baseline passthrough recognized
// an SSE error event. Payload-only frames retain the legacy per-line check.
func (e *UpstreamFailoverError) PassthroughStreamHadErrorEvent() bool {
	if strings.EqualFold(e.NativeMessagesEventName, "error") {
		return true
	}
	for _, line := range e.passthroughErrorFrame {
		if data, ok := extractAnthropicSSEDataLine(line); ok && gjson.Get(data, "type").String() == "error" {
			return true
		}
	}
	return false
}

// failure describes a failed upstream response while the client is connected.
// EOF after message_start requires a terminal event.
func (st *anthropicCompatStream) failure() *anthropicCompatStreamFailure {
	if st.clientDisconnected || st.sawTerminal && (st.bedrockUsage == nil || errors.Is(st.readErr, io.EOF)) {
		return nil
	}
	switch {
	case st.upstreamErrType != "":
		return &anthropicCompatStreamFailure{
			err:     &sseStreamErrorEventError{RawData: st.upstreamErrPayload},
			errType: st.upstreamErrType,
			message: st.upstreamErrMessage,
		}
	case errors.Is(st.readErr, errAnthropicNativeStreamIdle):
		return &anthropicCompatStreamFailure{
			err:     errAnthropicNativeStreamIdle,
			status:  http.StatusGatewayTimeout,
			errType: "stream_timeout",
			message: fmt.Sprintf("upstream stream idle for %s", st.pump.interval),
		}
	case errors.Is(st.readErr, bufio.ErrTooLong):
		return &anthropicCompatStreamFailure{
			err:     fmt.Errorf("stream usage incomplete: %w", st.readErr),
			errType: "response_too_large",
			message: fmt.Sprintf("upstream SSE line exceeded %d bytes", st.maxLineSize),
		}
	case st.readErr != nil && !errors.Is(st.readErr, io.EOF):
		return &anthropicCompatStreamFailure{
			err:     fmt.Errorf("stream usage incomplete: %w", st.readErr),
			errType: "stream_read_error",
			message: "upstream stream disconnected: " + sanitizeStreamError(st.readErr),
		}
	case st.sawMessageStart || st.bedrockUsage != nil:
		return &anthropicCompatStreamFailure{
			err:     errors.New("stream usage incomplete: missing terminal event"),
			errType: "stream_incomplete",
			message: "upstream stream ended without a terminal event",
		}
	default:
		return nil
	}
}

// finishAnthropicCompatStreamFailure preserves partial usage while leaving the
// final client-facing rule and protocol error rendering to the handler.
func finishAnthropicCompatStreamFailure(failure *anthropicCompatStreamFailure, result *ForwardResult) (*ForwardResult, error) {
	if result == nil || !result.Usage.hasObservedTokens() {
		return nil, failure
	}
	failure.usageObserved = true
	return result, failure
}

// anthropicCompatForwardFailure converts transport failures to the handler's
// typed retry contract. Streaming error events use the shared semantic mapper.
func (s *GatewayService) anthropicCompatForwardFailure(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, originalModel, mappedModel string, err error, outputStarted bool) error {
	var sseErr *sseStreamErrorEventError
	if errors.As(err, &sseErr) {
		failure := s.sseStreamErrorEventFailover(ctx, c, account, resp, sseErr.RawData, mappedModel, outputStarted)
		var streamFailure *anthropicCompatStreamFailure
		usageObserved := errors.As(err, &streamFailure) && streamFailure.usageObserved
		if outputStarted || usageObserved {
			// This attempt can commit the stream with a ping or a flush before any content chunk.
			failure.StreamErrorAfterOutput = outputStarted
			failure.NextAccountAction = NextAccountStop
			failure.RetryableOnSameAccount = false
		}
		return failure
	}
	if err == nil {
		return nil
	}
	status, code, message := http.StatusBadGateway, "stream_incomplete", sanitizeStreamError(err)
	var streamFailure *anthropicCompatStreamFailure
	if errors.As(err, &streamFailure) {
		code, message = streamFailure.errType, streamFailure.message
		if streamFailure.status != 0 {
			status = streamFailure.status
		}
	}
	if errors.Is(err, errAnthropicNativeStreamIdle) && s.rateLimitService != nil {
		s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
	}
	forwardErr := s.nativeMessagesStreamFailure(c, account, resp, status, code, message, err)
	var failure *UpstreamFailoverError
	if errors.As(forwardErr, &failure) {
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
	}
	return forwardErr
}

const anthropicCompatResponsesErrorWriterKey = "anthropic_compat_responses_error_writer"

type anthropicCompatResponsesErrorWriter struct {
	state    *apicompat.AnthropicEventToResponsesState
	restorer *apicompat.ResponsesClientToolStreamRestorer
	written  bool
}

// WriteAnthropicCompatResponsesStreamError writes the handler's mapped terminal
// error using the live response ID and tool restorer sequence. Repeated calls
// are handled without emitting another failure frame.
func WriteAnthropicCompatResponsesStreamError(c *gin.Context, status int, code, message string) bool {
	value, ok := c.Get(anthropicCompatResponsesErrorWriterKey)
	writer, valid := value.(*anthropicCompatResponsesErrorWriter)
	if !ok || !valid || writer == nil {
		return false
	}
	if !writer.written {
		writer.written = true
		writeAnthropicCompatResponsesStreamFailure(c, writer.state, writer.restorer, &anthropicCompatStreamFailure{status: status, errType: code, message: message})
	}
	return true
}

// writeAnthropicCompatCCStreamFailure 向 Chat Completions 流写出终止错误帧，
// 并标记响应已提交，handler 不再追加兜底错误。
func writeAnthropicCompatCCStreamFailure(c *gin.Context, failure *anthropicCompatStreamFailure) {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"type":    failure.errType,
			"message": failure.message,
		},
	})
	commitAnthropicCompatStreamFailure(c, failure, "data: "+string(payload)+"\n\n")
}

// writeAnthropicCompatResponsesStreamFailure 向 Responses 流写出 response.failed
// 终止事件，沿用流内的 response id；sequence_number 经 restorer 与已写出的事件
// 保持连续。写出后标记响应已提交。
func writeAnthropicCompatResponsesStreamFailure(c *gin.Context, state *apicompat.AnthropicEventToResponsesState, restorer *apicompat.ResponsesClientToolStreamRestorer, failure *anthropicCompatStreamFailure) {
	responseID := state.ResponseID
	if responseID == "" {
		responseID = "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	evt := apicompat.ResponsesStreamEvent{
		Type:           "response.failed",
		SequenceNumber: state.SequenceNumber,
		Response: &apicompat.ResponsesResponse{
			ID:        responseID,
			Object:    "response",
			CreatedAt: state.Created,
			Model:     state.Model,
			Status:    "failed",
			Output:    []apicompat.ResponsesOutput{},
			Error:     &apicompat.ResponsesError{Code: failure.errType, Message: failure.message},
		},
	}
	state.SequenceNumber++
	payload, err := json.Marshal(evt)
	if err != nil {
		return
	}
	payloads, _, err := restorer.RestoreEvent(payload)
	if err != nil {
		return
	}
	var frames strings.Builder
	for _, restored := range payloads {
		fmt.Fprintf(&frames, "event: %s\ndata: %s\n\n", gjson.GetBytes(restored, "type").String(), restored)
	}
	commitAnthropicCompatStreamFailure(c, failure, frames.String())
}

func commitAnthropicCompatStreamFailure(c *gin.Context, failure *anthropicCompatStreamFailure, frame string) {
	status := failure.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	MarkOpsStreamError(c, failure.errType, failure.message, status)
	MarkResponseCommitted(c)
	if _, err := io.WriteString(c.Writer, frame); err != nil {
		return
	}
	c.Writer.Flush()
}
