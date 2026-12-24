package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func addKeyFailoverChannel(t *testing.T, group *model.Group, serverURL string, priority int, keys ...string) *model.Channel {
	t.Helper()
	channel := &model.Channel{
		Name:     fmt.Sprintf("provider-%d", priority),
		Enabled:  true,
		Type:     outbound.OutboundTypeOpenAIResponse,
		Model:    "gpt-4o-mini",
		BaseUrls: []model.BaseUrl{{URL: serverURL + "/v1"}},
	}
	for _, key := range keys {
		channel.Keys = append(channel.Keys, model.ChannelKey{Enabled: true, ChannelKey: key})
	}
	if err := op.ChannelCreate(channel, t.Context()); err != nil {
		t.Fatal(err)
	}
	item := model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: channel.Model, Priority: priority, Weight: 1}
	if err := op.GroupItemAdd(&item, t.Context()); err != nil {
		t.Fatal(err)
	}
	return channel
}

func TestKeyFailoverOrderAndRetryRounds(t *testing.T) {
	for _, test := range []struct {
		name     string
		statuses []int
		expected []string
		retry    bool
		compact  bool
	}{
		{"next key before next channel", []int{401, 200}, []string{"a2", "a1"}, false, false},
		{"all keys before next channel", []int{429, 403, 200}, []string{"a2", "a1", "b1"}, false, false},
		{"only retry eligible keys", []int{429, 401, 503, 500, 200}, []string{"a2", "a1", "b1", "a2", "b1"}, true, false},
		{"non-retryable sticky key", []int{403, 503, 400, 200}, []string{"a2", "a1", "b1", "a1"}, true, false},
		{"compact", []int{429, 401, 503, 200}, []string{"a2", "a1", "b1", "a2"}, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := setupRelayTestDB(t)
			group := &model.Group{Name: "multi-key", Mode: model.GroupModeFailover, SessionKeepTime: 60, RetryEnabled: test.retry, MaxRetries: 2}
			if err := op.GroupCreate(group, ctx); err != nil {
				t.Fatal(err)
			}
			var lock sync.Mutex
			var actual []string
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				lock.Lock()
				defer lock.Unlock()
				actual = append(actual, strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
				if len(actual) > len(test.statuses) {
					t.Errorf("unexpected extra attempt %v", actual)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				if status := test.statuses[len(actual)-1]; status != http.StatusOK {
					http.Error(writer, "failed", status)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				if test.compact {
					io.WriteString(writer, `{"id":"cmp_ok","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
					return
				}
				io.WriteString(writer, `{"id":"resp_ok","model":"gpt-4o-mini","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`)
			}))
			defer server.Close()
			first := addKeyFailoverChannel(t, group, server.URL, 1, "a1", "a2")
			second := addKeyFailoverChannel(t, group, server.URL, 2, "b1")
			balancer.SetSticky(42, group.Name, first.ID, first.Keys[1].ID)
			recorder := httptest.NewRecorder()
			client, _ := gin.CreateTestContext(recorder)
			client.Set("api_key_id", 42)
			client.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"multi-key","input":"hi"}`))
			if test.compact {
				client.Request.URL.Path += "/compact"
				HandleResponsesCompact(client)
			} else {
				Handler(inbound.InboundTypeOpenAIResponse, client)
			}
			lock.Lock()
			defer lock.Unlock()
			if recorder.Code != 200 || !slices.Equal(actual, test.expected) {
				t.Fatalf("attempts %v, want %v, status=%d body=%s", actual, test.expected, recorder.Code, recorder.Body.String())
			}
			logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
			if err != nil || len(logs) == 0 || !logs[0].Success {
				t.Fatalf("missing successful log: %v, %v", logs, err)
			}
			keyIDs := map[string]int{"a1": first.Keys[0].ID, "a2": first.Keys[1].ID, "b1": second.Keys[0].ID}
			var logged []int
			for _, attempt := range logs[0].Attempts {
				if attempt.Status != model.AttemptSkipped {
					logged = append(logged, attempt.ChannelKeyID)
					if attempt.ChannelKeyID == keyIDs["a1"] && strings.Contains(attempt.Reason, "sticky_key=") {
						t.Fatalf("fallback key marked as sticky: %+v", attempt)
					}
				}
			}
			if len(logged) != len(actual) {
				t.Fatalf("attempt logs: %+v", logs[0].Attempts)
			}
			for index, key := range actual {
				if logged[index] != keyIDs[key] {
					t.Fatalf("key order in log: %v, calls: %v", logged, actual)
				}
			}
			winner := logged[len(logged)-1]
			if sticky := balancer.GetSticky(42, group.Name, time.Minute); sticky == nil || sticky.ChannelKeyID != winner {
				t.Fatalf("wrong sticky key: %+v, want %d", sticky, winner)
			}
			if stats := op.StatsAPIKeyGet(42); stats.RequestSuccess != 1 || stats.RequestFailed != 0 || stats.OutputToken != 2 {
				t.Fatalf("unexpected usage: %+v", stats)
			}
			for _, channel := range []*model.Channel{first, second} {
				cached, err := op.ChannelGet(channel.ID, ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range cached.Keys {
					if (key.TotalCost > 0) != (key.ID == winner) {
						t.Fatalf("key %d cost=%v, winner=%d", key.ID, key.TotalCost, winner)
					}
				}
			}
		})
	}
}

func TestKeyFailoverStreamBoundaries(t *testing.T) {
	for _, mode := range []string{"error", "timeout", "partial", "restart", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(setupRelayTestDB(t))
			defer cancel()
			group := &model.Group{Name: "stream-keys", Mode: model.GroupModeFailover, FirstTokenTimeOut: 1}
			if err := op.GroupCreate(group, ctx); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				writer.Header().Set("Content-Type", "text/event-stream")
				if request.Header.Get("Authorization") == "Bearer backup" {
					io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"ok\",\"status\":\"completed\",\"output\":[]}}\n\n")
					return
				}
				switch mode {
				case "restart":
					http.Error(writer, "previous response not found", http.StatusBadRequest)
					return
				case "canceled":
					cancel()
					return
				case "timeout":
					writer.(http.Flusher).Flush()
					select {
					case <-request.Context().Done():
					case <-time.After(3 * time.Second):
					}
					return
				case "partial":
					io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
				default:
					io.WriteString(writer, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"failed_key\"}}\n\n")
				}
				io.WriteString(writer, "data: {\"type\":\"error\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"limited\"}}\n\n")
			}))
			defer server.Close()
			addKeyFailoverChannel(t, group, server.URL, 1, "first", "backup")
			recorder := httptest.NewRecorder()
			client, _ := gin.CreateTestContext(recorder)
			client.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"stream-keys","input":"hi","stream":true}`))
			Handler(inbound.InboundTypeOpenAIResponse, client)
			body := recorder.Body.String()
			if mode == "error" || mode == "timeout" {
				if calls.Load() != 2 || !strings.Contains(body, "recovered") || strings.Contains(body, "failed_key") || strings.Contains(body, "limited") {
					t.Fatalf("expected clean recovery: calls=%d body=%s", calls.Load(), body)
				}
			} else if calls.Load() != 1 || strings.Contains(body, "recovered") {
				t.Fatalf("unexpected key switch: calls=%d body=%s", calls.Load(), body)
			}
		})
	}
}

