package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
)

const checkpointEvent = `data: {"type":"response.output_item.done","item":{"type":"compaction","encrypted_content":"provider-checkpoint"}}` + "\n\n"
const terminalEvent = `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":27,"output_tokens":4}}}` + "\n\n"

func subscribeCompactLog(t *testing.T) func() model.RelayLog {
	t.Helper()
	ch := op.RelayLogSubscribeWithContent(false)
	t.Cleanup(func() { op.RelayLogUnsubscribe(ch) })
	return func() model.RelayLog {
		t.Helper()
		select {
		case entry := <-ch:
			require.NotNil(t, entry.Compact)
			require.Empty(t, entry.RequestContent)
			require.Empty(t, entry.ResponseContent)
			return entry
		case <-time.After(2 * time.Second):
			t.Fatal("missing compact log")
			return model.RelayLog{}
		}
	}
}

func TestCompactTimelineSeparatesHeartbeatOutputAndDelivery(t *testing.T) {
	setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(1150 * time.Millisecond)
		io.WriteString(w, checkpointEvent)
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		io.WriteString(w, terminalEvent)
	})
	setHeartbeatSettings(t, "15", "1")
	group, err := op.GroupGetEnabledMap("compact-v2", t.Context())
	require.NoError(t, err)
	_, err = op.GroupUpdate(&model.GroupUpdateRequest{ID: group.ID, FirstTokenTimeOut: intPtr(1)}, t.Context())
	require.NoError(t, err)
	require.NoError(t, op.SettingSetInt(model.SettingKeyCompactFirstOutputTimeout, 5))
	next := subscribeCompactLog(t)
	recorder := postCompactV2(compactV2Request)
	require.True(t, strings.HasPrefix(recorder.Body.String(), ":\n\n"))
	readCompactV2Item(t, recorder)
	entry := next()
	trace := entry.Compact
	require.True(t, entry.Success)
	require.Equal(t, "http_sse", trace.Transport)
	require.True(t, trace.V2 && trace.WriteStarted && trace.WriteSucceeded)
	require.Equal(t, 1, trace.HeartbeatCount)
	require.Len(t, trace.Calls, 1)
	call := trace.Calls[0]
	require.Equal(t, "native", call.Path)
	require.Equal(t, 200, call.Status)
	require.Less(t, *call.HeadersMS, *trace.FirstHeartbeatMS)
	require.Less(t, *trace.FirstHeartbeatMS, *call.FirstOutputMS)
	require.Less(t, *call.FirstOutputMS, *call.CompletedMS)
	require.LessOrEqual(t, *call.CompletedMS, *trace.DownstreamFirstOutputMS)
	require.EqualValues(t, entry.Ftut, *trace.DownstreamFirstOutputMS)
	require.Equal(t, 4, entry.OutputTokens)
}

// Exercise the original 124 s idle window without depending on a real proxy
// or making the test suite wait two minutes.
func TestCompactLongWaitDoesNotCountHeartbeatsAsOutput(t *testing.T) {
	setupRelayTestDB(t)
	setHeartbeatSettings(t, "15", "5")
	synctest.Test(t, func(t *testing.T) {
		c, recorder := newTestGinContext(t)
		stream := true
		req := &transformerModel.InternalLLMRequest{Stream: &stream}
		metrics := NewRelayMetrics(42, "demo", nil, req)
		hb := startEarlyHeartbeat(c, true)
		defer hb.Stop()
		metrics.startCompact(true, "http_sse", hb)
		trace := metrics.compact
		trace.beginCall("native", "")
		trace.headers(200)
		ra := &relayAttempt{relayRequest: &relayRequest{internalRequest: req}, firstTokenTimeOutSec: 130}
		upstream := ra.attachFirstTokenBudget(c.Request.WithContext(hb.ctx))
		defer ra.closeFirstTokenBudget()

		time.Sleep(124 * time.Second)
		require.True(t, metrics.FirstTokenTime.IsZero())
		require.Nil(t, trace.Calls[0].FirstOutputMS)
		require.NoError(t, upstream.Context().Err())
		// The first useful item stops the timer. The result is delivered
		// only after the final response arrives, past the original deadline.
		ra.stopFirstTokenTimer()
		trace.firstOutput()
		time.Sleep(10 * time.Second)
		require.NoError(t, upstream.Context().Err())
		trace.completed(true)
		hb.Hand()
		_, err := metrics.writeCompact(c.Request.Context(), c.Writer, []byte(terminalEvent))
		require.NoError(t, err)
		trace.finish(c.Request.Context(), nil)
		require.Equal(t, 9, trace.HeartbeatCount)
		require.Equal(t, strings.Repeat(":\n\n", 9)+terminalEvent, recorder.Body.String())
		require.EqualValues(t, 5000, *trace.FirstHeartbeatMS)
		require.EqualValues(t, 124000, *trace.Calls[0].FirstOutputMS)
		require.EqualValues(t, 134000, *trace.DownstreamFirstOutputMS)
		require.Equal(t, 134*time.Second, metrics.FirstTokenTime.Sub(metrics.StartTime))
	})
}

