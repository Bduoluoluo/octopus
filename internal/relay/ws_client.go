package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	"github.com/xuanli27/octopus/internal/utils/log"
)

const (
	wsClientMaxAge    = 60 * time.Minute
	wsClientReadLimit = 16 * 1024 * 1024 // 16MB per message
)

type wsRelayResult struct {
	Success           bool
	ResponseID        string
	ResetConversation bool
	Written           bool
	Canceled          bool
	Err               error
	PublicError       *wsPublicError
}

// HandleWSResponse handles WebSocket upgrade for /v1/responses.
func HandleWSResponse(c *gin.Context) {
	conn, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Allow cross-origin
	})
	if err != nil {
		log.Warnf("websocket upgrade failed: %v", err)
		return
	}
	defer conn.CloseNow()

	conn.SetReadLimit(wsClientReadLimit)

	ctx, cancel := context.WithTimeout(c.Request.Context(), wsClientMaxAge)
	defer cancel()

	apiKeyID := c.GetInt("api_key_id")
	supportedModels := c.GetString("supported_models")
	modelListMode := c.GetString("model_list_mode")

	log.Debugf("ws client connected (apikey=%d)", apiKeyID)

	history := make(wsConversationHistory)
	var conversationState *wsConversationState
	var body relayBody
	defer body.release()

	// Message loop
	for {
		select {
		case <-ctx.Done():
			writeWSError(ctx, conn, 400, "websocket_connection_limit_reached",
				"Responses websocket connection limit reached (60 minutes). Create a new websocket connection to continue.")
			conn.Close(websocket.StatusNormalClosure, "connection limit reached")
			return
		default:
		}

		// Release the previous turn before waiting for another message.
		body.release()
		msgType, reader, err := conn.Reader(ctx)
		if err != nil {
			closeStatus := websocket.CloseStatus(err)
			if closeStatus == websocket.StatusNormalClosure || closeStatus == websocket.StatusGoingAway {
				log.Debugf("ws client disconnected normally (apikey=%d)", apiKeyID)
			} else {
				log.Warnf("ws client read error (apikey=%d): %v", apiKeyID, err)
			}
			return
		}

		if msgType != websocket.MessageText {
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return
			}
			continue
		}
		data, err := body.read(reader, -1)
		if err != nil {
			body.release()
			switch err {
			case errBodyTooLarge:
				writeWSError(ctx, conn, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			case errBodyBudgetBusy:
				writeWSError(ctx, conn, http.StatusServiceUnavailable, "server_busy", err.Error())
			default:
				return
			}
			// Read the remaining frame before accepting a retry on this socket.
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return
			}
			continue
		}

		var reqBody map[string]json.RawMessage
		if err := json.Unmarshal(data, &reqBody); err != nil {
			writeWSError(ctx, conn, 400, "invalid_request", "Failed to parse message")
			continue
		}
		var eventType string
		if raw, ok := reqBody["type"]; ok && json.Unmarshal(raw, &eventType) != nil {
			writeWSError(ctx, conn, 400, "invalid_request", "Failed to parse message")
			continue
		}
		if eventType != "response.create" {
			writeWSError(ctx, conn, 400, "invalid_request",
				fmt.Sprintf("Unknown message type: %s", eventType))
			continue
		}

		conversationState = processWSResponseCreate(ctx, conn, reqBody, apiKeyID, supportedModels, modelListMode, history, conversationState)
	}
}

