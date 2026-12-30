package relay

import (
	"encoding/json"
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

func TestCompactNativeDoesNotFallBackToText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"missing route", 404, "404 page not found", 404},
		{"missing checkpoint", 200, `{"object":"response.compaction","output":[]}`, 502},
		{"ignored", 200, `{"object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ordinary text"}]}]}`, 502},
		{"unsupported operation", 400, `{"error":{"message":"This model does not support responses/compact"}}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			recorder, _ := runCompactRelay(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req responsesCompactRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "gpt-4o-mini" ||
					!strings.Contains(string(req.Input), "blue notebook") || r.Header.Get("Authorization") != "Bearer source" ||
					r.URL.Path != "/v1/responses/compact" {
					t.Errorf("wrong request to %s: %+v, %v", r.URL.Path, req, err)
				}
				http.Error(w, tc.body, tc.status)
			}, "source")
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, tc.want, recorder.Code, recorder.Body.String())
			require.NotContains(t, recorder.Body.String(), "ordinary text")
			require.Empty(t, recorder.Header().Get("X-Octopus-Compact-Path"))
			require.Zero(t, op.StatsAPIKeyGet(42).RequestSuccess)
		})
	}
}

func TestCompactPreservesUpstreamFailures(t *testing.T) {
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

func TestCompactNativeKeyFailover(t *testing.T) {
	var calls atomic.Int32
	recorder, channel := runCompactRelay(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses/compact" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer backup" {
			io.WriteString(w, `{"id":"cmp_2","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"backup checkpoint"}],"usage":{"input_tokens":5,"output_tokens":1}}`)
			return
		}
		io.WriteString(w, `{"object":"response","output":[{"type":"message","content":"partial"}]}`)
	}, "first", "backup")
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	require.Equal(t, "native", recorder.Header().Get("X-Octopus-Compact-Path"))
	require.Contains(t, recorder.Body.String(), "backup checkpoint")
	require.NotContains(t, recorder.Body.String(), "partial")
	stats := op.StatsAPIKeyGet(42)
	require.EqualValues(t, 1, stats.RequestSuccess)
	require.EqualValues(t, 5, stats.InputToken)
	require.EqualValues(t, 1, stats.OutputToken)
	sticky := balancer.GetSticky(42, "public-compact", time.Minute)
	require.NotNil(t, sticky)
	require.Equal(t, channel.Keys[1].ID, sticky.ChannelKeyID)
}
