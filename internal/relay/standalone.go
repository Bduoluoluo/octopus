package relay

import (
	"context"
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
	"github.com/xuanli27/octopus/internal/price"
	"github.com/xuanli27/octopus/internal/protocol/shared"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/server/resp"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	"github.com/xuanli27/octopus/internal/utils/log"
)

// Standalone Codex calls use the same model permissions, groups, retry
// policy and accounting. Each endpoint owns its wire format and validation.
type standaloneRequest struct {
	path, model, sessionID string
	body                   []byte
}

func (r standaloneRequest) relay(c *gin.Context) {
	requestModel := r.model
	ctx := c.Request.Context()
	if !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), requestModel) {
		resp.ErrorWithCode(c, http.StatusBadRequest, CodeRelayModelNotSupported, "model not supported")
		return
	}

	apiKeyID := c.GetInt("api_key_id")

	group, err := op.GroupGetEnabledMap(requestModel, ctx)
	if err != nil {
		resp.ErrorWithCode(c, http.StatusNotFound, CodeRelayModelNotFound, "model not found")
		return
	}

	search := r.path == alphaSearchPath
	var session searchSession
	var preferred *balancer.SessionEntry
	if search {
		session = newSearchSession(apiKeyID, group.ID, r.sessionID)
		preferred = session.preferred()
	}
	iter := balancer.NewIteratorWithPreference(group, apiKeyID, requestModel, preferred)
	if iter.Len() == 0 {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available channel")
		return
	}

	metrics := NewRelayMetrics(apiKeyID, requestModel, r.body, nil)
	metrics.SetClientIP(c.ClientIP())
	if search {
		metrics.alphaSearch = true
		metrics.charge = price.CodexSearch()
	}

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
			case <-ctx.Done():
				log.Infof("%s request context canceled, stopping retry", r.path)
				metrics.SaveWithChannelStats(ctx, false, ctx.Err(), iter.Attempts(), false)
				return
			default:
			}

			item := iter.Item()
			channel, err := op.ChannelGet(item.ChannelID, ctx)
			if err != nil {
				iter.Skip(item.ChannelID, 0, fmt.Sprintf("channel_%d", item.ChannelID), fmt.Sprintf("channel not found: %v", err))
				lastErr = err
				continue
			}
			if !channel.Enabled {
				iter.Skip(channel.ID, 0, channel.Name, "channel disabled")
				continue
			}
			if !supportsNativeResponses(channel.Type) {
				iter.Skip(channel.ID, 0, channel.Name, "OpenAI Responses channel required for "+r.path)
				continue
			}

			attempted := false
			circuitModel := item.ModelName
			if search {
				circuitModel = alphaSearchPath + ":" + circuitModel
			}
			for usedKey := range iter.ChannelKeysForCircuit(channel, circuitModel) {
				attempted = true
				statusCode, retryAfter, attemptErr := r.forward(c, metrics, iter, channel, usedKey)
				usedKey.StatusCode = statusCode
				usedKey.LastUseTimeStamp = time.Now().Unix()
				op.ChannelKeyRecordUsage(usedKey, metrics.Stats.InputCost+metrics.Stats.OutputCost)

				if attemptErr == nil {
					op.StatsChannelUpdate(channel.ID, dbmodel.StatsMetrics{RequestSuccess: 1})
					balancer.RecordSuccess(channel.ID, usedKey.ID, circuitModel)
					if search {
						session.remember(channel.ID, usedKey.ID)
					} else {
						balancer.SetSticky(apiKeyID, requestModel, channel.ID, usedKey.ID)
						outlierwindow.Report(channel.ID, true, statusCode, time.Now())
					}
					metrics.SaveWithChannelStats(ctx, true, nil, iter.Attempts(), false)
					return
				}
				if errors.Is(attemptErr, errDownstreamWrite) {
					metrics.SaveWithChannelStats(ctx, false, attemptErr, iter.Attempts(), false)
					return
				}
				if err := ctx.Err(); err != nil {
					metrics.SaveWithChannelStats(ctx, false, err, iter.Attempts(), false)
					return
				}
				if isUnknownCancellation(ctx, attemptErr) {
					metrics.SaveWithChannelStats(ctx, false, attemptErr, iter.Attempts(), false)
					resp.Error(c, http.StatusBadGateway, "request interrupted")
					return
				}
				op.StatsChannelUpdate(channel.ID, dbmodel.StatsMetrics{RequestFailed: 1})
				failureKind := circuitFailureKind(group.RetryEnabled, statusCode)
				// A provider can allow ordinary web access while rejecting a
				// specific query or restricting literature search to some plans.
				if search && (statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden || statusCode == http.StatusUnprocessableEntity) {
					failureKind = balancer.FailureRequestRejected
				}
				balancer.RecordFailure(channel.ID, usedKey.ID, circuitModel, failureKind)
				if round+1 < maxRounds && isRetryableStatus(statusCode) {
					iter.ScheduleKeyRetry(usedKey.ID)
				}
				lastErr = attemptErr
				lastStatusCode = statusCode
				lastRetryAfter = retryAfter
			}
			if attempted && !search {
				outlierwindow.Report(channel.ID, false, lastStatusCode, time.Now())
			}
		}
	}

	metrics.SaveWithChannelStats(ctx, false, lastErr, iter.Attempts(), false)
	if search && lastStatusCode == http.StatusForbidden {
		resp.ErrorWithCode(c, lastStatusCode, CodeRelayUpstreamFailed, "upstream denied this Codex alpha/search command, check model and tool permissions")
		return
	}
	if search && (lastStatusCode == http.StatusNotFound || lastStatusCode == http.StatusMethodNotAllowed || lastStatusCode == http.StatusNotImplemented) {
		resp.ErrorWithCode(c, lastStatusCode, CodeRelayUpstreamFailed, "upstream does not provide Codex alpha/search for this model")
		return
	}
	if lastErr == nil && lastStatusCode == 0 {
		message := "no available channel"
		if search {
			message = "Codex alpha/search requires an available OpenAI Responses channel"
		}
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, message)
		return
	}
	if isPassthroughStatus(lastStatusCode) && lastRetryAfter > 0 {
		c.Header("Retry-After", fmt.Sprintf("%d", int(lastRetryAfter.Seconds())))
	}
	if lastStatusCode == 0 {
		lastStatusCode = http.StatusBadGateway
	}
	resp.Error(c, lastStatusCode, "channel failed")
}

