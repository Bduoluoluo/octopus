package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/xuanli27/octopus/internal/helper"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/protocol/shared"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/relay/stream"
	"github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	openaiOutbound "github.com/xuanli27/octopus/internal/transformer/outbound/openai"
	"github.com/xuanli27/octopus/internal/utils/log"
)

func (ra *relayAttempt) forward() (int, error) {
	ctx := ra.requestContext()
	if ra.compactV2 {
		return ra.forwardCompactV2(ctx)
	}

	// 尝试上游 WebSocket（仅 OpenAI Response outbound 类型；必须是客户端 WS 入站且新开关显式启用）
	if ra.channel.Type == outbound.OutboundTypeOpenAIResponse &&
		ra.internalRequest.RawAPIFormat == model.APIFormatOpenAIResponse {

		shouldTryWS := false
		// Passthrough is now handled by forwardViaHTTP via PassthroughCapable interface
		if ra.internalRequest.IsOpenAIExactReplayRequest() {
			shouldTryWS = false
		} else if ra.c == nil {
			wsMode := effectiveResponsesWSMode(ra.channel)
			shouldTryWS = shouldEnableResponsesWS(ra.channel) && wsMode != responsesWSModeOff
		} else if requiresUpstreamWSContinuation(ra.internalRequest) {
			// Safety: HTTP ingress must not proactively use upstream WS for fresh requests,
			// but an explicit continuation cannot be safely failovered as ordinary HTTP.
			shouldTryWS = true
		}

		if shouldTryWS {
			statusCode, err := ra.forwardViaWS(ctx)
			if statusCode != -1 {
				return statusCode, err
			}
			if requiresUpstreamWSContinuation(ra.internalRequest) {
				balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
				return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation")
			}
			ra.metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryDowngrade)
			// statusCode == -1 means WS not available, fall through to HTTP
		}
	}

	if ra.heartbeat != nil {
		ctx = ra.heartbeat.ctx
	}
	status, err := ra.forwardViaHTTP(ctx)
	if cause := context.Cause(ctx); errors.Is(cause, errDownstreamWrite) {
		return status, cause
	}
	return status, err
}