func TestKeyFailoverWebSocket(t *testing.T) {
	for _, test := range []struct {
		name         string
		mode         string
		successKey   string
		wantAttempts int
	}{
		{"transform", "transform", "backup", 2},
		{"passthrough", "passthrough", "backup", 2},
		{"connection closed", "passthrough", "backup", 2},
		{"next channel", "passthrough", "second-channel", 3},
		{"all failed", "passthrough", "", 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(setupRelayTestDB(t), 6*time.Second)
			defer cancel()
			if err := op.SettingSetString(model.SettingKeyResponsesWSEnabled, "true"); err != nil {
				t.Fatal(err)
			}
			if err := op.SettingSetString(model.SettingKeyResponsesWSDefaultMode, test.mode); err != nil {
				t.Fatal(err)
			}
			group := &model.Group{Name: "ws-keys", Mode: model.GroupModeFailover}
			if err := op.GroupCreate(group, ctx); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				conn, err := websocket.Accept(writer, request, nil)
				if err != nil {
					t.Errorf("expected upstream WebSocket: %v", err)
					return
				}
				defer conn.CloseNow()
				if _, _, err := conn.Read(ctx); err != nil {
					t.Error(err)
					return
				}
				count := calls.Add(1)
				if request.Header.Get("Authorization") != "Bearer "+test.successKey {
					if test.name == "connection closed" {
						return
					}
					message := fmt.Sprintf(`{"type":"error","status":429,"error":{"message":"limited-%d","code":"rate_limit_exceeded"}}`, count)
					_ = conn.Write(ctx, websocket.MessageText, []byte(message))
					return
				}
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"recovered"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"success","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1}}}`))
			}))
			defer server.Close()
			channel := addKeyFailoverChannel(t, group, server.URL, 1, "first", "backup")
			fallback := addKeyFailoverChannel(t, group, server.URL, 2, "second-channel")
			raw := []byte(`{"model":"ws-keys","input":"hi","stream":true}`)
			adapter := inbound.Get(inbound.InboundTypeOpenAIResponse)
			request, err := adapter.TransformRequest(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			relay, settings, err := newWSRelayRequest(ctx, nil, adapter, 42, group.Name, request, request, nil, raw)
			if err != nil {
				t.Fatal(err)
			}
			writer := &notifyStreamWriter{header: http.Header{}}
			relay.streamWriter = writer
			result := runWSRelay(ctx, relay, settings)
			attempts := relay.iter.Attempts()
			if len(attempts) != test.wantAttempts || int(calls.Load()) != test.wantAttempts || attempts[0].ChannelKeyID != channel.Keys[0].ID || attempts[1].ChannelKeyID != channel.Keys[1].ID {
				t.Fatalf("wrong WS key order: %+v", attempts)
			}
			if len(attempts) == 3 && attempts[2].ChannelKeyID != fallback.Keys[0].ID {
				t.Fatalf("missing fallback channel: %+v", attempts)
			}
			if test.successKey == "" {
				if result.Success || result.Written || writer.Written() {
					t.Fatalf("error sent before exhausting candidates: %+v", result)
				}
				result = finalizeWSRelay(ctx, nil, relay, result)
				if !result.Written || strings.Count(writer.buf.String(), "limited-") != 1 || !strings.Contains(writer.buf.String(), "limited-3") {
					t.Fatalf("expected only the last error frame: %s", writer.buf.String())
				}
			} else if !result.Success || !strings.Contains(writer.buf.String(), "recovered") || strings.Contains(writer.buf.String(), "limited") {
				t.Fatalf("WS key failover: result=%+v calls=%d output=%s attempts=%+v", result, calls.Load(), writer.buf.String(), attempts)
			}
		})
	}
}
