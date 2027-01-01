package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"
	"github.com/xuanli27/octopus/internal/relay/stream"
	openaiInbound "github.com/xuanli27/octopus/internal/transformer/inbound/openai"
	"github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	openaiOutbound "github.com/xuanli27/octopus/internal/transformer/outbound/openai"
	"github.com/xuanli27/octopus/internal/utils/log"
)

func (ra *relayAttempt) handleStreamResponseV2(ctx context.Context, response *http.Response) error {
	return ra.handleHTTPStream(ctx, response, nil)
}

func (ra *relayAttempt) handleStreamResponsePassthroughV2(ctx context.Context, response *http.Response, cfg model.PassthroughConfig) error {
	return ra.handleHTTPStream(ctx, response, &cfg)
}

func (ra *relayAttempt) handleHTTPStream(ctx context.Context, response *http.Response, passthrough *model.PassthroughConfig) error {
	response.Body = compatibleStreamBody(response)
	ra.streamTerminal = false
	cfg := stream.StreamConfig{
		Context:      ctx,
		Source:       withCacheRatio(stream.NewFramedSSESource(response.Body, maxSSEEventSize), ra.channel, true),
		TerminalSeen: func() bool { return ra.streamTerminal },
	}
	if passthrough == nil {
		cfg.Transform = guardedStreamTransform(ra.transformStreamSSE, true)
		cfg.OnEnd = ra.endProtocolStream
	} else {
		observe := func(frame model.StreamFrame) {
			if ra.streamTerminal || len(passthrough.TerminalEvents) == 0 || len(frame.Data) == 0 {
				return
			}
			// Match the decoder's precedence. A stale SSE name must not
			// terminate a turn when the JSON still describes a delta.
			kind := strings.TrimSpace(frame.Event)
			if _, possible := passthrough.TerminalEvents[kind]; kind != "" && !possible {
				return
			}
			var envelope struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(frame.Data, &envelope) != nil {
				return
			}
			if envelope.Type != "" {
				kind = envelope.Type
			}
			_, ra.streamTerminal = passthrough.TerminalEvents[kind]
		}
		cfg.Transform = guardedStreamTransform(func(ctx context.Context, data []byte) ([]byte, error) {
			return ra.processStreamSSE(ctx, data, observe)
		}, true)
		cfg.OnEnd = func(ctx context.Context) ([]byte, error) {
			_, err := ra.finishProtocolStream(ctx, true)
			return nil, err
		}
		if passthrough.CollectMetrics {
			cfg.OnFinish = func(context.Context, []byte) error {
				ra.collectResponse()
				return nil
			}
		}
	}
	return ra.runStream(cfg)
}

// HTTP and WebSocket transports share timeouts, heartbeats, and codec cleanup.
func (ra *relayAttempt) runStream(cfg stream.StreamConfig) (resultErr error) {
	defer ra.closeFirstTokenBudget()
	defer ra.closeProtocolStream(&resultErr)
	ra.heartbeat.Hand()
	if ra.heartbeat != nil && ra.heartbeat.writeErr != nil {
		_ = cfg.Source.Close()
		return ra.heartbeat.writeErr
	}
	cfg.Writer = ra.getStreamWriter()
	cfg.HeartbeatInterval = streamHeartbeatInterval()
	if ra.firstTokenTimeOutSec > 0 && ra.firstTokenBudget == nil {
		cfg.FirstTokenTimeout = time.Duration(ra.firstTokenTimeOutSec) * time.Second
	}
	cfg.OnFirstToken = func() {
		ra.metrics.SetFirstTokenTime(time.Now())
		ra.stopFirstTokenTimer()
	}
	processor := stream.NewStreamProcessor(cfg)
	err := processor.Run()
	if processor.PayloadWritten() {
		ra.streamPayloadWritten.Store(true)
	}
	if errors.Is(err, errDownstreamWrite) {
		return err
	}
	if err != nil {
		if strings.Contains(err.Error(), "first token timeout") {
			return ra.firstTokenTimeoutError()
		}
		if timeoutErr := ra.firstTokenTimeoutIfNeeded(cfg.Context, err); timeoutErr != nil {
			return timeoutErr
		}
	}
	return err
}

