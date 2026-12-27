package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/balancer"
)

func runCompactRelay(t *testing.T, handler http.HandlerFunc, keys ...string) (*httptest.ResponseRecorder, *model.Channel) {
	t.Helper()
	t.Chdir(t.TempDir())
	ctx := setupRelayTestDB(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	group := &model.Group{Name: "public-compact", Mode: model.GroupModeFailover, SessionKeepTime: 60}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatal(err)
	}
	channel := addKeyFailoverChannel(t, group, server.URL, 1, keys...)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 42)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(
		`{"model":"public-compact","input":[{"role":"user","content":"Remember the blue notebook."}]}`))
	c.Request.Header.Set("Authorization", "Bearer downstream")
	HandleResponsesCompact(c)
	return recorder, channel
}

func TestCompactFallbackSummary(t *testing.T) {
	const summary = `{"id":"resp_1","object":"response","model":"gpt-4o-mini","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Notebook is blue."}]}],"usage":{"input_tokens":27,"output_tokens":4,"total_tokens":31}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		stream bool
	}{
		{"missing route", 404, "404 page not found", false},
		{"missing checkpoint", 200, `{"object":"response.compaction","output":[]}`, false},
		{"unsupported operation", 400, `{"error":{"message":"This model does not support responses/compact"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			recorder, channel := runCompactRelay(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model        string
					Input        json.RawMessage
					Instructions string
					Stream       bool
					Store        *bool
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "gpt-4o-mini" ||
					!strings.Contains(string(req.Input), "blue notebook") || r.Header.Get("Authorization") != "Bearer source" {
					t.Errorf("wrong request to %s: %+v, %v", r.URL.Path, req, err)
				}
				if calls.Add(1) == 1 {
					if r.URL.Path != "/v1/responses/compact" {
						t.Errorf("first endpoint = %s", r.URL.Path)
					}
					http.Error(w, tc.body, tc.status)
					return
				}
				if r.URL.Path != "/v1/responses" || !req.Stream || req.Store == nil || *req.Store || req.Instructions == "" {
					t.Errorf("wrong summary request: %s %+v", r.URL.Path, req)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", summary)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, summary)
			}, "source")

			var result responsesCompactResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || recorder.Code != 200 || calls.Load() != 2 ||
				!strings.HasPrefix(recorder.Header().Get("Content-Type"), "application/json") ||
				result.Object != "response.compaction" || (result.Model != "" && result.Model != "public-compact") ||
				result.Usage == nil || !result.hasCompaction() {
				t.Fatalf("calls=%d status=%d body=%s err=%v", calls.Load(), recorder.Code, recorder.Body, err)
			}
			require.Equal(t, "summary", recorder.Header().Get("X-Octopus-Compact-Path"))
			require.NotContains(t, recorder.Body.String(), "Notebook is blue.")
			replay, err := json.Marshal(map[string]any{"input": result.Output})
			require.NoError(t, err)
			restored, err := restoreCompactInput(replay, 42, "public-compact")
			require.NoError(t, err)
			require.Contains(t, string(restored), "Notebook is blue.")
			require.NotContains(t, string(restored), "encrypted_content")
			if stats := op.StatsAPIKeyGet(42); stats.RequestSuccess != 1 || stats.RequestFailed != 0 || stats.InputToken != 27 || stats.OutputToken != 4 {
				t.Fatalf("summary usage counted incorrectly: %+v", stats)
			}
			if sticky := balancer.GetSticky(42, "public-compact", time.Minute); sticky == nil || sticky.ChannelKeyID != channel.Keys[0].ID {
				t.Fatalf("missing sticky key: %+v", sticky)
			}
		})
	}
}

func TestCompactFallbackPreservesUpstreamFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{400, `{"error":{"message":"invalid compact input"}}`},
		{401, "unauthorized"},
		{404, `{"error":{"code":"model_not_found","message":"Model not found"}}`},
		{429, "rate limited"},
		{503, "service unavailable"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var calls atomic.Int32
			recorder, _ := runCompactRelay(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "7")
				http.Error(w, tc.body, tc.status)
			}, "source")
			if calls.Load() != 1 || recorder.Code != tc.status || (tc.status == 429 && recorder.Header().Get("Retry-After") != "7") {
				t.Fatalf("calls=%d status=%d headers=%v", calls.Load(), recorder.Code, recorder.Header())
			}
		})
	}
}

func TestCompactFallbackDiscardsIncompleteSummaryBeforeKeyFailover(t *testing.T) {
	var calls atomic.Int32
	recorder, _ := runCompactRelay(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer backup" && r.URL.Path == "/v1/responses" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"resp_2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"backup summary"}]}],"usage":{"input_tokens":5,"output_tokens":1}}`)
			return
		}
		if r.URL.Path == "/v1/responses/compact" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\ndata: [DONE]\n\n")
	}, "first", "backup")
	require.EqualValues(t, 3, calls.Load())
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	var result responsesCompactResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	replay, err := json.Marshal(map[string]any{"input": result.Output})
	require.NoError(t, err)
	restored, err := restoreCompactInput(replay, 42, "public-compact")
	require.NoError(t, err)
	require.Contains(t, string(restored), "backup summary")
	require.NotContains(t, string(restored), "partial")
}