// forwardViaWS attempts to forward via upstream WebSocket.
// Returns statusCode=-1 if WS is not available (caller should fall through to HTTP).
func (ra *relayAttempt) forwardViaWS(ctx context.Context) (int, error) {
	if ra.c == nil && effectiveResponsesWSMode(ra.channel) == responsesWSModePassthrough && !ra.internalRequest.IsOpenAIExactReplayRequest() {
		return ra.forwardViaWSPassthrough(ctx)
	}
	continuation := requiresUpstreamWSContinuation(ra.internalRequest)
	preferredConnID := ""
	if continuation {
		preferredConnID, _ = getWSResponseConn(currentPreviousResponseID(ra.internalRequest))
	}
	pc := TryUpstreamWSWithPreference(ctx, ra.channel, ra.channel.GetBaseUrl(), ra.usedKey.ChannelKey, ra.usedKey.ID, ra.clientRequestHeaders(), preferredConnID)
	if pc == nil {
		log.Debugf("upstream WS unavailable for channel %s (key=%d, continuation=%t)", ra.channel.Name, ra.usedKey.ID, continuation)
		return -1, nil // WS not available
	}

	log.Debugf("using upstream WebSocket for channel %s (key=%d)", ra.channel.Name, ra.usedKey.ID)
	log.Debugf("upstream WS selected (channel=%s, key=%d, continuation=%t, previous_response_id=%s)",
		ra.channel.Name, ra.usedKey.ID, continuation, currentPreviousResponseID(ra.internalRequest))

	// Build the Responses API request body
	responsesReq := openaiOutbound.ConvertToResponsesRequest(ra.internalRequest)
	reqBody, err := json.Marshal(responsesReq)
	if err != nil {
		wsUpstreamPool.Put(pc)
		return -1, nil // fall through to HTTP
	}
	if ra.channel != nil && ra.channel.PromptSuffix != nil {
		reqBody, _, err = helper.AppendPromptSuffixJSON(reqBody, ra.channel.Type, *ra.channel.PromptSuffix)
		if err != nil {
			wsUpstreamPool.Put(pc)
			return -1, nil
		}
	}
	ra.metrics.startTransportCount(reqBody, ra.internalRequest.Model)

	// Send response.create message
	if err := wsUpstreamPool.SendResponseCreate(ctx, pc, reqBody); err != nil {
		log.Warnf("upstream WS send failed for channel %s: %v", ra.channel.Name, err)
		log.Debugf("upstream WS send failed before stream start (channel=%s, key=%d, continuation=%t, err=%v)",
			ra.channel.Name, ra.usedKey.ID, continuation, err)
		wsUpstreamPool.RemoveConn(pc)
		if isUpstreamWSConnectionBroken(err) {
			log.Debugf("upstream WS send failure eligible for redial (channel=%s, key=%d, continuation=%t)",
				ra.channel.Name, ra.usedKey.ID, continuation)
			statusCode, redialErr, recovered := ra.retryViaFreshUpstreamWS(ctx, reqBody)
			if recovered || redialErr != nil {
				return statusCode, redialErr
			}
			if requiresUpstreamWSContinuation(ra.internalRequest) {
				balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
				return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation")
			}
		}
		wsUpstreamPool.RecordWSFailure(ra.channel.ID, ra.usedKey.ID)
		return -1, nil // fall through to HTTP
	}

	// Read events from WS and process through the transform pipeline
	ra.metrics.UsedWS = true
	ra.metrics.SetWSExecMode(dbmodel.RelayLogWSExecModeTransform)
	if ra.metrics.WSMode == nil {
		ra.metrics.SetWSMode(defaultWSModeForRequest(ra.internalRequest))
	}
	reader := &wsUpstreamReader{conn: pc.conn}
	err = ra.handleWSStreamResponseV2(ctx, reader)
	if err != nil {
		wsUpstreamPool.RemoveConn(pc)
		if errors.Is(err, errDownstreamWrite) {
			return 0, err
		}
		log.Debugf("upstream WS stream failed (channel=%s, key=%d, continuation=%t, written=%t, status=%d, err=%v)",
			ra.channel.Name, ra.usedKey.ID, continuation, ra.getStreamWriter().Written(), reader.FailureStatus(), err)
		var eventErr *wsUpstreamEventError
		if errors.As(err, &eventErr) {
			return ra.wsEventFailure(eventErr)
		}
		if requiresUpstreamWSContinuation(ra.internalRequest) && !ra.streamPayloadWritten.Load() && shouldReconnectUpstreamWSBeforeReplay(err) {
			log.Debugf("upstream WS stream failure eligible for reconnect before replay (channel=%s, key=%d, previous_response_id=%s)",
				ra.channel.Name, ra.usedKey.ID, currentPreviousResponseID(ra.internalRequest))
			statusCode, redialErr, recovered := ra.retryViaFreshUpstreamWS(ctx, reqBody)
			if recovered || redialErr != nil {
				return statusCode, redialErr
			}
		}
		if requiresUpstreamWSContinuation(ra.internalRequest) && isContinuationTransportFailure(err) {
			balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
			return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation")
		}
		if ra.requestContext().Err() == nil {
			wsUpstreamPool.RecordWSFailure(ra.channel.ID, ra.usedKey.ID)
		}
		return reader.FailureStatus(), err
	}

	wsUpstreamPool.Put(pc)
	wsUpstreamPool.RecordWSSuccess(ra.channel.ID, ra.usedKey.ID)
	ra.recordSuccessfulWSAffinity(pc)
	return 200, nil
}

