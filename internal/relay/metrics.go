package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xuanli27/octopus/internal/conf"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/price"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/utils/log"
	"github.com/xuanli27/octopus/internal/utils/tokenizer"
)

// RelayMetrics 负责最终的日志收集与持久化
type RelayMetrics struct {
	responseModelTrace
	APIKeyID     int
	RequestModel string
	ClientIP     string
	StartTime    time.Time

	// 首 Token 时间
	FirstTokenTime time.Time
	compact        *compactTrace
	alphaSearch    bool
	searchResponse []byte

	// 请求和响应内容
	RawRequest       []byte
	InternalRequest  *transformerModel.InternalLLMRequest
	InternalResponse *transformerModel.InternalLLMResponse
	UpstreamFailed   bool

	// 统计指标
	ActualModel string
	Stats       model.StatsMetrics
	UsedWS      bool
	WSMode      *model.RelayLogWSMode
	WSExecMode  *model.RelayLogWSExecMode
	WSRecovery  *model.RelayLogWSRecovery

	TransportInputTokens *int
	transportCount       func() int
	requestedTier        string
	charge               price.Charge
	BillInputTokens      *int
	CacheReadTokens      *int
	CacheWriteTokens     *int
}

func NewRelayMetrics(apiKeyID int, requestModel string, rawBody []byte, req *transformerModel.InternalLLMRequest) *RelayMetrics {
	return &RelayMetrics{
		APIKeyID:        apiKeyID,
		RequestModel:    requestModel,
		StartTime:       time.Now(),
		RawRequest:      rawBody,
		InternalRequest: req,
	}
}

func (m *RelayMetrics) beginAttempt(modelName string) {
	m.responseModelTrace = responseModelTrace{UpstreamRequestModel: strings.TrimSpace(modelName)}
	m.TransportInputTokens, m.transportCount = nil, nil
	m.requestedTier = ""
	// A standalone search has the same per-call rate on every retry.
	if !m.alphaSearch {
		m.charge = price.Charge{}
	}
	m.InternalResponse = nil
	m.ActualModel = ""
	m.Stats = model.StatsMetrics{}
	m.BillInputTokens, m.CacheReadTokens, m.CacheWriteTokens = nil, nil, nil
	m.UpstreamFailed = false
}

func (m *RelayMetrics) SetClientIP(ip string) {
	if m == nil {
		return
	}
	m.ClientIP = strings.TrimSpace(ip)
}

func (m *RelayMetrics) SetFirstTokenTime(t time.Time) {
	m.FirstTokenTime = t
}

func (m *RelayMetrics) SetTransportRequestPayload(payload []byte, modelName string) {
	m.recordTransportModel(payload, modelName)
	if len(payload) > 0 {
		m.TransportInputTokens = intPtr(tokenizer.CountTokens(string(payload), modelName))
	}
}

func (m *RelayMetrics) recordTransportModel(payload []byte, modelName string) {
	m.TransportInputTokens, m.transportCount = nil, nil
	m.UpstreamRequestModel = strings.TrimSpace(modelName)
	var request struct {
		Model string `json:"model"`
		Tier  string `json:"service_tier"`
		Speed string `json:"speed"`
	}
	_ = json.Unmarshal(payload, &request)
	if model := strings.TrimSpace(request.Model); model != "" {
		m.UpstreamRequestModel = model
	}
	m.requestedTier = request.Tier
	if request.Speed != "" {
		m.requestedTier = request.Speed
	}
}

// Only count the final transmitted payload when the provider omits input
// usage. A reported count is never passed off as our own token estimate.
func (m *RelayMetrics) startTransportCount(payload []byte, modelName string) {
	m.recordTransportModel(payload, modelName)
	if len(payload) > 0 {
		upstreamModel := m.UpstreamRequestModel
		m.transportCount = func() int { return tokenizer.CountTokens(string(payload), upstreamModel) }
	}
}

func (m *RelayMetrics) SetWSMode(mode model.RelayLogWSMode) {
	if mode == "" {
		return
	}
	m.WSMode = wsModePtr(mode)
}

func (m *RelayMetrics) SetWSExecMode(mode model.RelayLogWSExecMode) {
	if mode == "" {
		return
	}
	m.WSExecMode = wsExecModePtr(mode)
}

func (m *RelayMetrics) SetWSRecovery(recovery model.RelayLogWSRecovery) {
	if recovery == "" {
		return
	}
	m.WSRecovery = wsRecoveryPtr(recovery)
}

