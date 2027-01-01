package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	"github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestUpstreamPayloadError(t *testing.T) {
	for _, test := range []struct {
		body   string
		event  string
		status int
	}{
		{`{"error":{"code":"rate_limit_exceeded","message":"rate limit exceeded"}}`, "", 429},
		{`{"error":{"code":503,"message":"unavailable"}}`, "", 503},
		{`{"error":"platform failure"}`, "", 502},
		{`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"platform failure"}}}`, "", 502},
		{`{"status":"failed","output":[],"usage":{"input_tokens":100}}`, "", 502},
		{`{"message":"failed"}`, "error", 502},
		{`{"success":false,"message":"failed"}`, "", 502},
		{`{"code":500,"message":"platform failed"}`, "", 500},
		{`{"status":503,"message":"platform failed"}`, "", 503},
		{`{"error":null,"status":"completed","output":[]}`, "", 0},
		{`{"error":{},"status":"completed","output":[]}`, "", 0},
		{`{"error": { },"choices":[{"message":{"content":"ok"}}]}`, "", 0},
		{`{"error": [],"choices":[{"message":{"content":"ok"}}]}`, "", 0},
		{`{"error":" ","choices":[{"message":{"content":"ok"}}]}`, "", 0},
		{`{"type":"response.completed","response":{"error":{},"status":"completed","output":[]}}`, "", 0},
		{`{"type":"response.failed","response":{"error":{},"status":"failed"}}`, "", 502},
		{`{"error":{},"status":"failed"}`, "", 502},
		{`{"error":{},"message":"failed"}`, "error", 502},
		{`{"error":{"message":"still a failure"},"choices":[{"message":{"content":"partial"}}]}`, "", 502},
		{`{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"error":null}`, "", 0},
		{`{"choices":[{"message":{"content":"upstream error: 429"}}]}`, "", 0},
		{`{"type":"response.output_text.delta","delta":"error"}`, "", 0},
	} {
		err := upstreamPayloadError([]byte(test.body), test.event)
		if test.status == 0 {
			if err != nil {
				t.Errorf("unexpected error for %s: %v", test.body, err)
			}
			continue
		}
		var responseErr *model.ResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != test.status {
			t.Errorf("%s: expected %d, got %v", test.body, test.status, err)
		}
	}
}

func TestUpstreamNonStreamErrorDoesNotWrite(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			attempt, recorder := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIResponse, model.APIFormatOpenAIResponse, outbound.OutboundTypeOpenAIResponse)
			response := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit exceeded"},"usage":{"input_tokens":100}}`))}
			var err error
			if passthrough {
				err = attempt.handleResponsePassthrough(context.Background(), response, model.PassthroughConfig{CollectMetrics: true})
			} else {
				err = attempt.handleResponse(context.Background(), response)
			}
			var upstreamErr *model.ResponseError
			if !errors.As(err, &upstreamErr) {
				t.Fatalf("expected upstream failure, got %v", err)
			}
			if recorder.Body.Len() != 0 || attempt.responseCollected.Load() {
				t.Fatal("error response was forwarded or billed")
			}
		})
	}
}

func TestUpstreamStreamErrorBeforeContentDoesNotWrite(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			attempt, recorder := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIResponse, model.APIFormatOpenAIResponse, outbound.OutboundTypeOpenAIResponse)
			body := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"bad\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"rate limit exceeded\"}}}\n\n"
			var err error
			if passthrough {
				err = attempt.handleStreamResponsePassthroughV2(context.Background(), sseTestResponse(body), model.PassthroughConfig{CollectMetrics: true})
			} else {
				err = attempt.handleStreamResponseV2(context.Background(), sseTestResponse(body))
			}
			var upstreamErr *model.ResponseError
			if !errors.As(err, &upstreamErr) {
				t.Fatalf("expected failure, got %v", err)
			}
			if recorder.Body.Len() != 0 || attempt.streamPayloadWritten.Load() || attempt.responseCollected.Load() {
				t.Fatalf("failed stream committed data: %s", recorder.Body.String())
			}
		})
	}
}