func TestCompactFirstOutputTimeoutAfterHeartbeat(t *testing.T) {
	setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.in_progress\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("upstream request was not canceled")
		}
	})
	setHeartbeatSettings(t, "15", "1")
	group, err := op.GroupGetEnabledMap("compact-v2", t.Context())
	require.NoError(t, err)
	_, err = op.GroupUpdate(&model.GroupUpdateRequest{ID: group.ID, FirstTokenTimeOut: intPtr(2)}, t.Context())
	require.NoError(t, err)
	next := subscribeCompactLog(t)
	recorder := postCompactV2(compactV2Request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), ":\n\nevent: error\n")
	entry := next()
	require.False(t, entry.Success)
	require.Equal(t, "first_token_timeout", entry.Compact.Failure)
	require.Equal(t, "waiting_for_output", entry.Compact.Stage)
	require.Equal(t, 1, entry.Compact.HeartbeatCount)
	require.Nil(t, entry.Compact.Calls[0].FirstOutputMS)
	require.Zero(t, entry.Ftut)
}

func TestCompactCanceledWhileWaitingForCompletion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, checkpointEvent)
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("upstream continued after cancellation")
		}
	})
	next := subscribeCompactLog(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(compactV2Request))
	Handler(inbound.InboundTypeOpenAIResponse, c)
	entry := next()
	require.False(t, entry.Success)
	require.Equal(t, channel.ID, entry.ChannelId)
	require.Equal(t, model.AttemptSkipped, entry.Attempts[0].Status)
	require.Equal(t, "downstream_canceled", entry.Compact.Failure)
	require.Equal(t, "waiting_for_completion", entry.Compact.Stage)
	require.NotNil(t, entry.Compact.Calls[0].FirstOutputMS)
	require.Nil(t, entry.Compact.Calls[0].CompletedMS)
	require.False(t, entry.Compact.WriteStarted)
	require.Zero(t, entry.Ftut)
	require.Empty(t, recorder.Body.String())
	require.Zero(t, op.StatsChannelGet(channel.ID).RequestFailed)
}

type brokenCompactWriter struct {
	*httptest.ResponseRecorder
	mode string
}

func (w *brokenCompactWriter) Write(data []byte) (int, error) {
	switch w.mode {
	case "zero":
		return 0, io.ErrClosedPipe
	case "partial":
		return w.ResponseRecorder.Write(data[:len(data)/2])
	default:
		return w.ResponseRecorder.Write(data)
	}
}

func (w *brokenCompactWriter) FlushError() error { return io.ErrClosedPipe }

func TestCompactHeartbeatFailureStopsStalledUpstream(t *testing.T) {
	channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			t.Error("failed heartbeat did not interrupt the upstream read")
		}
	})
	setHeartbeatSettings(t, "15", "1")
	next := subscribeCompactLog(t)
	writer := &brokenCompactWriter{httptest.NewRecorder(), "zero"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(compactV2Request))
	Handler(inbound.InboundTypeOpenAIResponse, c)
	entry := next()
	require.False(t, entry.Success)
	require.Equal(t, "downstream_write_failed", entry.Compact.Failure)
	require.Equal(t, "waiting_for_output", entry.Compact.Stage)
	require.False(t, entry.Compact.WriteStarted)
	require.Zero(t, entry.Compact.HeartbeatCount)
	require.Nil(t, entry.Compact.FirstHeartbeatMS)
	require.Zero(t, op.StatsChannelGet(channel.ID).RequestFailed)
}