func (ra *relayAttempt) transformStreamSSE(ctx context.Context, data []byte) ([]byte, error) {
	return ra.processStreamSSE(ctx, data, nil)
}

// FramedSSESource has already split the stream into complete events. For
// the common single-data-line format borrow its bytes instead of creating a
// second scanner. Delegate IDs, comments, multiline data and unusual framing
// to the full SSE parser.
func streamFrames(data []byte) iter.Seq2[model.StreamFrame, error] {
	return func(yield func(model.StreamFrame, error) bool) {
		if frame, ok := simpleSSEFrame(data); ok {
			yield(frame, nil)
			return
		}
		for event, err := range sse.Read(bytes.NewReader(data), &sse.ReadConfig{MaxEventSize: maxSSEEventSize}) {
			frame := model.StreamFrame{Event: event.Type, Data: []byte(event.Data), ID: event.LastEventID}
			if !yield(frame, err) {
				return
			}
		}
	}
}

func simpleSSEFrame(data []byte) (model.StreamFrame, bool) {
	var frame model.StreamFrame
	if len(data) >= maxSSEEventSize {
		return frame, false
	}
	if body, ok := bytes.CutSuffix(data, []byte("\n\n")); ok {
		data = body
	} else if body, ok := bytes.CutSuffix(data, []byte("\r\n\r\n")); ok {
		data = body
	} else {
		return frame, false
	}
	if rest, ok := bytes.CutPrefix(data, []byte("event:")); ok {
		name, next, found := bytes.Cut(rest, []byte("\n"))
		name = bytes.TrimSuffix(name, []byte("\r"))
		if !found || bytes.IndexByte(name, '\r') >= 0 {
			return frame, false
		}
		frame.Event = string(bytes.TrimPrefix(name, []byte(" ")))
		data = next
	}
	payload, ok := bytes.CutPrefix(data, []byte("data:"))
	if !ok || bytes.ContainsAny(payload, "\r\n") {
		return frame, false
	}
	frame.Data = bytes.TrimPrefix(payload, []byte(" "))
	return frame, true
}

// In passthrough mode consume the semantic events once for accounting, but
// preserve the original comments, IDs, data lines and provider-specific fields.
func (ra *relayAttempt) processStreamSSE(ctx context.Context, data []byte, observe func(model.StreamFrame)) ([]byte, error) {
	var output []byte
	for frame, err := range streamFrames(data) {
		if err != nil {
			return nil, err
		}
		converted, err := ra.transformStreamFrame(ctx, frame, observe != nil)
		if err != nil {
			return nil, err
		}
		if observe != nil {
			observe(frame)
		} else if len(output) == 0 {
			output = converted
		} else {
			output = append(output, converted...)
		}
	}
	if observe != nil {
		return mapResponseModelSSE(data, ra.requestModel, nil), nil
	}
	return output, nil
}

func (ra *relayAttempt) transformStreamData(ctx context.Context, data []byte) ([]byte, error) {
	return ra.transformStreamFrame(ctx, model.StreamFrame{Data: data}, false)
}

