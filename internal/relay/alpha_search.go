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
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/protocol/shared"
	"github.com/xuanli27/octopus/internal/relay/stream"
	"github.com/xuanli27/octopus/internal/server/resp"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
)

const (
	alphaSearchPath        = "/alpha/search"
	maxSearchResponseBytes = 32 << 20
)

// Only the JSON kind matters for opaque fields. In particular output can be
// several MiB of escaped page text. Avoid decoding it to a second string.
type searchField byte

func (f *searchField) UnmarshalJSON(raw []byte) error {
	*f = searchField(raw[0]) // encoding/json has validated a complete value
	return nil
}

// HandleAlphaSearch handles Codex's standalone web.run protocol. Commands,
// settings, recent input and opaque result IDs belong to the search service.
// Do not project them into chat messages or apply chat prompt/parameter edits.
func HandleAlphaSearch(c *gin.Context) {
	var reservation relayBody
	defer reservation.release()
	body, err := reservation.readHTTP(c)
	if err != nil {
		return
	}
	var req struct {
		Model     string      `json:"model"`
		ID        string      `json:"id"`
		Stream    searchField `json:"stream"`
		Store     searchField `json:"store"`
		CacheKey  searchField `json:"prompt_cache_key"`
		Retention searchField `json:"prompt_cache_retention"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		resp.Error(c, http.StatusBadRequest, "invalid Codex alpha/search JSON request")
		return
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model == "" {
		resp.Error(c, http.StatusBadRequest, "model is required")
		return
	}
	if req.Stream != 0 && req.Stream != 'f' && req.Stream != 'n' {
		resp.Error(c, http.StatusBadRequest, "Codex alpha/search does not support streaming")
		return
	}
	// Some proxies inject Responses-only fields that native search rejects.
	// Keep the usual Codex request byte-for-byte apart from model routing.
	if req.Stream != 0 || req.Store != 0 || req.CacheKey != 0 || req.Retention != 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			resp.Error(c, http.StatusBadRequest, "invalid Codex alpha/search JSON request")
			return
		}
		for _, key := range []string{"stream", "store", "prompt_cache_key", "prompt_cache_retention"} {
			delete(fields, key)
		}
		body, err = json.Marshal(fields)
		if err != nil {
			resp.Error(c, http.StatusBadRequest, "invalid Codex alpha/search JSON request")
			return
		}
	}
	standaloneRequest{path: alphaSearchPath, model: req.Model, sessionID: req.ID, body: body}.relay(c)
}

func sendAlphaSearch(c *gin.Context, metrics *RelayMetrics, channel *model.Channel, key string, body []byte) (int, time.Duration, error) {
	ctx := c.Request.Context()
	if seconds, _ := op.SettingGetInt(model.SettingKeyRelayRequestTimeout); seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, time.Duration(seconds)*time.Second, errRequestTimeout)
		defer cancel()
	}
	req, err := buildNativeJSONRequest(ctx, channel, key, alphaSearchPath, body)
	if err != nil {
		return 0, 0, err
	}
	// SearchClient uses the body ID for session continuity. Never forward
	// downstream credentials, cookies or Responses-specific state headers.
	for _, name := range []string{"Originator", "X-Codex-Turn-Metadata", "User-Agent", "Version", "X-Client-Request-Id"} {
		if value := c.GetHeader(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	copyProxyHeaders(nil, channel, req.Header)
	for _, name := range []string{
		"OpenAI-Beta", "Session_ID", "Conversation_ID", "X-Codex-Beta-Features",
		"X-Codex-Turn-State", "X-OpenAI-Internal-Codex-Responses-Lite",
	} {
		req.Header.Del(name)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)

	response, err := sendNativeJSONRequest(channel, req)
	if err != nil {
		if isRequestTimeout(ctx, err) {
			return http.StatusGatewayTimeout, 0, errRequestTimeout
		}
		return 0, 0, fmt.Errorf("send Codex alpha/search: %w", err)
	}
	defer response.Body.Close()
	status := response.StatusCode
	retryAfter := parseRetryAfter(response.Header.Get("Retry-After"))
	if status < 200 || status >= 300 {
		// Do not persist upstream error bodies that might echo search input.
		data, _ := io.ReadAll(io.LimitReader(response.Body, 32<<10))
		status = normalizeUpstreamStatusCode(status, string(data))
		return status, retryAfter, fmt.Errorf("upstream Codex alpha/search returned HTTP %d", status)
	}

	// Validate before committing a 200 so that a proxy landing page, a
	// JSON error or a truncated response can still fail over to another key.
	data, err := readAlphaSearchBody(response)
	if err != nil {
		if isRequestTimeout(ctx, err) {
			return http.StatusGatewayTimeout, 0, errRequestTimeout
		}
		return http.StatusBadGateway, 0, fmt.Errorf("read Codex alpha/search: %w", err)
	}
	resultModel, code, err := validateAlphaSearch(data)
	if err != nil {
		return code, retryAfter, err
	}
	if err := c.Request.Context().Err(); err != nil {
		return status, 0, err
	}
	if resultModel != "" {
		metrics.observe(resultModel)
		// Rewrite only the envelope. Nested source metadata is opaque.
		if resultModel != metrics.RequestModel {
			data, err = shared.RewriteRequestModel(data, metrics.RequestModel)
			if err != nil {
				return http.StatusBadGateway, 0, err
			}
		}
	}
	if id := response.Header.Get("X-Request-Id"); id != "" {
		c.Header("X-Request-Id", id)
	}
	c.Header("Content-Type", "application/json")
	c.Status(status)
	if _, err := stream.WriteAndFlush(c.Writer, data); err != nil {
		return status, 0, err
	}

	// Native search is billed once per successful call. Its recent input
	// has already been counted on the Responses turn that invoked the tool.
	metrics.ActualModel = metrics.UpstreamRequestModel
	if resultModel != "" {
		metrics.ActualModel = resultModel
	}
	metrics.Stats.OutputCost = metrics.charge.Output
	metrics.searchResponse = data
	return status, 0, nil
}

func readAlphaSearchBody(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > maxSearchResponseBytes {
		return nil, errors.New("Codex alpha/search response too large")
	}
	var buf bytes.Buffer
	if resp.ContentLength > 0 && resp.ContentLength <= 1<<20 {
		buf.Grow(int(resp.ContentLength) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(io.LimitReader(resp.Body, maxSearchResponseBytes+1)); err != nil {
		return nil, err
	}
	if buf.Len() > maxSearchResponseBytes {
		return nil, errors.New("Codex alpha/search response too large")
	}
	return buf.Bytes(), nil
}

// Codex consumes a text output and optional results array. The objects in
// results are deliberately not decoded so new result types pass through.
func validateAlphaSearch(data []byte) (string, int, error) {
	var result struct {
		Model   string      `json:"model"`
		Output  searchField `json:"output"`
		Results searchField `json:"results"`
		Error   searchField `json:"error"`
		Success searchField `json:"success"`
		Status  searchField `json:"status"`
		Type    string      `json:"type"`
	}
	if json.Unmarshal(data, &result) != nil {
		return "", http.StatusBadGateway, errors.New("invalid Codex alpha/search JSON response")
	}
	if result.Output != '"' || (result.Error != 0 && result.Error != 'n') || result.Success == 'f' ||
		result.Status != 0 || result.Type == "error" || result.Type == "response.failed" {
		if err := upstreamPayloadError(data, ""); err != nil {
			var upstream *transformerModel.ResponseError
			code := http.StatusBadGateway
			if errors.As(err, &upstream) {
				code = upstream.StatusCode
			}
			return "", code, errors.New("upstream Codex alpha/search returned an error")
		}
	}
	if result.Output != '"' || (result.Results != 0 && result.Results != 'n' && result.Results != '[') {
		return "", http.StatusBadGateway, errors.New("invalid Codex alpha/search output or results")
	}
	return result.Model, http.StatusOK, nil
}