func processWSResponseCreate(
	ctx context.Context,
	conn *websocket.Conn,
	reqBody map[string]json.RawMessage,
	apiKeyID int,
	supportedModels string,
	modelListMode string,
	history wsConversationHistory,
	conversationState *wsConversationState,
) *wsConversationState {
	// Remove WS-only fields
	delete(reqBody, "type")
	requestModel := strings.TrimSpace(extractWSRequestModel(reqBody))
	restored, err := restoreCompactFields(reqBody, apiKeyID, requestModel)
	if err != nil {
		writeWSError(ctx, conn, 400, "invalid_request", err.Error())
		return conversationState
	}
	if restored {
		delete(history, requestModel)
		conversationState = nil
	}
	allowStoredRestore := !restored && wsRequestExplicitlyRequestsContinuation(reqBody)
	requestedPreviousResponseID := ""
	if raw, ok := reqBody["previous_response_id"]; ok && len(raw) > 0 {
		_ = json.Unmarshal(raw, &requestedPreviousResponseID)
		requestedPreviousResponseID = strings.TrimSpace(requestedPreviousResponseID)
	}
	hadLocalState := conversationState != nil
	conversationState = history.resolve(requestModel, conversationState, allowStoredRestore)
	hasResolvedState := conversationState != nil
	resolvedLastResponseID := ""
	if conversationState != nil {
		resolvedLastResponseID = strings.TrimSpace(conversationState.LastResponseID)
	}
	log.Debugf("ws response.create state resolved (apikey=%d, request_model=%s, requested_prev=%s, explicit_continuation=%t, had_local_state=%t, resolved_state=%t, resolved_last_response_id=%s)",
		apiKeyID, requestModel, requestedPreviousResponseID, allowStoredRestore, hadLocalState, hasResolvedState, resolvedLastResponseID)
	rewriteWSPreviousResponseID(reqBody, conversationState)
	preferredSticky := wsConversationStateToSticky(conversationState)
	if preferredSticky == nil && requestedPreviousResponseID != "" {
		if group, err := op.GroupGetEnabledMap(requestModel, ctx); err == nil {
			scope := wsAffinityScope{APIKeyID: apiKeyID, GroupID: group.ID, RequestModel: requestModel, ResponseID: requestedPreviousResponseID}
			if entry, ok := getWSAffinityStore().Get(ctx, scope); ok {
				preferredSticky = &balancer.SessionEntry{ChannelID: entry.ChannelID, ChannelKeyID: entry.ChannelKeyID, Timestamp: time.Now()}
				log.Debugf("ws response affinity hit (apikey=%d, group=%d, request_model=%s, previous_response_id=%s, channel=%d, key=%d)",
					apiKeyID, group.ID, requestModel, requestedPreviousResponseID, entry.ChannelID, entry.ChannelKeyID)
			}
		}
	}

	// Current Codex waits for an explicit prewarm completion. Keep older
	// generate:false probes silent and never create a synthetic replay ID.
	if genRaw, ok := reqBody["generate"]; ok {
		var generate bool
		if json.Unmarshal(genRaw, &generate) == nil && !generate {
			if err := bestEffortWarmupUpstreamWS(ctx, apiKeyID, supportedModels, modelListMode, reqBody); err != nil {
				log.Warnf("ws warmup failed (apikey=%d): %v", apiKeyID, err)
			} else {
				log.Debugf("ws warmup ready (apikey=%d)", apiKeyID)
			}
			if isCodexPrewarm(reqBody["client_metadata"]) {
				event := json.RawMessage(`{"type":"response.completed","sequence_number":0,"response":{"id":"","object":"response","status":"completed","output":[]}}`)
				if err := writeWSEvent(ctx, conn, event); err != nil {
					log.Warnf("ws prewarm completion: %v", err)
				}
			}
			return conversationState
		}
		delete(reqBody, "generate")
	}

	// Force stream mode
	reqBody["stream"] = json.RawMessage("true")

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		writeWSError(ctx, conn, 500, "server_error", "Failed to build request")
		return conversationState
	}

	// Parse request
	inAdapter := inbound.Get(inbound.InboundTypeOpenAIResponse)
	originalRequest, err := inAdapter.TransformRequest(ctx, bodyBytes)
	if err != nil {
		writeWSError(ctx, conn, 400, "invalid_request", err.Error())
		return conversationState
	}
	continuationRequested := !restored && (allowStoredRestore || requestContainsToolOutputs(originalRequest))
	if !continuationRequested {
		delete(history, requestModel)
		conversationState = nil
		preferredSticky = nil
	}
	var executionRequest *transformerModel.InternalLLMRequest
	if conversationState != nil && continuationRequested {
		if isCompactV2(originalRequest) && conversationState.MatchesPreviousResponseID(originalRequest.OpenAIPreviousResponseID()) {
			executionRequest = conversationState.BuildReplayRequest(originalRequest)
		} else if conversationState.ShouldUseNativeContinuation(originalRequest) {
			log.Debugf("ws relay using native continuation (apikey=%d, request_model=%s, previous_response_id=%s)", apiKeyID, requestModel, currentPreviousResponseID(originalRequest))
		} else if conversationState.ShouldUseLocalReplay(originalRequest) {
			executionRequest = conversationState.BuildReplayRequest(originalRequest)
		}
	}

	if executionRequest == nil {
		executionRequest = cloneInternalRequest(originalRequest)
	}

	// Check supported models (allow/deny list, issue #102)
	if !apiKeyAllowsModel(supportedModels, modelListMode, executionRequest.Model) {
		writeWSError(ctx, conn, 400, "invalid_request", "model not supported")
		return conversationState
	}

	requestModel = executionRequest.Model
	req, group, err := newWSRelayRequest(ctx, conn, inAdapter, apiKeyID, requestModel, executionRequest, originalRequest, preferredSticky, bodyBytes)
	if err != nil {
		status := 404
		code := "model_not_found"
		if err.Error() == "no available channel" {
			status = 503
			code = "no_available_channel"
		}
		writeWSError(ctx, conn, status, code, err.Error())
		return conversationState
	}

	autoRestart := conversationState != nil && continuationRequested && conversationState.CanAutoRestart(originalRequest)
	failedPreviousResponseID := currentPreviousResponseID(originalRequest)
	log.Debugf("ws relay prepared (apikey=%d, request_model=%s, previous_response_id=%s, auto_replay=%t, preferred_channel=%d, preferred_key=%d)",
		apiKeyID, requestModel, failedPreviousResponseID, autoRestart,
		func() int {
			if preferredSticky == nil {
				return 0
			}
			return preferredSticky.ChannelID
		}(),
		func() int {
			if preferredSticky == nil {
				return 0
			}
			return preferredSticky.ChannelKeyID
		}())
	result := runWSRelay(ctx, req, group)
	if result.ResetConversation && autoRestart && !req.streamWriter.Written() {
		log.Debugf("ws relay switching to replay (apikey=%d, request_model=%s, failed_previous_response_id=%s, reset_conversation=%t)",
			apiKeyID, requestModel, failedPreviousResponseID, result.ResetConversation)
		balancer.DeleteSticky(apiKeyID, requestModel)
		replayedRequest := conversationState.BuildReplayRequest(originalRequest)
		replayReq, replayGroup, replayErr := newWSRelayRequest(ctx, conn, inAdapter, apiKeyID, requestModel, replayedRequest, originalRequest, preferredSticky, bodyBytes)
		if replayErr == nil {
			replayReq.metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryReplay)
			req = replayReq
			group = replayGroup
			result = runWSRelay(ctx, req, group)
		}
	}

	result = finalizeWSRelay(ctx, conn, req, result)
	if result.Success && req.compactV2 {
		delete(history, requestModel)
		return nil
	}
	if result.Success {
		if conversationState == nil {
			conversationState = &wsConversationState{}
		}
		if channelID, keyID := finalChannelKey(req.iter.Attempts()); channelID > 0 {
			conversationState.ChannelID = channelID
			conversationState.ChannelKeyID = keyID
		}
		if req.metrics.WSMode != nil && *req.metrics.WSMode == dbmodel.RelayLogWSModeReplay {
			conversationState.RememberReplayAlias(failedPreviousResponseID)
			conversationState.MarkReplayRecovered(originalRequest)
		} else {
			conversationState.MarkNativeContinuationReady()
		}
		conversationState.ApplySuccessfulTurn(originalRequest, req.metrics.InternalResponse)
		history.save(requestModel, conversationState, wsConversationStateTTL(group.SessionKeepTime))
		log.Debugf("ws relay success state stored (apikey=%d, request_model=%s, ws_mode=%v, ws_recovery=%v, last_response_id=%s, channel=%d, key=%d)",
			apiKeyID, requestModel, req.metrics.WSMode, req.metrics.WSRecovery,
			strings.TrimSpace(conversationState.LastResponseID), conversationState.ChannelID, conversationState.ChannelKeyID)
		return conversationState
	}
	if result.ResetConversation {
		log.Debugf("ws relay clearing conversation state (apikey=%d, request_model=%s, err=%v)", apiKeyID, requestModel, result.Err)
		delete(history, requestModel)
		return nil
	}

	return conversationState
}

