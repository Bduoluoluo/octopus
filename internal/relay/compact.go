package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/helper"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/outlierwindow"
	"github.com/xuanli27/octopus/internal/protocol/shared"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/server/resp"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	openaiOutbound "github.com/xuanli27/octopus/internal/transformer/outbound/openai"
	"github.com/xuanli27/octopus/internal/utils/log"
)

type responsesCompactRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input,omitempty"`
	PreviousResponseID *string         `json:"previous_response_id,omitempty"`
}

type responsesCompactResponse struct {
	Model       string                         `json:"model"`
	ServiceTier string                         `json:"service_tier,omitempty"`
	ID          string                         `json:"id"`
	Object      string                         `json:"object"`
	CreatedAt   int64                          `json:"created_at"`
	Output      []json.RawMessage              `json:"output"`
	Usage       *openaiOutbound.ResponsesUsage `json:"usage,omitempty"`
}

// HandleResponsesCompact proxies OpenAI-compatible /responses/compact requests upstream.
func HandleResponsesCompact(c *gin.Context) {
	var reservation relayBody
	defer reservation.release()
	body, err := reservation.readHTTP(c)
	if err != nil {
		return
	}

	var compactReq responsesCompactRequest
	if err := json.Unmarshal(body, &compactReq); err != nil {
		resp.Error(c, http.StatusBadRequest, fmt.Sprintf("failed to decode responses compact request: %v", err))
		return
	}
	if strings.TrimSpace(compactReq.Model) == "" {
		resp.Error(c, http.StatusBadRequest, "model is required")
		return
	}
	if len(compactReq.Input) == 0 && compactReq.PreviousResponseID == nil {
		resp.Error(c, http.StatusBadRequest, "either input or previous_response_id is required")
		return
	}

	if !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), compactReq.Model) {
		resp.ErrorWithCode(c, http.StatusBadRequest, CodeRelayModelNotSupported, "model not supported")
		return
	}

	requestModel := compactReq.Model
	apiKeyID := c.GetInt("api_key_id")
	body, err = restoreCompactInput(body, apiKeyID, requestModel)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}

	group, err := op.GroupGetEnabledMap(requestModel, c.Request.Context())
	if err != nil {
		resp.ErrorWithCode(c, http.StatusNotFound, CodeRelayModelNotFound, "model not found")
		return
	}

	iter := balancer.NewIterator(group, apiKeyID, requestModel)
	if iter.Len() == 0 {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available channel")
		return
	}

	metricsReq := &transformerModel.InternalLLMRequest{Model: requestModel, RawRequest: body}
	metrics := NewRelayMetrics(apiKeyID, requestModel, body, metricsReq)
	metrics.SetClientIP(c.ClientIP())

	var lastErr error
	var lastStatusCode int
	var lastRetryAfter time.Duration

	maxRounds := retryRounds(&group)

	for round := 0; round < maxRounds; round++ {
		if round > 0 && !iter.StartRetryRound() {
			break
		}
		for iter.Next() {
			select {
			case <-c.Request.Context().Done():
				log.Infof("compact request context canceled, stopping retry")
				metrics.SaveWithChannelStats(c.Request.Context(), false, c.Request.Context().Err(), iter.Attempts(), false)
				return
			default:
			}

			item := iter.Item()
			channel, err := op.ChannelGet(item.ChannelID, c.Request.Context())
			if err != nil {
				iter.Skip(item.ChannelID, 0, fmt.Sprintf("channel_%d", item.ChannelID), fmt.Sprintf("channel not found: %v", err))
				lastErr = err
				continue
			}
			if !channel.Enabled {
				iter.Skip(channel.ID, 0, channel.Name, "channel disabled")
				continue
			}
			if !supportsResponsesCompact(channel.Type) {
				iter.Skip(channel.ID, 0, channel.Name, "channel type not compatible with responses compact")
				continue
			}

			attempted := false
			for usedKey := range iter.ChannelKeys(channel) {
				attempted = true
				statusCode, retryAfter, attemptErr := forwardResponsesCompact(c, metrics, iter, channel, usedKey, body)
				usedKey.StatusCode = statusCode
				usedKey.LastUseTimeStamp = time.Now().Unix()
				op.ChannelKeyRecordUsage(usedKey, metrics.Stats.InputCost+metrics.Stats.OutputCost)

				if attemptErr == nil {
					op.StatsChannelUpdate(channel.ID, dbmodel.StatsMetrics{RequestSuccess: 1})
					balancer.RecordSuccess(channel.ID, usedKey.ID, item.ModelName)
					balancer.SetSticky(apiKeyID, requestModel, channel.ID, usedKey.ID)
					outlierwindow.Report(channel.ID, true, statusCode, time.Now())
					metrics.SaveWithChannelStats(c.Request.Context(), true, nil, iter.Attempts(), false)
					return
				}
				if errors.Is(attemptErr, errDownstreamWrite) {
					metrics.SaveWithChannelStats(c.Request.Context(), false, attemptErr, iter.Attempts(), false)
					return
				}
				if err := c.Request.Context().Err(); err != nil {
					metrics.SaveWithChannelStats(c.Request.Context(), false, err, iter.Attempts(), false)
					return
				}
				if isUnknownCancellation(c.Request.Context(), attemptErr) {
					metrics.SaveWithChannelStats(c.Request.Context(), false, attemptErr, iter.Attempts(), false)
					resp.Error(c, http.StatusBadGateway, "request interrupted")
					return
				}
				op.StatsChannelUpdate(channel.ID, dbmodel.StatsMetrics{RequestFailed: 1})
				failureKind := circuitFailureKind(group.RetryEnabled, statusCode)
				balancer.RecordFailure(channel.ID, usedKey.ID, item.ModelName, failureKind)
				if round+1 < maxRounds && isRetryableStatus(statusCode) {
					iter.ScheduleKeyRetry(usedKey.ID)
				}
				lastErr = attemptErr
				lastStatusCode = statusCode
				lastRetryAfter = retryAfter
			}
			if attempted {
				outlierwindow.Report(channel.ID, false, lastStatusCode, time.Now())
			}
		}
	}

	metrics.SaveWithChannelStats(c.Request.Context(), false, lastErr, iter.Attempts(), false)
	if lastErr == nil && lastStatusCode == 0 {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available channel")
		return
	}
	if isPassthroughStatus(lastStatusCode) {
		if lastRetryAfter > 0 {
			c.Header("Retry-After", fmt.Sprintf("%d", int(lastRetryAfter.Seconds())))
		}
		resp.Error(c, lastStatusCode, "channel failed")
		return
	}
	if lastStatusCode > 0 {
		resp.Error(c, lastStatusCode, "channel failed")
		return
	}
	resp.Error(c, http.StatusBadGateway, "channel failed")
}