func (ra *relayAttempt) retryViaFreshUpstreamWS(ctx context.Context, reqBody []byte) (int, error, bool) {
	log.Debugf("attempting fresh upstream WS redial (channel=%s, key=%d, previous_response_id=%s)",
		ra.channel.Name, ra.usedKey.ID, currentPreviousResponseID(ra.internalRequest))
	redialed := TryUpstreamWS(ctx, ra.channel, ra.channel.GetBaseUrl(), ra.usedKey.ChannelKey, ra.usedKey.ID, ra.clientRequestHeaders(), true)
	if redialed == nil {
		log.Debugf("fresh upstream WS redial unavailable (channel=%s, key=%d)", ra.channel.Name, ra.usedKey.ID)
		return 0, nil, false
	}

	retryErr := wsUpstreamPool.SendResponseCreate(ctx, redialed, reqBody)
	if retryErr != nil {
		log.Warnf("upstream WS redial send failed for channel %s: %v", ra.channel.Name, retryErr)
		log.Debugf("fresh upstream WS redial send failed (channel=%s, key=%d, err=%v)", ra.channel.Name, ra.usedKey.ID, retryErr)
		wsUpstreamPool.RemoveConn(redialed)
		wsUpstreamPool.RecordWSFailure(ra.channel.ID, ra.usedKey.ID)
		if requiresUpstreamWSContinuation(ra.internalRequest) {
			balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
			return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation"), true
		}
		return -1, nil, true
	}

	ra.metrics.UsedWS = true
	ra.metrics.SetWSExecMode(dbmodel.RelayLogWSExecModeTransform)
	if ra.metrics.WSMode == nil {
		ra.metrics.SetWSMode(defaultWSModeForRequest(ra.internalRequest))
	}
	ra.metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryReconnect)
	reader := &wsUpstreamReader{conn: redialed.conn}
	streamErr := ra.handleWSStreamResponseV2(ctx, reader)
	if streamErr != nil {
		wsUpstreamPool.RemoveConn(redialed)
		if errors.Is(streamErr, errDownstreamWrite) {
			return 0, streamErr, true
		}
		log.Debugf("fresh upstream WS redial stream failed (channel=%s, key=%d, status=%d, err=%v)",
			ra.channel.Name, ra.usedKey.ID, reader.FailureStatus(), streamErr)
		var eventErr *wsUpstreamEventError
		if errors.As(streamErr, &eventErr) {
			status, failure := ra.wsEventFailure(eventErr)
			return status, failure, true
		}
		if requiresUpstreamWSContinuation(ra.internalRequest) && isContinuationTransportFailure(streamErr) {
			balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
			return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation"), true
		}
		if ra.requestContext().Err() == nil {
			wsUpstreamPool.RecordWSFailure(ra.channel.ID, ra.usedKey.ID)
		}
		return reader.FailureStatus(), streamErr, true
	}
	log.Debugf("fresh upstream WS redial succeeded (channel=%s, key=%d, previous_response_id=%s)",
		ra.channel.Name, ra.usedKey.ID, currentPreviousResponseID(ra.internalRequest))
	wsUpstreamPool.Put(redialed)
	wsUpstreamPool.RecordWSSuccess(ra.channel.ID, ra.usedKey.ID)
	ra.recordSuccessfulWSAffinity(redialed)
	return http.StatusOK, nil, true
}

func isContinuationTransportFailure(err error) bool {
	// Check for empty stream error (both old message and new error type)
	if errors.Is(err, stream.ErrEmptyUpstreamStream) {
		return true
	}
	message := relayErrorMessage(err)
	return isUpstreamWSConnectionBroken(err) ||
		needsConversationRestart(message) ||
		strings.Contains(message, "ws stream ended before first event")
}

func (ra *relayAttempt) clientRequestHeaders() http.Header {
	if ra == nil || ra.c == nil || ra.c.Request == nil {
		return nil
	}
	return ra.c.Request.Header
}

func (ra *relayAttempt) handleWSStreamResponseV2(ctx context.Context, reader *wsUpstreamReader) error {
	return ra.runStream(stream.StreamConfig{
		Context:   ctx,
		Source:    withCacheRatio(stream.NewWSSource(reader), ra.channel, false),
		Transform: guardedStreamTransform(ra.transformStreamData, false),
		OnEnd:     ra.endProtocolStream,
	})
}