func isCodexPrewarm(data json.RawMessage) bool {
	var metadata struct {
		Turn string `json:"x-codex-turn-metadata"`
	}
	var turn struct {
		Kind string `json:"request_kind"`
	}
	return json.Unmarshal(data, &metadata) == nil && json.Unmarshal([]byte(metadata.Turn), &turn) == nil && turn.Kind == "prewarm"
}

func bestEffortWarmupUpstreamWS(
	ctx context.Context,
	apiKeyID int,
	supportedModels string,
	modelListMode string,
	reqBody map[string]json.RawMessage,
) error {
	requestModel := strings.TrimSpace(extractWSRequestModel(reqBody))
	if requestModel == "" {
		return fmt.Errorf("warmup request missing model")
	}

	if !apiKeyAllowsModel(supportedModels, modelListMode, requestModel) {
		return fmt.Errorf("model not supported")
	}

	group, err := op.GroupGetEnabledMap(requestModel, ctx)
	if err != nil {
		return fmt.Errorf("model not found")
	}

	iter := balancer.NewIterator(group, apiKeyID, requestModel)
	if iter.Len() == 0 {
		return fmt.Errorf("no available channel")
	}

	var lastErr error
	for iter.Next() {
		item := iter.Item()

		channel, err := op.ChannelGet(item.ChannelID, ctx)
		if err != nil {
			lastErr = err
			continue
		}
		if !channel.Enabled || channel.Type != outbound.OutboundTypeOpenAIResponse {
			continue
		}

		for usedKey := range iter.ChannelKeys(channel) {
			if err := warmupUpstreamWSConnection(ctx, channel, usedKey); err != nil {
				lastErr = err
				continue
			}

			balancer.SetSticky(apiKeyID, requestModel, channel.ID, usedKey.ID)
			return nil
		}
	}

	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("no ws-capable channel available for warmup")
}