func TestUpstreamNamedSSEErrorDoesNotWrite(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		attempt, recorder := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIResponse, model.APIFormatOpenAIResponse, outbound.OutboundTypeOpenAIResponse)
		body := "event: error\ndata: {\"code\":\"rate_limit_exceeded\",\"message\":\"rate limit exceeded\"}\n\n"
		var err error
		if passthrough {
			err = attempt.handleStreamResponsePassthroughV2(context.Background(), sseTestResponse(body), model.PassthroughConfig{})
		} else {
			err = attempt.handleStreamResponseV2(context.Background(), sseTestResponse(body))
		}
		var responseErr *model.ResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != 429 || recorder.Body.Len() != 0 {
			t.Fatalf("named SSE error lost: err=%v body=%q", err, recorder.Body.String())
		}
	}
}

func TestUpstreamStreamPreambleAndLegitimateContent(t *testing.T) {
	for _, test := range []struct {
		body    string
		content bool
	}{
		{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`, false},
		{`{"type":"message_delta","usage":{"output_tokens":12}}`, false},
		{`{"type":"message_delta","delta":{},"usage":{"output_tokens":12}}`, false},
		{`{"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":12}}`, false},
		{`{"type":"message_delta","delta":{"stop_reason":""},"usage":{"output_tokens":12}}`, false},
		{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`, false},
		{`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":12}}`, false},
		{`[DONE]`, false},
		{`{"type":"message_stop"}`, false},
		{`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, false},
		{`{"candidates":[{"finishReason":"STOP"}]}`, false},
		{`{"type":"content_block_delta","delta":{"type":"signature_delta","signature":"opaque-signature"}}`, false},
		{`{"type":"response.output_text.delta","delta":""}`, false},
		{`{"type":"response.output_text.delta","delta":" \n\t"}`, false},
		{`{"type":"response.reasoning_summary_text.delta","delta":" \n"}`, false},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`, false},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"message","id":"m","content":[]}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","id":"r","summary":[]}}`, false},
		{`{"type":"response.output_text.done","text":""}`, false},
		{`{"type":"response.output_item.added","item":{}}`, false},
		{`{"type":"upstream.keepalive","usage":{"output_tokens":999}}`, false},
		{`{"type":"content_block_start","content_block":{}}`, false},
		{`{"candidates":[]}`, false},
		{`{"candidates":[{"content":{"parts":[]}}]}`, false},
		{`{"choices":[{"delta":{},"finish_reason":""}]}`, false},
		{`{"type":"content_block_delta","delta":{"type":"text_delta","text":""}}`, false},
		{`{"type":"content_block_start","content_block":{"type":"text","text":""}}`, false},
		{`{"type":"content_block_start","content_block":{"type":"tool_use","id":"tool_1","name":"search","input":{}}}`, true},
		{`{"choices":[{"delta":{"tool_calls":[{"id":"tool_1","type":"function","function":{"name":"search","arguments":"{}"}}]}}]}`, true},
		{`{"choices":[{"delta":{"refusal":"cannot comply"}}]}`, true},
		{`{"choices":[{"delta":{"reasoning":"Thinking"}}]}`, true},
		{`{"type":"content_block_start","content_block":{"type":"thinking","thinking":"Thinking"}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":"hello"}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"refusal","refusal":"cannot comply"}}`, true},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":"Thinking"}}`, true},
		{`{"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":"Thinking"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"message","content":[{"type":"output_text","text":"hello"}]}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"Thinking"}]}}`, true},
		{`{"type":"response.output_text.delta","delta":"rate limit exceeded"}`, true},
		{`{"type":"response.output_item.added","item":{"type":"function_call","id":"tool_1","name":"search"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"function_call_output","id":"tool_1","output":"ok"}}`, true},
		{`{"type":"response.web_search_call.in_progress","item_id":"ws_1","output_index":0}`, true},
		{`{"type":"response.web_search_call.searching","item_id":"ws_1"}`, true},
		{`{"type":"response.web_search_call.completed","item_id":"ws_1"}`, true},
		{`{"type":"response.web_search_call.searching"}`, false},
		{`{"type":"response.file_search_call.searching","item_id":"fs_1"}`, true},
		{`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","action":{"type":"open_page","url":"https://example.org/"}}}`, true},
		{`{"type":"response.completed","response":{"output":[{"type":"file_search_call","id":"fs_1"}]}}`, true},
		{`{"type":"response.function_call_arguments.delta","delta":"{}"}`, true},
		{`{"type":"response.output_audio.delta","delta":"encoded-audio"}`, true},
		{`{"type":"response.reasoning_summary_text.delta","delta":"Thinking"}`, true},
		{`{"type":"response.completed","response":{"status":"completed"}}`, false},
		{`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}`, true},
		{`{"type":"response.output_text.done","text":"hello"}`, true},
		{`{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`, true},
		{`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{}}}]}}]}`, true},
	} {
		if got := streamEventHasContent([]byte(test.body), ""); got != test.content {
			t.Errorf("content=%t expected %t: %s", got, test.content, test.body)
		}
	}
}