// Exact replay and native continuation have their own request representation.
// All HTTP requests share overrides, headers, transport and error handling.
func (ra *relayAttempt) forwardViaHTTP(ctx context.Context) (int, error) {
	req := ra.internalRequest
	adapter, canPass := ra.outAdapter.(model.PassthroughCapable)
	passthrough := canPass && len(ra.rawBody) > 0 && adapter.CanPassthrough(req.RawAPIFormat)
	if req.RawAPIFormat == model.APIFormatOpenAIResponse &&
		(ra.c == nil || req.IsOpenAIExactReplayRequest() || requiresUpstreamWSContinuation(req)) {
		passthrough = false
	}

	var request *http.Request
	var err error
	if passthrough {
		request, err = adapter.TransformRequestRaw(ctx, ra.rawBody, req.Model, ra.channel.GetBaseUrl(), ra.usedKey.ChannelKey, req.Query)
	} else {
		request, err = ra.outAdapter.TransformRequest(ctx, req, ra.channel.GetBaseUrl(), ra.usedKey.ChannelKey)
	}
	if err != nil {
		log.Warnf("failed to create request: %v", err)
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	if err := ra.applyParamOverride(request); err != nil {
		return 0, err
	}
	ra.copyHeaders(request)
	if ra.channel.Type == outbound.OutboundTypeOpenAIResponse {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := ra.sendRequest(request)
	if err != nil {
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer response.Body.Close()
	streaming := req.Stream != nil && *req.Stream
	if streaming {
		helper.DecodeSSEGzip(response)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		ra.retryAfter = parseRetryAfter(response.Header.Get("Retry-After"))
		body, err := io.ReadAll(response.Body)
		if err != nil {
			return response.StatusCode, fmt.Errorf("failed to read response body: %w", err)
		}
		message := string(body)
		statusCode := normalizeUpstreamStatusCode(response.StatusCode, message)
		log.Warnf("upstream error from channel %s: status=%d, body=%s", ra.channel.Name, response.StatusCode, message)
		return statusCode, fmt.Errorf("upstream error: %d: %s", response.StatusCode, message)
	}

	switch {
	case passthrough && streaming:
		err = ra.handleStreamResponsePassthroughV2(ctx, response, adapter.PassthroughConfig())
	case passthrough:
		err = ra.handleResponsePassthrough(ctx, response, adapter.PassthroughConfig())
	case streaming:
		err = ra.handleStreamResponseV2(ctx, response)
	default:
		err = ra.handleResponse(ctx, response)
	}
	if err != nil {
		// A hollow or malformed success response must be eligible for failover.
		return 0, err
	}
	return response.StatusCode, nil
}

// Both non-streaming paths validate the upstream body before committing an
// HTTP success. In particular, an empty 200 must leave failover possible.
func (ra *relayAttempt) decodeHTTPResponse(ctx context.Context, response *http.Response) ([]byte, *model.InternalLLMResponse, error) {
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if err := upstreamPayloadError(body, ""); err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil, ErrEmptyUpstreamResponse
	}
	body = newCacheRatioOverride(ra.channel).rewriteJSON(body)
	buffered := *response
	buffered.Body = shared.BufferedBody(body)
	internal, err := ra.outAdapter.TransformResponse(ctx, &buffered)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to validate upstream response: %w", err)
	}
	if internal != nil && internal.Error != nil {
		return nil, nil, newUpstreamResponseError(internal.Error.Detail, internal.Error.StatusCode)
	}
	if isEmptyUpstreamResponse(internal) {
		return nil, nil, ErrEmptyUpstreamResponse
	}
	return body, internal, nil
}

func (ra *relayAttempt) handleResponse(ctx context.Context, response *http.Response) error {
	body, internal, err := ra.decodeHTTPResponse(ctx, response)
	if err != nil {
		return err
	}
	ra.observeResponseModel(body)
	encoded, err := ra.inAdapter.TransformResponse(ctx, internal)
	if err != nil {
		return fmt.Errorf("failed to transform inbound response: %w", err)
	}
	ra.c.Data(http.StatusOK, "application/json", mapResponseModelJSON(encoded, ra.requestModel, nil))
	return nil
}

func (ra *relayAttempt) handleResponsePassthrough(ctx context.Context, response *http.Response, cfg model.PassthroughConfig) error {
	body, internal, err := ra.decodeHTTPResponse(ctx, response)
	if err != nil {
		return err
	}
	contentType := response.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	ra.c.Data(http.StatusOK, contentType, mapResponseModelJSON(body, ra.requestModel, ra.observeResponseModelName))
	if observer, ok := ra.inAdapter.(model.InboundPassthroughObserver); ok {
		err = observer.ObserveResponse(internal)
	} else {
		_, err = ra.inAdapter.TransformResponse(ctx, internal)
	}
	if err != nil {
		log.Debugf("could not collect passthrough response: %v", err)
	}
	if cfg.CollectMetrics {
		ra.collectResponse()
	}
	return nil
}

func defaultWSModeForRequest(req *model.InternalLLMRequest) dbmodel.RelayLogWSMode {
	if requiresUpstreamWSContinuation(req) {
		return dbmodel.RelayLogWSModeContinuation
	}
	return dbmodel.RelayLogWSModeFresh
}

func readOutboundRequestBody(req *http.Request) ([]byte, error) {
	if req == nil || req.Body == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		bodyReader, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		defer bodyReader.Close()
		return shared.ReadBody(bodyReader)
	}
	body, err := shared.ReadBody(req.Body)
	if err != nil {
		return nil, err
	}
	shared.SetRequestBody(req, body)
	return body, nil
}