func (m *RelayMetrics) SetInternalResponse(resp *transformerModel.InternalLLMResponse, actualModel string) {
	m.InternalResponse = resp
	m.ActualModel = actualModel
	count := m.transportCount
	m.transportCount = nil
	if resp == nil || m.UpstreamFailed || resp.Error != nil {
		return
	}

	// Keep estimated input separate from the provider response and its logs.
	var usage transformerModel.Usage
	if resp.Usage != nil {
		usage = *resp.Usage
	}
	if usage.EffectiveInputTokens() <= 0 {
		if count != nil {
			m.TransportInputTokens = intPtr(count())
		}
		if m.TransportInputTokens != nil && *m.TransportInputTokens > 0 {
			usage.PromptTokens = int64(*m.TransportInputTokens)
		}
	}
	m.BillInputTokens = intPtr(int(usage.BillableNonCachedInput()))
	m.CacheReadTokens = intPtr(int(usage.BillableCacheReadInput()))
	m.CacheWriteTokens = intPtr(int(usage.BillableCacheWriteInput()))
	m.Stats.InputToken = usage.PromptTokens
	m.Stats.OutputToken = usage.CompletionTokens
	tier := m.requestedTier
	if tier == "" && m.UpstreamRequestModel == "" && m.InternalRequest != nil && m.InternalRequest.ServiceTier != nil {
		tier = *m.InternalRequest.ServiceTier
	}
	m.charge = price.Calculate(actualModel, tier, resp.ServiceTier, m.StartTime, &usage)
	if m.charge.Model == "" && m.UpstreamRequestModel != "" && m.UpstreamRequestModel != actualModel {
		m.charge = price.Calculate(m.UpstreamRequestModel, tier, resp.ServiceTier, m.StartTime, &usage)
	}
	m.Stats.InputCost = m.charge.Input
	m.Stats.OutputCost = m.charge.Output
}

func (m *RelayMetrics) Save(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt) {
	m.SaveWithChannelStats(ctx, success, err, attempts, true)
}

func (m *RelayMetrics) SaveWithChannelStats(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt, updateChannelStats bool) {
	m.transportCount = nil
	if m.compact != nil {
		m.compact.finish(ctx, err)
	}
	if m.UpstreamFailed {
		success = false
		m.Stats.InputToken, m.Stats.OutputToken = 0, 0
		m.Stats.InputCost, m.Stats.OutputCost = 0, 0
		m.BillInputTokens, m.CacheReadTokens, m.CacheWriteTokens = nil, nil, nil
	}
	duration := time.Since(m.StartTime)

	globalStats := model.StatsMetrics{
		WaitTime:    duration.Milliseconds(),
		InputToken:  m.Stats.InputToken,
		OutputToken: m.Stats.OutputToken,
		InputCost:   m.Stats.InputCost,
		OutputCost:  m.Stats.OutputCost,
	}
	if m.CacheReadTokens != nil {
		globalStats.CacheReadToken = int64(*m.CacheReadTokens)
	}
	if m.CacheWriteTokens != nil {
		globalStats.CacheWriteToken = int64(*m.CacheWriteTokens)
	}
	if success {
		globalStats.RequestSuccess = 1
	} else {
		globalStats.RequestFailed = 1
	}

	channelID, channelName := finalChannel(attempts)
	// Downstream interruptions skip health accounting. Keep the serving
	// channel on the log so its visibility policy still applies.
	if (m.compact != nil || m.alphaSearch) && len(attempts) > 0 {
		last := attempts[len(attempts)-1]
		if last.Status == model.AttemptSkipped && last.ChannelKeyID != 0 {
			channelID, channelName = last.ChannelID, last.ChannelName
		}
	}
	op.StatsTotalUpdate(globalStats)
	op.StatsHourlyUpdate(globalStats)
	op.StatsDailyUpdate(context.Background(), globalStats)
	op.StatsAPIKeyUpdate(m.APIKeyID, globalStats)
	if updateChannelStats {
		op.StatsChannelUpdate(channelID, globalStats)
	} else {
		updateFinalChannelUsageStats(channelID, globalStats)
	}
	// Issue #113: aggregate per actual model name for home ranking.
	modelName := strings.TrimSpace(m.ActualModel)
	if modelName == "" {
		modelName = strings.TrimSpace(m.RequestModel)
	}
	if modelName != "" {
		_ = op.StatsModelNameUpdate(modelName, channelID, globalStats)
	}
	op.StatsSiteModelHourlyRecordAttempts(attempts, m.ActualModel)

	// 上游未上报 usage（或输入侧全为 0）时打告警，便于定位是哪个通道缺失 usage。
	if success && !m.alphaSearch && (m.InternalResponse == nil || m.InternalResponse.Usage == nil ||
		m.InternalResponse.Usage.EffectiveInputTokens() == 0) {
		fallbackInput := 0
		if m.TransportInputTokens != nil {
			fallbackInput = *m.TransportInputTokens
		}
		log.Debugw("relay.usage_missing",
			"actual_model", m.ActualModel,
			"channel_id", channelID,
			"channel", channelName,
			"had_usage", m.InternalResponse != nil && m.InternalResponse.Usage != nil,
			"fallback_input_tokens", fallbackInput,
		)
	}

	if conf.AppConfig.Log.Relay.Summary || !success {
		fields := []interface{}{
			"model", m.RequestModel,
			"actual_model", m.ActualModel,
			"channel_id", channelID,
			"channel", channelName,
			"success", success,
			"duration_ms", duration.Milliseconds(),
			"input_token", m.Stats.InputToken,
			"output_token", m.Stats.OutputToken,
			"input_cost", m.Stats.InputCost,
			"output_cost", m.Stats.OutputCost,
			"total_cost", m.Stats.InputCost + m.Stats.OutputCost,
			"attempts", len(attempts),
			"ws", m.UsedWS,
		}
		if m.compact != nil {
			fields = append(fields, "compact", true)
		}
		if m.alphaSearch {
			fields = append(fields, "alpha_search", true)
		}
		if success {
			log.Infow("relay.complete", fields...)
		} else {
			log.Warnw("relay.complete", fields...)
		}
	}

	m.saveLog(ctx, success, err, duration, attempts, channelID, channelName)
}

