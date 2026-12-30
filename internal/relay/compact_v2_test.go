package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmaxmax/go-sse"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
)

const compactV2Request = `{"model":"compact-v2","stream":true,"store":false,"instructions":"Use English.","input":[{"role":"user","content":"Remember the notebook is blue."},{"type":"compaction_trigger"}]}`
const compactV2Answer = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Notebook color: blue."}]}`

func setupCompactV2(t *testing.T, handler http.HandlerFunc) *model.Channel {
	t.Helper()
	t.Chdir(t.TempDir())
	ctx := setupRelayTestDB(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	group := &model.Group{Name: "compact-v2", Mode: model.GroupModeFailover}
	require.NoError(t, op.GroupCreate(group, ctx))
	return addKeyFailoverChannel(t, group, server.URL, 1, "source")
}

func postCompactV2(body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 42)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	c.Request.Header.Set("X-Codex-Beta-Features", "other,remote_compaction_v2")
	Handler(inbound.InboundTypeOpenAIResponse, c)
	return recorder
}

func writeCompactV2Events(w http.ResponseWriter, item string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: "+`{"type":"response.output_item.done","output_index":0,"item":%s}`+"\n\n", item)
	fmt.Fprintf(w, "data: "+`{"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-4o-mini","status":"completed","output":[%s],"usage":{"input_tokens":27,"output_tokens":4,"total_tokens":31}}}`+"\n\n", item)
}

// Codex consumes item.done. Both that event and the final snapshot must
// carry the same single checkpoint, even when the upstream sent both.
func readCompactV2Item(t *testing.T, recorder *httptest.ResponseRecorder) json.RawMessage {
	t.Helper()
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	var item json.RawMessage
	completed := false
	for event, err := range sse.Read(strings.NewReader(recorder.Body.String()), nil) {
		require.NoError(t, err)
		if event.Data == "[DONE]" || event.Data == "" {
			continue
		}
		var frame struct {
			Type     string
			Item     json.RawMessage
			Response responsesCompactResponse
		}
		require.NoError(t, json.Unmarshal([]byte(event.Data), &frame))
		switch frame.Type {
		case "response.output_item.done":
			require.Empty(t, item)
			require.False(t, completed)
			item = frame.Item
		case "response.completed":
			require.False(t, completed)
			require.NotEmpty(t, frame.Response.ID)
			require.Equal(t, "compact-v2", frame.Response.Model)
			require.Len(t, frame.Response.Output, 1)
			require.JSONEq(t, string(item), string(frame.Response.Output[0]))
			require.True(t, frame.Response.hasCompaction())
			completed = true
		}
	}
	require.True(t, completed, recorder.Body.String())
	return item
}

func TestCompactV2Native(t *testing.T) {
	const native = `{"type":"compaction","id":"cmp_1","encrypted_content":"provider-checkpoint"}`
	var calls atomic.Int32
	setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		assert.Contains(t, string(body), "compaction_trigger")
		assert.Equal(t, "/v1/responses", r.URL.Path)
		writeCompactV2Events(w, native)
	})
	require.JSONEq(t, native, string(readCompactV2Item(t, postCompactV2(compactV2Request))))
	require.EqualValues(t, 1, calls.Load())
}

func TestCompactV2RequiresActualTrigger(t *testing.T) {
	var calls atomic.Int32
	setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeCompactV2Events(w, compactV2Answer)
	})
	response := postCompactV2(`{"model":"compact-v2","stream":true,"input":[{"role":"user","content":"What is a compaction_trigger?"}]}`)
	require.Equal(t, 200, response.Code)
	require.Contains(t, response.Body.String(), "Notebook color: blue.")
	require.NotContains(t, response.Body.String(), "encrypted_content")
	require.EqualValues(t, 1, calls.Load())
}