func supportsResponsesCompact(channelType outbound.OutboundType) bool {
	return channelType == outbound.OutboundTypeOpenAIResponse
}

func forwardResponsesCompact(c *gin.Context, metrics *RelayMetrics, iter *balancer.Iterator, channel *dbmodel.Channel, usedKey dbmodel.ChannelKey, requestBody []byte) (int, time.Duration, error) {
	if metrics.compact == nil {
		metrics.startCompact(false, "http_json", nil)
	}
	upstreamModel := strings.TrimSpace(iter.Item().ModelName)
	if upstreamModel == "" {
		upstreamModel = metrics.RequestModel
	}
	metrics.beginAttempt(upstreamModel)
	span := iter.StartAttempt(channel.ID, usedKey.ID, channel.Name)
	bodyForChannel, err := shared.RewriteRequestModel(requestBody, upstreamModel)
	if err != nil {
		span.End(dbmodel.AttemptFailed, 0, err.Error())
		return 0, 0, fmt.Errorf("failed to set compact request model: %w", err)
	}
	call := compactCall{apiKeyID: metrics.APIKeyID, model: metrics.RequestModel, mode: channel.CompactMode, trace: metrics.compact}
	result, err := call.run(c.Request.Context(), channel, usedKey.ChannelKey, bodyForChannel, c.Request.Header)
	metrics.startTransportCount(result.sent, upstreamModel)
	if err != nil {
		status := result.failureStatus(err)
		if isClientCancellation(c.Request.Context(), err) || isUnknownCancellation(c.Request.Context(), err) {
			span.End(dbmodel.AttemptSkipped, result.status, err.Error())
			return result.status, 0, err
		}
		span.End(dbmodel.AttemptFailed, status, err.Error())
		return status, parseRetryAfter(result.header.Get("Retry-After")), err
	}

	copyProxyResponseHeaders(c.Writer.Header(), result.header)
	c.Header("X-Octopus-Compact-Path", result.path())
	c.Writer.Header().Del("Content-Length")
	c.Header("Content-Type", "application/json")
	c.Status(result.status)
	payload := mapResponseModelJSON(result.body, metrics.RequestModel, metrics.observe)
	if _, err := metrics.writeCompact(c.Request.Context(), c.Writer, payload); err != nil {
		span.End(dbmodel.AttemptSkipped, result.status, err.Error())
		return result.status, 0, err
	}
	actual := result.compact.Model
	if actual == "" {
		actual = metrics.UpstreamRequestModel
	}
	metrics.SetInternalResponse(compactResponseToInternalResponse(&result.compact), actual)

	span.End(dbmodel.AttemptSuccess, result.status, "")
	return result.status, 0, nil
}