// getStreamWriter returns the appropriate stream writer for the current request.
func (ra *relayAttempt) getStreamWriter() StreamWriter {
	if ra.streamWriter != nil {
		return ra.streamWriter
	}
	return ra.c.Writer
}

// applyParamOverride merges channel-level JSON request overrides and records the final upstream payload.
func (ra *relayAttempt) applyParamOverride(outboundRequest *http.Request) error {
	if err := helper.ApplyParamOverride(outboundRequest, ra.channel.ParamOverride); err != nil {
		return err
	}
	if ra.channel != nil && ra.channel.PromptSuffix != nil {
		if err := helper.ApplyPromptSuffix(outboundRequest, ra.channel.Type, *ra.channel.PromptSuffix); err != nil {
			return err
		}
	}
	if requestBody, readErr := readOutboundRequestBody(outboundRequest); readErr == nil {
		ra.metrics.startTransportCount(requestBody, ra.internalRequest.Model)
	}
	return nil
}

// copyHeaders 复制请求头，过滤 hop-by-hop 头
func (ra *relayAttempt) copyHeaders(outboundRequest *http.Request) {
	if ra.c != nil {
		for key, values := range ra.c.Request.Header {
			lowerKey := strings.ToLower(key)
			if hopByHopHeaders[lowerKey] {
				continue
			}
			// anthropic-beta 需要与出站默认值合并去重，避免覆盖掉
			// 透传路径预置的 prompt-caching / extended-cache-ttl 基线。
			if lowerKey == "anthropic-beta" {
				existing := outboundRequest.Header.Get(key)
				for _, value := range values {
					existing = mergeBetaHeader(existing, value)
				}
				if existing != "" {
					outboundRequest.Header.Set(key, existing)
				}
				continue
			}
			for _, value := range values {
				outboundRequest.Header.Set(key, value)
			}
		}
	}
	if outboundRequest.Header.Get("User-Agent") == "" {
		outboundRequest.Header.Set("User-Agent", "")
	}
	// An SDK's generic JSON Accept header must not override stream mode.
	// Explicit channel headers still take precedence.
	if req := ra.internalRequest; req != nil && req.Stream != nil && *req.Stream {
		helper.SetSSERequestHeaders(outboundRequest.Header)
	}
	if len(ra.channel.CustomHeader) > 0 {
		for _, header := range ra.channel.CustomHeader {
			outboundRequest.Header.Set(header.HeaderKey, header.HeaderValue)
		}
	}
}

// mergeBetaHeader 合并两个逗号分隔的 anthropic-beta 字段值，去重并保留先后顺序。
func mergeBetaHeader(existing, incoming string) string {
	seen := make(map[string]struct{}, 8)
	merged := make([]string, 0, 8)
	for _, source := range []string{existing, incoming} {
		for _, entry := range strings.Split(source, ",") {
			normalized := strings.TrimSpace(entry)
			if normalized == "" {
				continue
			}
			if _, ok := seen[normalized]; ok {
				continue
			}
			seen[normalized] = struct{}{}
			merged = append(merged, normalized)
		}
	}
	return strings.Join(merged, ",")
}

// sendRequest 发送 HTTP 请求
func (ra *relayAttempt) sendRequest(req *http.Request) (*http.Response, error) {
	httpClient, err := helper.ChannelHTTPClientWithContext(req.Context(), ra.channel)
	if err != nil {
		log.Warnf("failed to get http client: %v", err)
		return nil, err
	}

	req = ra.attachFirstTokenBudget(req)
	req = ra.attachRequestTimeout(req)

	response, err := httpClient.Do(req)
	if err != nil {
		if timeoutErr := ra.firstTokenTimeoutIfNeeded(req.Context(), err); timeoutErr != nil {
			ra.closeFirstTokenBudget()
			return nil, timeoutErr
		}
		if isClientCancellation(ra.requestContext(), err) {
			log.Infof("request canceled before upstream response: %v", err)
		} else {
			log.Warnf("failed to send request: %v", err)
		}
		ra.closeFirstTokenBudget()
		return nil, err
	}

	if response != nil && response.Body != nil && ra.firstTokenBudget != nil {
		response.Body = &closeWithFuncReadCloser{
			ReadCloser: response.Body,
			onClose:    ra.closeFirstTokenBudget,
		}
	}

	return response, nil
}