func extractWSRequestModel(reqBody map[string]json.RawMessage) string {
	if len(reqBody) == 0 {
		return ""
	}
	modelRaw, ok := reqBody["model"]
	if !ok {
		return ""
	}
	var requestModel string
	if err := json.Unmarshal(modelRaw, &requestModel); err != nil {
		return ""
	}
	return requestModel
}

func warmupUpstreamWSConnection(ctx context.Context, channel *dbmodel.Channel, usedKey dbmodel.ChannelKey) error {
	warmupCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	pc := TryUpstreamWS(warmupCtx, channel, channel.GetBaseUrl(), usedKey.ChannelKey, usedKey.ID, nil)
	if pc == nil {
		return fmt.Errorf("upstream ws unavailable")
	}

	wsUpstreamPool.Put(pc)
	return nil
}

func newWSRelayRequest(
	ctx context.Context,
	conn *websocket.Conn,
	inAdapter transformerModel.Inbound,
	apiKeyID int,
	requestModel string,
	executionRequest *transformerModel.InternalLLMRequest,
	metricsRequest *transformerModel.InternalLLMRequest,
	preferredSticky *balancer.SessionEntry,
	rawBody []byte,
) (*relayRequest, *dbmodel.Group, error) {
	if executionRequest == nil {
		return nil, nil, fmt.Errorf("missing replay request")
	}
	group, err := op.GroupGetEnabledMap(requestModel, ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("model not found")
	}

	iter := balancer.NewIteratorWithPreference(group, apiKeyID, requestModel, preferredSticky)
	if iter.Len() == 0 {
		return nil, nil, fmt.Errorf("no available channel")
	}

	return &relayRequest{
		c:               nil,
		ctx:             ctx,
		inAdapter:       inAdapter,
		internalRequest: executionRequest,
		rawBody:         rawBody,
		metrics:         NewRelayMetrics(apiKeyID, requestModel, rawBody, metricsRequest),
		apiKeyID:        apiKeyID,
		requestModel:    requestModel,
		groupID:         group.ID,
		groupSessionTTL: group.SessionKeepTime,
		iter:            iter,
		streamWriter:    NewWSStreamWriter(ctx, conn),
		compactV2:       isCompactV2(executionRequest),
	}, &group, nil
}