func supportsNativeResponses(channelType outbound.OutboundType) bool {
	return channelType == outbound.OutboundTypeOpenAIResponse
}

func (r standaloneRequest) forward(c *gin.Context, metrics *RelayMetrics, iter *balancer.Iterator, channel *dbmodel.Channel, key dbmodel.ChannelKey) (int, time.Duration, error) {
	upstream := strings.TrimSpace(iter.Item().ModelName)
	if upstream == "" {
		upstream = metrics.RequestModel
	}
	metrics.beginAttempt(upstream)
	span := iter.StartAttempt(channel.ID, key.ID, channel.Name)
	body, err := shared.RewriteRequestModel(r.body, upstream)
	if err != nil {
		span.End(dbmodel.AttemptFailed, 0, err.Error())
		return 0, 0, fmt.Errorf("failed to set %s request model: %w", r.path, err)
	}

	send := sendResponsesCompact
	if r.path == alphaSearchPath {
		send = sendAlphaSearch
	}
	status, retryAfter, err := send(c, metrics, channel, key.ChannelKey, body)
	if err != nil {
		outcome := dbmodel.AttemptFailed
		ctx := c.Request.Context()
		if isClientCancellation(ctx, err) || isUnknownCancellation(ctx, err) || errors.Is(err, errDownstreamWrite) {
			outcome = dbmodel.AttemptSkipped
		}
		span.End(outcome, status, err.Error())
		return status, retryAfter, err
	}
	span.End(dbmodel.AttemptSuccess, status, "")
	return status, 0, nil
}

func buildNativeJSONRequest(ctx context.Context, channel *dbmodel.Channel, key, path string, requestBody []byte) (*http.Request, error) {
	parsedURL, err := url.Parse(channel.GetBaseUrl())
	if err != nil {
		return nil, fmt.Errorf("failed to parse base url: %w", err)
	}
	req, err := shared.NewJSONRequest(ctx, parsedURL.JoinPath(path).String(), requestBody)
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

func sendNativeJSONRequest(channel *dbmodel.Channel, req *http.Request) (*http.Response, error) {
	httpClient, err := helper.ChannelHTTPClientWithContext(req.Context(), channel)
	if err != nil {
		return nil, err
	}
	return httpClient.Do(req)
}