func finalChannel(attempts []model.ChannelAttempt) (int, string) {
	var lastID int
	var lastName string
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.Status == model.AttemptSuccess {
			return a.ChannelID, a.ChannelName
		}
		if a.Status == model.AttemptFailed && lastID == 0 {
			lastID = a.ChannelID
			lastName = a.ChannelName
		}
	}
	return lastID, lastName
}

func (m *RelayMetrics) saveLog(ctx context.Context, success bool, err error, duration time.Duration, attempts []model.ChannelAttempt, channelID int, channelName string) {
	actualModel := m.ActualModel
	if actualModel == "" {
		actualModel = m.RequestModel
	}

	relayLog := model.RelayLog{
		BillingTier:           m.charge.Tier,
		BillingModel:          m.charge.Model,
		LongContext:           m.charge.LongContext,
		Time:                  m.StartTime.Unix(),
		RequestModelName:      m.RequestModel,
		ClientIP:              m.ClientIP,
		ChannelName:           channelName,
		ChannelId:             channelID,
		ActualModelName:       actualModel,
		ModelMismatch:         m.ModelMismatch,
		UpstreamRequestModel:  m.UpstreamRequestModel,
		UpstreamResponseModel: m.UpstreamResponseModel,
		UseTime:               int(duration.Milliseconds()),
		Attempts:              attempts,
		TotalAttempts:         len(attempts),
		UsedWS:                m.UsedWS,
	}

	if m.compact != nil {
		relayLog.Compact = &m.compact.RelayLogCompact
	}
	if apiKey, getErr := op.APIKeyGet(m.APIKeyID, ctx); getErr == nil {
		relayLog.RequestAPIKeyName = apiKey.Name
	}

	// 首字时间
	if !m.FirstTokenTime.IsZero() {
		relayLog.Ftut = int(m.FirstTokenTime.Sub(m.StartTime).Milliseconds())
	}

	// Usage：统一从 Stats 读取。Stats 在 SetInternalResponse 中已由上游 usage 填充，
	// 或在 usage 缺失时由 TransportInputTokens 降级填充，确保降级值也写入日志。
	relayLog.InputTokens = int(m.Stats.InputToken)
	relayLog.OutputTokens = int(m.Stats.OutputToken)
	relayLog.Cost = m.Stats.InputCost + m.Stats.OutputCost
	relayLog.TransportInputTokens = m.TransportInputTokens
	relayLog.BillInputTokens = m.BillInputTokens
	relayLog.CacheReadTokens = m.CacheReadTokens
	relayLog.CacheWriteTokens = m.CacheWriteTokens
	relayLog.WSMode = m.WSMode
	relayLog.WSExecMode = m.WSExecMode
	relayLog.WSRecovery = m.WSRecovery

	mode, _ := op.SettingGetString(model.SettingKeyRelayLogContent)
	if mode == "full" || (mode == "errors" && !success) {
		// 请求内容：优先原始请求体，保留 provider 专有字段（如 Anthropic cache_control）
		if len(m.RawRequest) > 0 {
			relayLog.RequestContent = string(m.RawRequest)
		} else if m.InternalRequest != nil {
			if reqJSON, jsonErr := json.Marshal(m.InternalRequest); jsonErr == nil {
				relayLog.RequestContent = string(reqJSON)
			}
		}

		// 响应内容
		if m.alphaSearch {
			relayLog.ResponseContent = string(m.searchResponse)
		} else if m.InternalResponse != nil {
			respForLog := m.filterResponseForLog(m.InternalResponse)
			if respJSON, jsonErr := json.Marshal(respForLog); jsonErr == nil {
				relayLog.ResponseContent = string(respJSON)
			}
		}
	}
	if err != nil {
		relayLog.Error = err.Error()
	}
	// Upstream errors sometimes echo the entire prompt. Bound both copies
	// and detach truncated strings from the underlying response buffer.
	if mode != "full" {
		relayLog.Error = logErrorExcerpt(relayLog.Error)
		cloned := false
		for i, attempt := range attempts {
			if len(attempt.Msg) > logErrorLimit {
				if !cloned {
					cloned = true
					relayLog.Attempts = append([]model.ChannelAttempt(nil), attempts...)
				}
				relayLog.Attempts[i].Msg = logErrorExcerpt(attempt.Msg)
			}
		}
	}
	relayLog.Success = success

	if logErr := op.RelayLogAdd(ctx, relayLog); logErr != nil {
		log.Warnf("failed to save relay log: %v", logErr)
	}
}