func runWSRelay(ctx context.Context, req *relayRequest, group *dbmodel.Group) wsRelayResult {
	if req.compactV2 {
		req.metrics.startCompact(true, "websocket", nil)
	}
	// A compaction may rebuild history intentionally. It is a full generation,
	// so the short recovery budget applies only to ordinary replay.
	replayExact := req != nil && !req.compactV2 && req.internalRequest != nil && req.internalRequest.IsOpenAIExactReplayRequest()
	relayCtx := ctx
	if replayExact {
		budget := 15 * time.Second
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > 0 && remaining < budget {
				budget = remaining
			}
		}
		var cancel context.CancelFunc
		relayCtx, cancel = context.WithTimeoutCause(ctx, budget, errLocalRelayBudgetExceeded)
		defer cancel()
		req.ctx = relayCtx
		req.metrics.SetWSMode(dbmodel.RelayLogWSModeReplay)
	}

	maxRounds := retryRounds(group)

	var lastErr error
	var lastResult attemptResult
	maxChannelAttempts := req.iter.Len()
	if replayExact && maxChannelAttempts > 3 {
		maxChannelAttempts = 3
	}

	for round := 0; round < maxRounds; round++ {
		if round > 0 && !req.iter.StartRetryRound() {
			break
		}
		for req.iter.Next() {
			if req.iter.Index() >= maxChannelAttempts {
				break
			}
			select {
			case <-relayCtx.Done():
				if isLocalRelayBudgetExceeded(relayCtx, contextError(relayCtx)) {
					publicErr := wsPublicError{
						Status:  http.StatusGatewayTimeout,
						Code:    "replay_recovery_timeout",
						Message: "exact replay 恢复超过本地 15 秒预算，请重试",
					}
					return wsRelayResult{Err: contextError(relayCtx), PublicError: &publicErr}
				}
				return wsRelayResult{Canceled: true, Err: relayCtx.Err()}
			default:
			}

			item := req.iter.Item()
			channel, err := op.ChannelGet(item.ChannelID, ctx)
			if err != nil {
				req.iter.Skip(item.ChannelID, 0, fmt.Sprintf("channel_%d", item.ChannelID), fmt.Sprintf("channel not found: %v", err))
				lastErr = err
				continue
			}
			if !channel.Enabled {
				req.iter.Skip(channel.ID, 0, channel.Name, "channel disabled")
				continue
			}

			if req.compactV2 && !supportsResponsesCompact(channel.Type) {
				req.iter.Skip(channel.ID, 0, channel.Name, "remote compaction requires Responses")
				continue
			}
			if !outbound.IsSupported(channel.Type) {
				req.iter.Skip(channel.ID, 0, channel.Name, fmt.Sprintf("unsupported channel type: %d", channel.Type))
				continue
			}

			if !outbound.IsChatChannelType(channel.Type) {
				req.iter.Skip(channel.ID, 0, channel.Name, "channel type not compatible with chat request")
				continue
			}

			req.internalRequest.Model = item.ModelName

			log.Debugf("ws request model %s, forwarding to channel: %s model: %s (attempt %d/%d)",
				req.requestModel, channel.Name, item.ModelName, req.iter.Index()+1, req.iter.Len())

			usedKey, result := req.attemptChannel(channel, group, round+1 < maxRounds)
			if usedKey.ChannelKey == "" {
				continue
			}

			if result.Success {
				var respID string
				if req.metrics.InternalResponse != nil {
					respID = req.metrics.InternalResponse.ID
				}
				return wsRelayResult{Success: true, ResponseID: respID}
			}
			if result.ResetConversation {
				if publicErr, ok := classifyWSPublicError(result.Err, result.StatusCode); ok {
					return wsRelayResult{ResetConversation: publicErr.ResetConversation, Err: result.Err, PublicError: &publicErr}
				}
				return wsRelayResult{ResetConversation: true, Err: result.Err}
			}
			if result.Abort || result.Canceled || result.Written {
				return wsRelayResult{Written: result.Written, Canceled: result.Canceled, Err: result.Err}
			}
			lastErr = result.Err
			lastResult = result
		}
	}

	if publicErr, ok := classifyWSPublicError(lastErr, lastResult.StatusCode); ok {
		return wsRelayResult{ResetConversation: publicErr.ResetConversation, Err: lastErr, PublicError: &publicErr}
	}
	return wsRelayResult{Err: lastErr}
}