func TestResponsesSearchProgressReleasesPreamble(t *testing.T) {
	for _, framed := range []bool{false, true} {
		encode := func(s string) []byte {
			if framed {
				return []byte("data: " + s + "\n\n")
			}
			return []byte(s)
		}
		transform := guardedStreamTransform(nil, framed)
		preamble := encode(`{"type":"response.created","response":{"id":"resp_1"}}`)
		out, err := transform(t.Context(), preamble)
		if err != nil || len(out) != 0 {
			t.Fatalf("premature response: %q %v", out, err)
		}
		search := encode(`{"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`)
		out, err = transform(t.Context(), search)
		if err != nil || string(out) != string(preamble)+string(search) {
			t.Fatalf("search progress was delayed or changed: %q %v", out, err)
		}
	}
}

func TestResponsesPreambleErrorRemainsUnwritten(t *testing.T) {
	for _, framed := range []bool{false, true} {
		t.Run(fmt.Sprint(framed), func(t *testing.T) {
			guard := guardedStreamTransform(nil, framed)
			encode := func(payload string) []byte {
				if framed {
					return []byte("data: " + payload + "\n\n")
				}
				return []byte(payload)
			}
			for _, payload := range []string{
				`{"type":"response.created","response":{"id":"bad","output":[]}}`,
				`{"type":"response.output_item.added","item":{"type":"reasoning","id":"reasoning_1"}}`,
				`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`,
				`{"type":"response.reasoning_summary_text.done","text":""}`,
				`{"type":"response.custom_keepalive"}`,
			} {
				output, err := guard(context.Background(), encode(payload))
				if err != nil || len(output) != 0 {
					t.Fatalf("metadata committed the response: output=%q err=%v", output, err)
				}
			}
			output, err := guard(context.Background(), encode(`{"type":"response.failed","response":{"status":"failed","error":{"code":"upstream_error","message":"Upstream request failed"}}}`))
			var upstreamErr *model.ResponseError
			if len(output) != 0 || !errors.As(err, &upstreamErr) || upstreamErr.StatusCode != 502 {
				t.Fatalf("expected unwritten retryable error, got output=%q err=%v", output, err)
			}
		})
	}
}