func (ra *relayAttempt) transformStreamFrame(ctx context.Context, frame model.StreamFrame, passthrough bool) ([]byte, error) {
	if !passthrough {
		if out, ok := ra.outAdapter.(*openaiOutbound.ChatOutbound); ok {
			if in, ok := ra.inAdapter.(*openaiInbound.ChatInbound); ok {
				if data, actual, handled := out.Decoder.RelayTextDelta(ctx, frame, &in.Encoder, ra.requestModel); handled {
					ra.observeResponseModelName(actual)
					return data, nil
				}
			}
		}
	}
	ra.observeResponseModel(frame.Data)
	if err := upstreamPayloadError(frame.Data, frame.Event); err != nil {
		return nil, err
	}
	if passthrough {
		_, frame.ObserveOnly = ra.inAdapter.(model.InboundPassthroughObserver)
	}
	events, ok, err := ra.decodeOutboundStreamFrame(ctx, frame)
	if err != nil {
		log.Warnf("failed to transform stream events: %v", err)
		return nil, err
	}
	if ok {
		return ra.encodeInboundStreamEvents(ctx, events, passthrough)
	}
	internalStream, err := ra.outAdapter.TransformStream(ctx, frame.Data)
	if err != nil {
		log.Warnf("failed to transform stream: %v", err)
		return nil, err
	}
	if internalStream == nil {
		return nil, nil
	}
	return ra.encodeInboundStreamResponse(ctx, internalStream)
}

func (ra *relayAttempt) decodeOutboundStreamFrame(ctx context.Context, frame model.StreamFrame) ([]model.StreamEvent, bool, error) {
	if _, ok := ra.inAdapter.(model.InboundStreamEventTransformer); !ok {
		return nil, false, nil
	}
	if adapter, ok := ra.outAdapter.(model.OutboundStreamFrameTransformer); ok {
		events, err := adapter.TransformStreamFrame(ctx, frame)
		return events, true, err
	}
	outEventAdapter, ok := ra.outAdapter.(model.OutboundStreamEventTransformer)
	if !ok {
		return nil, false, nil
	}
	events, err := outEventAdapter.TransformStreamEvent(ctx, frame.Data)
	if err != nil {
		return nil, true, err
	}
	return events, true, nil
}

func (ra *relayAttempt) endProtocolStream(ctx context.Context) ([]byte, error) {
	return ra.finishProtocolStream(ctx, false)
}

func (ra *relayAttempt) finishProtocolStream(ctx context.Context, passthrough bool) ([]byte, error) {
	adapter, ok := ra.outAdapter.(model.OutboundStreamFrameTransformer)
	if !ok {
		return nil, nil
	}
	ctx = context.WithoutCancel(ctx)
	events, err := adapter.EndStream(ctx)
	if err != nil {
		return nil, err
	}
	return ra.encodeInboundStreamEvents(ctx, events, passthrough)
}

func (ra *relayAttempt) closeProtocolStream(resultErr *error) {
	adapter, framed := ra.outAdapter.(model.OutboundStreamFrameTransformer)
	if framed {
		if err := adapter.CloseStream(); err != nil {
			*resultErr = errors.Join(*resultErr, err)
		}
	}
	if *resultErr != nil && !ra.streamPayloadWritten.Load() {
		if resetter, ok := ra.inAdapter.(model.InboundStreamResetter); ok {
			resetter.ResetStream()
		}
		ra.responseCollected.Store(false)
		if framed && ra.channel != nil {
			if fresh := outbound.Get(ra.channel.Type); fresh != nil {
				ra.outAdapter = fresh
			}
		}
	}
}

func (ra *relayAttempt) encodeInboundStreamEvents(ctx context.Context, events []model.StreamEvent, passthrough bool) ([]byte, error) {
	for _, event := range events {
		if event.Error != nil {
			return nil, newUpstreamResponseError(event.Error.Detail, event.Error.StatusCode)
		}
		if event.Kind == model.StreamEventKindError {
			return nil, newUpstreamResponseError(model.ErrorDetail{Message: "upstream stream error"}, 0)
		}
		// A Chat finish_reason or Anthropic message_delta can precede
		// usage. Only Responses ends with a status-bearing message stop.
		if event.Kind == model.StreamEventKindDone || (event.Kind == model.StreamEventKindMessageStop &&
			(event.Status == "completed" || event.Status == "incomplete")) {
			ra.streamTerminal = true
		}
	}
	if len(events) == 0 {
		return nil, nil
	}
	if passthrough {
		if observer, ok := ra.inAdapter.(model.InboundPassthroughObserver); ok {
			return nil, observer.ObserveStreamEvents(ctx, events)
		}
	}
	inEventAdapter, ok := ra.inAdapter.(model.InboundStreamEventTransformer)
	if !ok {
		return nil, nil
	}
	inStream, err := inEventAdapter.TransformStreamEvents(ctx, events)
	if err != nil {
		log.Warnf("failed to transform inbound stream events: %v", err)
		return nil, err
	}
	return mapResponseModelSSE(inStream, ra.requestModel, nil), nil
}