func finalizeWSRelay(ctx context.Context, conn *websocket.Conn, req *relayRequest, result wsRelayResult) wsRelayResult {
	if result.Success {
		req.metrics.SaveWithChannelStats(ctx, true, nil, req.iter.Attempts(), false)
		return result
	}

	req.metrics.SaveWithChannelStats(ctx, false, result.Err, req.iter.Attempts(), false)
	if result.Canceled || result.Written || errors.Is(result.Err, errDownstreamWrite) {
		return result
	}
	var upstreamErr *wsUpstreamEventError
	if !result.ResetConversation && errors.As(result.Err, &upstreamErr) && len(upstreamErr.frame) > 0 {
		if err := writeWSPassthroughDownstream(ctx, req.streamWriter, upstreamErr.frame); err != nil {
			log.Debugf("failed to forward final WebSocket error: %v", err)
		} else {
			result.Written = true
		}
		return result
	}
	if result.PublicError != nil {
		if result.PublicError.ResetConversation {
			balancer.DeleteSticky(req.apiKeyID, req.requestModel)
		}
		writeWSError(ctx, conn, result.PublicError.Status, result.PublicError.Code, result.PublicError.Message)
		return result
	}
	writeWSError(ctx, conn, 502, "all_channels_failed", "All channels failed")
	return result
}

func rewriteWSPreviousResponseID(reqBody map[string]json.RawMessage, state *wsConversationState) {
	if state == nil || len(reqBody) == 0 {
		return
	}
	raw, ok := reqBody["previous_response_id"]
	if !ok || len(raw) == 0 {
		return
	}
	var previousResponseID string
	if err := json.Unmarshal(raw, &previousResponseID); err != nil {
		return
	}
	if !state.ShouldRewritePreviousResponseID(previousResponseID) {
		return
	}
	reqBody["previous_response_id"] = json.RawMessage(fmt.Sprintf("%q", state.LastResponseID))
}

func currentPreviousResponseID(req *transformerModel.InternalLLMRequest) string {
	return req.OpenAIPreviousResponseID()
}

func wsRequestExplicitlyRequestsContinuation(reqBody map[string]json.RawMessage) bool {
	if len(reqBody) == 0 {
		return false
	}
	if raw, ok := reqBody["previous_response_id"]; ok && len(raw) > 0 {
		var previousResponseID string
		if err := json.Unmarshal(raw, &previousResponseID); err == nil && strings.TrimSpace(previousResponseID) != "" {
			return true
		}
	}
	if raw, ok := reqBody["conversation"]; ok && len(raw) > 0 && string(raw) != "null" {
		return true
	}
	return false
}

func writeWSError(ctx context.Context, conn *websocket.Conn, status int, code, message string) {
	errEvent := map[string]interface{}{
		"type":   "error",
		"status": status,
		"error": map[string]interface{}{
			"type":    "invalid_request_error",
			"code":    code,
			"message": message,
		},
	}
	if err := writeWSEvent(ctx, conn, errEvent); err != nil {
		log.Debugf("ws error event write failed: %v", err)
	}
}

func finalChannelKey(attempts []dbmodel.ChannelAttempt) (int, int) {
	var lastChannelID int
	var lastChannelKeyID int
	for i := len(attempts) - 1; i >= 0; i-- {
		attempt := attempts[i]
		if attempt.Status == dbmodel.AttemptSuccess {
			return attempt.ChannelID, attempt.ChannelKeyID
		}
		if attempt.Status == dbmodel.AttemptFailed && lastChannelID == 0 {
			lastChannelID = attempt.ChannelID
			lastChannelKeyID = attempt.ChannelKeyID
		}
	}
	return lastChannelID, lastChannelKeyID
}