func TestCompactV2NoSummaryFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"unsupported", http.StatusBadRequest},
		{"ignored", http.StatusBadGateway},
		{"empty completed response", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "/v1/responses", r.URL.Path)
				assert.Equal(t, "Bearer source", r.Header.Get("Authorization"))
				assert.Contains(t, string(body), "gpt-4o-mini")
				assert.Contains(t, string(body), "compaction_trigger")
				assert.Contains(t, string(body), "Use English.")
				beta := r.Header.Get("X-Codex-Beta-Features")
				assert.Equal(t, 1, strings.Count(beta, "remote_compaction_v2"))
				assert.Contains(t, beta, "other")
				switch tc.name {
				case "unsupported":
					http.Error(w, `{"error":{"message":"unknown variant compaction_trigger"}}`, 400)
				case "empty completed response":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_ignored","status":"completed","output":[]}}`+"\n\n")
				default:
					writeCompactV2Events(w, compactV2Answer)
				}
			})
			nextLog := subscribeCompactLog(t)
			for attempt := 1; attempt <= 2; attempt++ {
				response := postCompactV2(compactV2Request)
				require.Equal(t, tc.want, response.Code, response.Body.String())
				require.NotContains(t, response.Body.String(), "Notebook color:")
				require.EqualValues(t, attempt, calls.Load())
				entry := nextLog()
				require.False(t, entry.Success)
				require.Len(t, entry.Compact.Calls, 1)
				require.Equal(t, "native", entry.Compact.Calls[0].Path)
				require.Empty(t, entry.Compact.Calls[0].Reason)
				if tc.name == "unsupported" {
					require.Nil(t, entry.Compact.Calls[0].CompletedMS)
				} else {
					require.NotNil(t, entry.Compact.Calls[0].CompletedMS)
				}
			}
			_, err := os.Stat("data/compact.key")
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestCompactV2ChainedGatewaysForwardOpaqueCheckpoint(t *testing.T) {
	const checkpoint = `{"type":"compaction","id":"cmp_inner","encrypted_content":"octopus.compact.v1.QUJD","extra":9007199254740993}`
	var calls atomic.Int32
	outer := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer source", r.Header.Get("Authorization"))
		inner, _ := gin.CreateTestContext(w)
		inner.Set("api_key_id", 93)
		inner.Request = r
		Handler(inbound.InboundTypeOpenAIResponse, inner)
	})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
		var req responsesCompactRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "gpt-4o-mini", req.Model)
		switch calls.Add(1) {
		case 1:
			assert.Contains(t, string(req.Input), "compaction_trigger")
			writeCompactV2Events(w, checkpoint)
		case 2:
			assert.JSONEq(t, fmt.Sprintf(`[%s,{"role":"user","content":"What color?"}]`, checkpoint), string(req.Input))
			writeCompactV2Events(w, compactV2Answer)
		default:
			t.Error("unexpected upstream request")
			w.WriteHeader(500)
		}
	}))
	defer provider.Close()
	innerGroup := &model.Group{Name: outer.Model, Mode: model.GroupModeFailover}
	require.NoError(t, op.GroupCreate(innerGroup, t.Context()))
	addKeyFailoverChannel(t, innerGroup, provider.URL, 2, "provider-key")

	response := postCompactV2(compactV2Request)
	item := readCompactV2Item(t, response)
	require.JSONEq(t, checkpoint, string(item))
	require.Equal(t, "native", response.Header().Get("X-Octopus-Compact-Path"))
	stats := op.StatsAPIKeyGet(42)
	require.EqualValues(t, 1, stats.RequestSuccess)
	require.EqualValues(t, 27, stats.InputToken)
	require.EqualValues(t, 4, stats.OutputToken)
	require.EqualValues(t, 1, op.StatsAPIKeyGet(93).RequestSuccess)

	next := fmt.Sprintf(`{"model":"compact-v2","stream":true,"input":[%s,{"role":"user","content":"What color?"}]}`, item)
	replay := postCompactV2(next)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	require.Contains(t, replay.Body.String(), "Notebook color: blue.")
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, op.StatsAPIKeyGet(93).RequestSuccess)
	_, err := os.Stat("data/compact.key")
	require.ErrorIs(t, err, os.ErrNotExist)
}