// One key attempt may make two HTTP calls. Only the final call contributes
// transport usage, retry policy and response headers to the relay.
type compactResult struct {
	status  int
	header  http.Header
	sent    []byte
	body    []byte
	compact responsesCompactResponse

	summary  bool
	cacheKey compactCacheKey
}

func (r *compactResult) path() string {
	if r.summary {
		return "summary"
	}
	return "native"
}

func (r *compactResult) failureStatus(err error) int {
	if r.status < 200 || r.status >= 300 {
		return normalizeUpstreamStatusCode(r.status, string(r.body))
	}
	var upstreamErr *transformerModel.ResponseError
	if errors.As(err, &upstreamErr) {
		return upstreamErr.StatusCode
	}
	return http.StatusBadGateway
}

func (r *responsesCompactResponse) hasCompaction() bool {
	for _, raw := range r.Output {
		var item struct {
			Type      string
			Encrypted string `json:"encrypted_content"`
		}
		if json.Unmarshal(raw, &item) == nil && (item.Type == "compaction" || item.Type == "compaction_summary") && strings.TrimSpace(item.Encrypted) != "" {
			return true
		}
	}
	return false
}

func buildResponsesCompactRequest(ctx context.Context, channel *dbmodel.Channel, key string, requestBody []byte) (*http.Request, error) {
	parsedURL, err := url.Parse(strings.TrimSuffix(channel.GetBaseUrl(), "/"))
	if err != nil {
		return nil, fmt.Errorf("failed to parse base url: %w", err)
	}
	parsedURL.Path = parsedURL.Path + "/responses/compact"

	req, err := shared.NewJSONRequest(ctx, parsedURL.String(), requestBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	return req, nil
}

func copyProxyHeaders(src http.Header, channel *dbmodel.Channel, dst http.Header) {
	for key, values := range src {
		lowerKey := strings.ToLower(key)
		if hopByHopHeaders[lowerKey] || lowerKey == "content-type" {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
	for _, header := range channel.CustomHeader {
		name := strings.TrimSpace(header.HeaderKey)
		if name == "" || strings.EqualFold(name, "Content-Type") {
			continue
		}
		dst.Set(name, header.HeaderValue)
	}
	// 防止 Go 默认 User-Agent 泄露到上游
	if dst.Get("User-Agent") == "" {
		dst.Set("User-Agent", "")
	}
}

func copyProxyResponseHeaders(dst http.Header, src http.Header) {
	for key, values := range src {
		if hopByHopHeaders[strings.ToLower(key)] {
			continue
		}
		dst.Del(key)
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func sendCompactRequest(channel *dbmodel.Channel, req *http.Request) (*http.Response, error) {
	httpClient, err := helper.ChannelHTTPClientWithContext(req.Context(), channel)
	if err != nil {
		return nil, err
	}
	return httpClient.Do(req)
}

func compactResponseToInternalResponse(resp *responsesCompactResponse) *transformerModel.InternalLLMResponse {
	if resp == nil {
		return nil
	}
	return &transformerModel.InternalLLMResponse{
		ID:          resp.ID,
		Object:      resp.Object,
		Created:     resp.CreatedAt,
		Usage:       convertCompactUsage(resp.Usage),
		ServiceTier: resp.ServiceTier,
		Model:       resp.Model,
	}
}

func convertCompactUsage(usage *openaiOutbound.ResponsesUsage) *transformerModel.Usage {
	return usage.ToLLMUsage()
}
