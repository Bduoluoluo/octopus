package relay

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/xuanli27/octopus/internal/price"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
	"github.com/xuanli27/octopus/internal/utils/tokenizer"
)

func TestTransportCountUsesFinalAttempt(t *testing.T) {
	metrics := &RelayMetrics{}
	oldPayload := []byte(`{"model":"old","input":"` + strings.Repeat("before ", 1000) + `"}`)
	payload := []byte(`{"model":"new","input":"` + strings.Repeat("after ", 2000) + `"}`)
	metrics.startTransportCount(oldPayload, "old")
	previous := metrics.transportCount
	metrics.startTransportCount(payload, "new")
	metrics.SetInternalResponse(&transformerModel.InternalLLMResponse{}, "new")
	if previous != nil {
		previous()
	}
	want := tokenizer.CountTokens(string(payload), "new")
	if metrics.TransportInputTokens == nil || *metrics.TransportInputTokens != want || metrics.Stats.InputToken != int64(want) || metrics.UpstreamRequestModel != "new" {
		t.Fatalf("last attempt lost: model=%s, tokens=%d, want %d", metrics.UpstreamRequestModel, metrics.Stats.InputToken, want)
	}
}

// usage 完全缺失时，应使用 TransportInputTokens 兜底填充 input，output 保持 0。
func TestSetInternalResponseFallbackWhenUsageMissing(t *testing.T) {
	m := &RelayMetrics{TransportInputTokens: intPtr(123)}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{}, "test-model")

	if m.Stats.InputToken != 123 {
		t.Fatalf("input token: got %d want 123 (fallback)", m.Stats.InputToken)
	}
	if m.BillInputTokens == nil || *m.BillInputTokens != 123 {
		t.Fatalf("bill input tokens: got %v want 123", m.BillInputTokens)
	}
	if m.Stats.OutputToken != 0 {
		t.Fatalf("output token: got %d want 0", m.Stats.OutputToken)
	}
}

// usage 存在但输入侧全为 0（仅上报 output）时，input 兜底、output 保留。
func TestSetInternalResponseFallbackWhenInputZero(t *testing.T) {
	m := &RelayMetrics{TransportInputTokens: intPtr(50)}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{
		Usage: &transformerModel.Usage{PromptTokens: 0, CompletionTokens: 30},
	}, "test-model")

	if m.Stats.InputToken != 50 {
		t.Fatalf("input token: got %d want 50 (fallback)", m.Stats.InputToken)
	}
	if m.Stats.OutputToken != 30 {
		t.Fatalf("output token: got %d want 30 (preserved)", m.Stats.OutputToken)
	}
}

// 上游正常上报 input 时不触发兜底（保留真实值，而非估算值）。
func TestSetInternalResponseNoFallbackWhenInputReported(t *testing.T) {
	m := &RelayMetrics{TransportInputTokens: intPtr(999)}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{
		Usage: &transformerModel.Usage{PromptTokens: 12, CompletionTokens: 7},
	}, "test-model")

	if m.Stats.InputToken != 12 {
		t.Fatalf("input token: got %d want 12 (reported, not fallback)", m.Stats.InputToken)
	}
	if m.Stats.OutputToken != 7 {
		t.Fatalf("output token: got %d want 7", m.Stats.OutputToken)
	}
}

// 仅缓存命中（input_tokens=0 但 cache_read>0）属于已上报输入，不应被估算覆盖。
func TestSetInternalResponseNoFallbackWhenCacheOnly(t *testing.T) {
	m := &RelayMetrics{TransportInputTokens: intPtr(999)}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{
		Usage: &transformerModel.Usage{PromptTokens: 0, CacheReadInputTokens: 40, CompletionTokens: 5},
	}, "test-model")

	if m.Stats.InputToken != 0 {
		t.Fatalf("input token: got %d want 0 (cache-only is reported input)", m.Stats.InputToken)
	}
}

func TestResponseTierAndCacheWriteBillingAcrossTransports(t *testing.T) {
	const request = `{"model":"gpt-6.2-sol","service_tier":"ultrafast"}`
	const event = `{"type":"response.completed","response":{"id":"resp_a","object":"response","model":"gpt-6.2-sol","service_tier":"priority","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":20,"cache_write_tokens_details":{"ttl_30m_tokens":15,"ttl_12h_tokens":5}}}}}`
	for _, mode := range []string{"HTTP", "HTTP-passthrough", "WebSocket"} {
		t.Run(mode, func(t *testing.T) {
			attempt, _ := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIResponse, transformerModel.APIFormatOpenAIResponse, outbound.OutboundTypeOpenAIResponse)
			m := attempt.metrics
			m.startTransportCount([]byte(request), "public")
			if mode == "WebSocket" {
				var stats wsPassthroughStats
				observeWSPassthroughEvent(&stats, []byte(event))
				attempt.applyWSPassthroughStats(&stats)
			} else {
				body := "event: response.completed\ndata: " + event + "\n\n"
				if err := runLifecycleSSE(attempt, t.Context(), sseTestResponse(body), mode == "HTTP-passthrough"); err != nil {
					t.Fatal(err)
				}
				attempt.collectResponse()
			}
			short, long := int64(15), int64(5)
			expected := price.Calculate("gpt-6.2-sol", "fast", "", time.Now(), &transformerModel.Usage{
				PromptTokens: 100, CompletionTokens: 10,
				PromptTokensDetails: &transformerModel.PromptTokensDetails{
					CachedTokens: 10, WriteCachedTokens: 20, CacheWriteDetails: &transformerModel.CacheWriteDetails{Short: &short, Long: &long},
				},
			})
			if m.charge.Tier != "fast" || m.BillInputTokens == nil || *m.BillInputTokens != 70 ||
				*m.CacheReadTokens != 10 || *m.CacheWriteTokens != 20 || m.Stats.InputCost <= 0 ||
				math.Abs(m.Stats.InputCost-expected.Input) > 1e-14 || m.Stats.OutputCost != expected.Output {
				t.Fatalf("charge=%+v, want %+v", m.charge, expected)
			}
		})
	}
}

func TestChatStreamReportsCheaperTier(t *testing.T) {
	attempt, _ := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIChat, transformerModel.APIFormatOpenAIChatCompletion, outbound.OutboundTypeOpenAIChat)
	attempt.metrics.startTransportCount([]byte(`{"model":"gpt-5.5","service_tier":"priority"}`), "public")
	body := `data: {"id":"id","object":"chat.completion.chunk","model":"gpt-5.5","choices":[{"index":0,"delta":{"content":"ok"}}]}

data: {"id":"id","object":"chat.completion.chunk","model":"gpt-5.5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"id","object":"chat.completion.chunk","model":"gpt-5.5","service_tier":"default","choices":[],"usage":{"prompt_tokens":16,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":2}}}

data: [DONE]

`
	if err := runLifecycleSSE(attempt, t.Context(), sseTestResponse(body), false); err != nil {
		t.Fatal(err)
	}
	attempt.collectResponse()
	m := attempt.metrics
	if m.charge.Model != "gpt-5.5" || m.charge.Tier != "standard" || m.BillInputTokens == nil || *m.BillInputTokens != 10 {
		t.Fatalf("unexpected Chat charge %+v", m.charge)
	}
}