const logErrorLimit = 4096

func logErrorExcerpt(message string) string {
	if len(message) <= logErrorLimit {
		return message
	}
	end := logErrorLimit - len("…")
	for end > 0 && !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end] + "…"
}

func updateFinalChannelUsageStats(channelID int, metrics model.StatsMetrics) {
	if channelID == 0 {
		return
	}
	usageStats := model.StatsMetrics{
		InputToken:  metrics.InputToken,
		OutputToken: metrics.OutputToken,
		InputCost:   metrics.InputCost,
		OutputCost:  metrics.OutputCost,
	}
	if usageStats.InputToken == 0 && usageStats.OutputToken == 0 && usageStats.InputCost == 0 && usageStats.OutputCost == 0 {
		return
	}
	op.StatsChannelUpdate(channelID, usageStats)
}

func intPtr(value int) *int {
	return &value
}

func wsModePtr(value model.RelayLogWSMode) *model.RelayLogWSMode {
	return &value
}

func wsExecModePtr(value model.RelayLogWSExecMode) *model.RelayLogWSExecMode {
	return &value
}

func wsRecoveryPtr(value model.RelayLogWSRecovery) *model.RelayLogWSRecovery {
	return &value
}

// filterResponseForLog 创建响应的浅拷贝，过滤掉 images、MultipleContent 中的图片数据和 Audio.Data 以减少存储压力
func (m *RelayMetrics) filterResponseForLog(resp *transformerModel.InternalLLMResponse) *transformerModel.InternalLLMResponse {
	if resp == nil {
		return nil
	}

	filterMsg := func(msg *transformerModel.Message) *transformerModel.Message {
		if msg == nil {
			return nil
		}
		c := *msg
		c.Images = nil
		if len(c.Content.MultipleContent) > 0 {
			parts := make([]transformerModel.MessageContentPart, 0, len(c.Content.MultipleContent))
			for _, p := range c.Content.MultipleContent {
				if p.Type == "image_url" && p.ImageURL != nil {
					parts = append(parts, transformerModel.MessageContentPart{
						Type:     "image_url",
						ImageURL: &transformerModel.ImageURL{URL: "[image data omitted for storage]"},
					})
				} else {
					parts = append(parts, p)
				}
			}
			c.Content = transformerModel.MessageContent{Content: c.Content.Content, MultipleContent: parts}
		}
		if c.Audio != nil && c.Audio.Data != "" {
			a := *c.Audio
			a.Data = "[audio data omitted for storage]"
			c.Audio = &a
		}
		return &c
	}

	filtered := *resp
	filtered.Choices = make([]transformerModel.Choice, len(resp.Choices))
	for i, choice := range resp.Choices {
		filtered.Choices[i] = choice
		filtered.Choices[i].Message = filterMsg(choice.Message)
		filtered.Choices[i].Delta = filterMsg(choice.Delta)
	}
	return &filtered
}