func TestCompactUpstreamStopsBeforeTerminalSnapshot(t *testing.T) {
	for _, tc := range []struct{ event, failure string }{
		{"response.cancelled", "upstream_canceled"},
		{"response.canceled", "upstream_canceled"},
		{"response.incomplete", "upstream_incomplete"},
		{"", "upstream_incomplete"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, checkpointEvent)
				if tc.event != "" {
					io.WriteString(w, "data: {\"type\":\""+tc.event+"\"}\n\n")
				}
			})
			next := subscribeCompactLog(t)
			result := postCompactV2(compactV2Request)
			require.Equal(t, http.StatusBadGateway, result.Code)
			require.NotContains(t, result.Body.String(), "provider-checkpoint")
			entry := next()
			require.False(t, entry.Success)
			require.Equal(t, tc.failure, entry.Compact.Failure)
			require.Nil(t, entry.Compact.Calls[0].CompletedMS)
			require.False(t, entry.Compact.WriteStarted)
		})
	}
}

func TestCompactWriteFailureNeverRetriesOrPenalizesChannel(t *testing.T) {
	for _, endpoint := range []string{"/v1/responses", "/v1/responses/compact"} {
		for _, mode := range []string{"zero", "partial", "flush"} {
			t.Run(endpoint+"/"+mode, func(t *testing.T) {
				var calls atomic.Int32
				channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"object":"response.compaction","status":"completed","output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":100,"output_tokens":8}}`)
				})
				group, err := op.GroupGetEnabledMap("compact-v2", t.Context())
				require.NoError(t, err)
				addKeyFailoverChannel(t, &group, strings.TrimSuffix(channel.GetBaseUrl(), "/v1"), 2, "backup")
				next := subscribeCompactLog(t)
				writer := &brokenCompactWriter{httptest.NewRecorder(), mode}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(compactV2Request))
				if endpoint == "/v1/responses" {
					Handler(inbound.InboundTypeOpenAIResponse, c)
				} else {
					HandleResponsesCompact(c)
				}
				entry := next()
				require.EqualValues(t, 1, calls.Load())
				require.False(t, entry.Success)
				require.Equal(t, "downstream_write_failed", entry.Compact.Failure)
				require.NotNil(t, entry.Compact.Calls[0].CompletedMS)
				require.True(t, entry.Compact.WriteStarted)
				require.False(t, entry.Compact.WriteSucceeded)
				require.Equal(t, mode == "zero", entry.Compact.DownstreamFirstOutputMS == nil)
				require.NotContains(t, writer.Body.String(), "channel failed")
				require.Len(t, entry.Attempts, 1)
				require.Equal(t, model.AttemptSkipped, entry.Attempts[0].Status)
				stats := op.StatsChannelGet(channel.ID)
				require.Zero(t, stats.RequestFailed)
				require.Zero(t, stats.RequestSuccess)
			})
		}
	}
}

func TestCompactFailureSource(t *testing.T) {
	deadline, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for _, tc := range []struct {
		ctx  context.Context
		err  error
		want string
	}{
		{deadline, context.DeadlineExceeded, "downstream_deadline"},
		{t.Context(), context.Canceled, "unknown_cancellation"},
		{t.Context(), errFirstTokenTimeout, "first_token_timeout"},
		{t.Context(), errRequestTimeout, "request_timeout"},
		{t.Context(), errLocalRelayBudgetExceeded, "local_budget_exceeded"},
		{t.Context(), errCompactIncomplete, "upstream_incomplete"},
		{t.Context(), errCompactCanceled, "upstream_canceled"},
		{deadline, errors.Join(errDownstreamWrite, context.Canceled), "downstream_write_failed"},
	} {
		var trace compactTrace
		trace.finish(tc.ctx, tc.err)
		require.Equal(t, tc.want, trace.Failure)
	}
}
