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
	"testing/synctest"
	"time"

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
	require.NotContains(t, response.Body.String(), compactEnvelopePrefix)
	require.EqualValues(t, 1, calls.Load())
}

func TestCompactV2SummaryRoundTrip(t *testing.T) {
	for _, reason := range []string{"unsupported", "ignored", "empty completed response"} {
		t.Run(reason, func(t *testing.T) {
			var calls atomic.Int32
			setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				assert.Equal(t, "/v1/responses", r.URL.Path)
				assert.Equal(t, "Bearer source", r.Header.Get("Authorization"))
				assert.Contains(t, string(body), "gpt-4o-mini")
				beta := r.Header.Get("X-Codex-Beta-Features")
				switch calls.Add(1) {
				case 1:
					assert.Contains(t, string(body), "compaction_trigger")
					assert.Equal(t, 1, strings.Count(beta, "remote_compaction_v2"))
					if reason == "unsupported" {
						http.Error(w, `{"error":{"message":"unknown variant compaction_trigger"}}`, 400)
					} else if reason == "empty completed response" {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_ignored","status":"completed","output":[]}}`+"\n\n")
					} else {
						writeCompactV2Events(w, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"wrong answer"}]}`)
					}
				case 2:
					assert.NotContains(t, string(body), "compaction_trigger")
					assert.Contains(t, string(body), "Remember the notebook")
					assert.Contains(t, string(body), "Use English.")
					assert.Contains(t, beta, "other")
					assert.NotContains(t, beta, "remote_compaction_v2")
					writeCompactV2Events(w, compactV2Answer)
				case 3:
					assert.NotContains(t, string(body), "previous_response_id")
					assert.NotContains(t, string(body), "encrypted_content")
					assert.Contains(t, string(body), "Notebook color: blue.")
					assert.Contains(t, string(body), "What color?")
					writeCompactV2Events(w, compactV2Answer)
				default:
					t.Errorf("unexpected call: %s", body)
					w.WriteHeader(500)
				}
			})
			nextLog := subscribeCompactLog(t)
			response := postCompactV2(compactV2Request)
			item := readCompactV2Item(t, response)
			trace := nextLog().Compact
			require.Len(t, trace.Calls, 2)
			require.Equal(t, "native", trace.Calls[0].Path)
			require.Equal(t, "summary", trace.Calls[1].Path)
			if reason == "unsupported" {
				require.Equal(t, "unsupported", trace.Calls[1].Reason)
				require.Nil(t, trace.Calls[0].CompletedMS)
			} else {
				require.Equal(t, "no_compaction", trace.Calls[1].Reason)
				require.NotNil(t, trace.Calls[0].CompletedMS)
			}
			require.NotNil(t, trace.Calls[1].FirstOutputMS)
			require.Contains(t, string(item), compactEnvelopePrefix)
			require.NotContains(t, response.Body.String(), "wrong answer")
			require.NotContains(t, response.Body.String(), "Notebook color:")
			require.EqualValues(t, 2, calls.Load())
			stats := op.StatsAPIKeyGet(42)
			require.EqualValues(t, 1, stats.RequestSuccess)
			require.EqualValues(t, 27, stats.InputToken)
			require.EqualValues(t, 4, stats.OutputToken)

			next := fmt.Sprintf(`{"model":"compact-v2","stream":true,"previous_response_id":"resp_1","input":[%s,{"role":"user","content":"What color?"}]}`, item)
			replay := postCompactV2(next)
			require.Equal(t, 200, replay.Code, replay.Body.String())
			require.Contains(t, replay.Body.String(), "Notebook color: blue.")
			require.EqualValues(t, 3, calls.Load())
		})
	}
}

func TestCompactV2ModesAndCapabilityCache(t *testing.T) {
	var native, summary atomic.Int32
	channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "compaction_trigger") {
			native.Add(1)
			http.Error(w, "unsupported compaction_trigger", 400)
			return
		}
		summary.Add(1)
		writeCompactV2Events(w, compactV2Answer)
	})
	run := func(status, wantNative, wantSummary int) {
		t.Helper()
		recorder := postCompactV2(compactV2Request)
		require.Equal(t, status, recorder.Code, recorder.Body.String())
		require.EqualValues(t, wantNative, native.Load())
		require.EqualValues(t, wantSummary, summary.Load())
	}
	run(200, 1, 1)
	run(200, 1, 2) // do not re-probe a known unsupported endpoint
	suffix := " [suffix]"
	_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, PromptSuffix: &suffix}, t.Context())
	require.NoError(t, err)
	run(200, 2, 3) // a changed channel must be checked again
	mode := model.CompactModeCompatible
	_, err = op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, CompactMode: &mode}, t.Context())
	require.NoError(t, err)
	run(200, 2, 4)
	mode = model.CompactModeNative
	_, err = op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, CompactMode: &mode}, t.Context())
	require.NoError(t, err)
	run(400, 3, 4)
}

func TestCompactV2CapabilityExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := compactCacheKey{channelID: 1, model: "expiry-test", v2: true}
		fingerprint := compactFingerprint(&model.Channel{ID: 1})
		key.remember(fingerprint, false)
		unary := key
		unary.v2 = false
		require.False(t, unary.unsupported(fingerprint))
		time.Sleep(24*time.Hour - time.Second)
		require.True(t, key.unsupported(fingerprint))
		time.Sleep(time.Second)
		require.False(t, key.unsupported(fingerprint))
	})
}