func (ra *relayAttempt) encodeInboundStreamResponse(ctx context.Context, internalStream *model.InternalLLMResponse) ([]byte, error) {
	if internalStream.Error != nil {
		return nil, newUpstreamResponseError(internalStream.Error.Detail, internalStream.Error.StatusCode)
	}
	inStream, err := ra.inAdapter.TransformStream(ctx, internalStream)
	if err != nil {
		log.Warnf("failed to transform stream: %v", err)
		return nil, err
	}
	return mapResponseModelSSE(inStream, ra.requestModel, nil), nil
}

// isEmptyUpstreamResponse reports whether a non-stream internal response has no
// usable payload for the client. Provider error objects are not empty — they are
// real failures handled elsewhere.
func isEmptyUpstreamResponse(resp *model.InternalLLMResponse) bool {
	if resp == nil {
		return true
	}
	if resp.Error != nil {
		return false
	}
	if len(resp.Choices) > 0 {
		return false
	}
	if len(resp.EmbeddingData) > 0 {
		return false
	}
	if len(resp.RawResponsesOutputItems) > 0 {
		return false
	}
	// Usage-only shell with no content is still useless to chat clients.
	return true
}

// collectResponse 收集响应信息
func (ra *relayAttempt) collectResponse() {
	if ra == nil || ra.inAdapter == nil || ra.metrics == nil {
		return
	}
	if !ra.responseCollected.CompareAndSwap(false, true) {
		return
	}
	internalResponse, err := ra.inAdapter.GetInternalResponse(ra.requestContext())
	if err != nil {
		log.Debugf("collectResponse: failed to get internal response: %v", err)
		return
	}
	if internalResponse == nil {
		log.Debugf("collectResponse: internal response is nil (stream may not be complete)")
		return
	}

	actualModel := strings.TrimSpace(internalResponse.Model)
	if actualModel == "" && ra.internalRequest != nil {
		actualModel = strings.TrimSpace(ra.internalRequest.Model)
	}
	ra.metrics.SetInternalResponse(internalResponse, actualModel)
}

type sniffedStreamBody struct {
	io.Closer
	reader      io.Reader
	contentType string
	checked     bool
}

func compatibleStreamBody(response *http.Response) io.ReadCloser {
	contentType := response.Header.Get("Content-Type")
	if contentType == "" || strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return response.Body
	}
	return &sniffedStreamBody{Closer: response.Body, reader: response.Body, contentType: contentType}
}

func (body *sniffedStreamBody) Read(buffer []byte) (int, error) {
	if !body.checked {
		if err := body.sniff(); err != nil {
			return 0, err
		}
	}
	return body.reader.Read(buffer)
}

func (body *sniffedStreamBody) sniff() error {
	reader := bufio.NewReaderSize(body.reader, 512)
	var prefix []byte
	for len(prefix) < 512 {
		line, err := reader.ReadSlice('\n')
		prefix = append(prefix, line...)
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte(":")) || bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte("id:")) || bytes.HasPrefix(trimmed, []byte("retry:")) {
			body.reader = io.MultiReader(bytes.NewReader(prefix), reader)
			body.checked = true
			return nil
		}
		if len(trimmed) > 0 || err != nil {
			break
		}
	}
	if err := upstreamPayloadError(prefix, ""); err != nil {
		return err
	}
	return fmt.Errorf("upstream returned non-SSE content-type %q for stream request: %s", body.contentType, string(prefix))
}