func TestUpstreamErrorFailoverAndAccounting(t *testing.T) {
	for _, mode := range []struct{ streaming, partial, usageOnly, convert, metadataOnly, emptyFinish bool }{{false, false, false, false, false, false}, {true, false, false, false, false, false}, {true, true, false, false, false, false}, {true, false, true, false, false, false}, {true, false, true, true, false, false}, {true, false, true, false, true, false}, {true, false, true, true, true, false}, {true, false, true, false, false, true}, {true, false, true, true, false, true}} {
		streaming, partial := mode.streaming, mode.partial
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/partial=%t/usage=%t/convert=%t/metadata=%t/emptyFinish=%t/fallback=%t", streaming, partial, mode.usageOnly, mode.convert, mode.metadataOnly, mode.emptyFinish, fallback), func(t *testing.T) {
				ctx := setupRelayTestDB(t)

				var firstHits, secondHits atomic.Int32
				first := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					firstHits.Add(1)
					if streaming {
						writer.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(writer, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"bad\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":999}}}\n\n")
						writer.(http.Flusher).Flush()
						if mode.usageOnly {
							if mode.emptyFinish {
								_, _ = io.WriteString(writer, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"opaque\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":999}}\n\n")
								writer.(http.Flusher).Flush()
							}
							if mode.metadataOnly {
								_, _ = io.WriteString(writer, "event: upstream.keepalive\ndata: {\"type\":\"upstream.keepalive\"}\n\n")
								writer.(http.Flusher).Flush()
							}
							_, _ = io.WriteString(writer, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":null},\"usage\":{\"output_tokens\":999}}\n\n")
							writer.(http.Flusher).Flush()
							_, _ = io.WriteString(writer, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"upstream_error\",\"message\":\"Upstream request failed\"}}\n\n")
							return
						}
						if partial {
							_, _ = io.WriteString(writer, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial-output\"}}\n\n")
							_, _ = io.WriteString(writer, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":999}}\n\n")
							writer.(http.Flusher).Flush()
						}
						_, _ = io.WriteString(writer, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"rate limit exceeded\"}}\n\n")
					} else {
						writer.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(writer, `{"error":{"message":"rate limit exceeded"},"usage":{"input_tokens":999}}`)
					}
				}))
				defer first.Close()
				second := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					secondHits.Add(1)
					if streaming {
						writer.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(writer, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"good\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"gpt-4o-mini\",\"content\":[],\"usage\":{\"input_tokens\":3}}}\n\n"+
							"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"fallback-ok\"}}\n\n"+
							"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+"data: {\"type\":\"message_stop\"}\n\n")
					} else {
						writer.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(writer, `{"id":"good","type":"message","role":"assistant","model":"gpt-4o-mini","content":[{"type":"text","text":"fallback-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
					}
				}))
				defer second.Close()
				group := &dbmodel.Group{Name: "guard-failover", Mode: dbmodel.GroupModeFailover}
				if err := op.GroupCreate(group, ctx); err != nil {
					t.Fatal(err)
				}
				var channels []*dbmodel.Channel
				for index, server := range []*httptest.Server{first, second} {
					if index == 1 && !fallback {
						break
					}
					channel := &dbmodel.Channel{Name: fmt.Sprint("guard-channel-", index), Type: outbound.OutboundTypeAnthropic, Enabled: true, BaseUrls: []dbmodel.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []dbmodel.ChannelKey{{Enabled: true, ChannelKey: "test-key"}}, Model: "gpt-4o-mini"}
					if err := op.ChannelCreate(channel, ctx); err != nil {
						t.Fatal(err)
					}
					channels = append(channels, channel)
					if err := op.GroupItemAdd(&dbmodel.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "gpt-4o-mini", Priority: index + 1, Weight: 1}, ctx); err != nil {
						t.Fatal(err)
					}
				}
				recorder := httptest.NewRecorder()
				client, _ := gin.CreateTestContext(recorder)
				client.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"guard-failover","max_tokens":64,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, streaming)))
				client.Request.Header.Set("Content-Type", "application/json")
				inType := inbound.InboundTypeAnthropic
				if mode.convert {
					inType = inbound.InboundTypeOpenAIChat
				}
				Handler(inType, client)
				if firstHits.Load() != 1 {
					t.Fatalf("first hits=%d", firstHits.Load())
				}
				stats := op.StatsAPIKeyGet(0)
				expectedStatus := 429
				if mode.usageOnly {
					expectedStatus = 502
				}
				if partial {
					if secondHits.Load() != 0 || !strings.Contains(recorder.Body.String(), "event: error") || stats.RequestSuccess != 0 || stats.RequestFailed != 1 || stats.InputToken != 0 || stats.OutputToken != 0 || stats.InputCost != 0 || stats.OutputCost != 0 {
						t.Fatalf("partial failure hidden or billed: %s stats=%+v", recorder.Body.String(), stats)
					}
				} else if fallback {
					if secondHits.Load() != 1 || !strings.Contains(recorder.Body.String(), "fallback-ok") || strings.Contains(recorder.Body.String(), "999") {
						t.Fatalf("failover failed: %s", recorder.Body.String())
					}
					if stats.InputToken != 3 || stats.OutputToken != 2 || math.Abs(stats.InputCost-3*0.15e-6) > 1e-14 || math.Abs(stats.OutputCost-2*0.60e-6) > 1e-14 || stats.RequestSuccess != 1 {
						t.Fatalf("unexpected stats: %+v", stats)
					}
				} else if recorder.Code != expectedStatus || stats.RequestFailed != 1 || stats.InputToken != 0 || stats.InputCost != 0 || stats.RequestSuccess != 0 {
					t.Fatalf("failure counted as success: status=%d stats=%+v", recorder.Code, stats)
				}
				for index, original := range channels {
					channel, err := op.ChannelGet(original.ID, ctx)
					if err != nil {
						t.Fatal(err)
					}
					expected := float64(0)
					if index == 1 && fallback && !partial {
						expected = 3*0.15e-6 + 2*0.60e-6
					}
					if math.Abs(channel.Keys[0].TotalCost-expected) > 1e-14 {
						t.Fatalf("channel %d cost=%v want=%v", index, channel.Keys[0].TotalCost, expected)
					}
				}
			})
		}
	}
}

func TestUpstreamUsageThenBadGatewayBeforeContent(t *testing.T) {
	for _, inType := range []inbound.InboundType{inbound.InboundTypeAnthropic, inbound.InboundTypeOpenAIChat} {
		t.Run(fmt.Sprint(inType), func(t *testing.T) {
			attempt, recorder := newEmptyStreamTestAttempt(t, inType, model.APIFormatAnthropicMessage, outbound.OutboundTypeAnthropic)
			body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"bad\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":999}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":null},\"usage\":{\"output_tokens\":999}}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"upstream_error\",\"message\":\"Upstream request failed\"}}\n\n"
			var err error
			if inType == inbound.InboundTypeAnthropic {
				err = attempt.handleStreamResponsePassthroughV2(context.Background(), sseTestResponse(body), model.PassthroughConfig{CollectMetrics: true})
			} else {
				err = attempt.handleStreamResponseV2(context.Background(), sseTestResponse(body))
			}
			var upstreamErr *model.ResponseError
			if !errors.As(err, &upstreamErr) || upstreamErr.StatusCode != 502 || !isRetryableStatus(upstreamErr.StatusCode) {
				t.Fatalf("expected retryable 502, got %v", err)
			}
			if err.Error() != "transform error: Request failed: Bad Gateway, error: Upstream request failed, code: upstream_error" {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			if recorder.Body.Len() != 0 || attempt.streamPayloadWritten.Load() {
				t.Fatalf("usage blocked failover: %q", recorder.Body.String())
			}
		})
	}
}

func TestUpstreamBufferedUsagePreservesSuccessfulStream(t *testing.T) {
	for _, terminalOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(terminalOnly), func(t *testing.T) {
			attempt, recorder := newEmptyStreamTestAttempt(t, inbound.InboundTypeAnthropic, model.APIFormatAnthropicMessage, outbound.OutboundTypeAnthropic)
			body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"good\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":3}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":null},\"usage\":{\"output_tokens\":1}}\n\n"
			if !terminalOnly {
				body += "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"
			}
			body += "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			err := attempt.handleStreamResponsePassthroughV2(context.Background(), sseTestResponse(body), model.PassthroughConfig{CollectMetrics: true})
			if err != nil {
				t.Fatal(err)
			}
			assertEquivalentResponseSSE(t, recorder.Body.String(), strings.ReplaceAll(body, `"model":"test-model"`, `"model":"`+attempt.requestModel+`"`))
			if attempt.metrics.Stats.InputToken != 3 || attempt.metrics.Stats.OutputToken != 2 {
				t.Fatalf("usage lost: %+v", attempt.metrics.Stats)
			}
		})
	}
}
