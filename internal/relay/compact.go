package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/server/resp"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	openaiOutbound "github.com/xuanli27/octopus/internal/transformer/outbound/openai"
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

	standaloneRequest{path: compactPath, model: compactReq.Model, body: body}.relay(c)
}

const compactPath = "/responses/compact"

func sendResponsesCompact(c *gin.Context, metrics *RelayMetrics, channel *dbmodel.Channel, key string, body []byte) (int, time.Duration, error) {
	if metrics.compact == nil {
		metrics.startCompact(false, "http_json", nil)
	}
	call := compactCall{trace: metrics.compact}
	result, err := call.run(c.Request.Context(), channel, key, body, c.Request.Header)
	metrics.startTransportCount(result.sent, metrics.UpstreamRequestModel)
	if err != nil {
		status := result.failureStatus(err)
		if isClientCancellation(c.Request.Context(), err) || isUnknownCancellation(c.Request.Context(), err) {
			return result.status, 0, err
		}
		return status, parseRetryAfter(result.header.Get("Retry-After")), err
	}

	copyProxyResponseHeaders(c.Writer.Header(), result.header)
	c.Header("X-Octopus-Compact-Path", compactPathNative)
	c.Writer.Header().Del("Content-Length")
	c.Header("Content-Type", "application/json")
	c.Status(result.status)
	payload := mapResponseModelJSON(result.body, metrics.RequestModel, metrics.observe)
	if _, err := metrics.writeCompact(c.Request.Context(), c.Writer, payload); err != nil {
		return result.status, 0, err
	}
	actual := result.compact.Model
	if actual == "" {
		actual = metrics.UpstreamRequestModel
	}
	metrics.SetInternalResponse(compactResponseToInternalResponse(&result.compact), actual)

	return result.status, 0, nil
}

const compactPathNative = "native"

type compactResult struct {
	status  int
	header  http.Header
	sent    []byte
	body    []byte
	compact responsesCompactResponse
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
