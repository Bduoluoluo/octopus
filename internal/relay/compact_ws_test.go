package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
)

func TestCompactV2WebSocketReplay(t *testing.T) {
	var calls atomic.Int32
	ch := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		} // optional upstream WebSocket warmup
		data, _ := io.ReadAll(r.Body)
		assert.NotContains(t, string(data), compactEnvelopePrefix)
		assert.NotContains(t, string(data), "previous_response_id")
		switch calls.Add(1) {
		case 1:
			assert.Contains(t, string(data), "notebook is blue")
		case 2:
			assert.Contains(t, string(data), "notebook is blue")
			assert.Contains(t, string(data), "compaction_trigger")
			http.Error(w, "unsupported compaction_trigger", 400)
			return
		case 3:
			assert.Contains(t, string(data), "notebook is blue")
			assert.NotContains(t, string(data), "compaction_trigger")
		case 4:
			assert.Contains(t, string(data), "Notebook color: blue.")
			assert.NotContains(t, string(data), "notebook is blue")
			assert.Contains(t, string(data), "Which color?")
		default:
			t.Errorf("unexpected request %s", data)
		}
		writeCompactV2Events(w, compactV2Answer)
	})
	off := model.ChannelWSModeOff
	_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, WSMode: &off}, t.Context())
	require.NoError(t, err)
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) { c.Set("api_key_id", 42); HandleWSResponse(c) })
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer conn.CloseNow()
	send := func(fields string) json.RawMessage {
		payload := fmt.Sprintf(`{"type":"response.create","model":"compact-v2",%s}`, fields)
		require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(payload)))
		var item json.RawMessage
		for {
			_, data, err := conn.Read(ctx)
			require.NoError(t, err)
			var event struct {
				Type string
				Item json.RawMessage
			}
			require.NoError(t, json.Unmarshal(data, &event))
			switch event.Type {
			case "error", "response.failed":
				t.Fatalf("failed: %s", data)
			case "response.output_item.done":
				item = event.Item
			case "response.completed":
				return item
			}
		}
	}
	require.Empty(t, send(`"generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"prewarm\"}"}, "input":[]`))
	require.Zero(t, calls.Load())
	send(`"input":[{"role":"user","content":"The notebook is blue."}]`)
	item := send(`"previous_response_id":"resp_1","input":[{"type":"compaction_trigger"}]`)
	require.Contains(t, string(item), compactEnvelopePrefix)
	send(fmt.Sprintf(`"input":[%s,{"role":"user","content":"Which color?"}]`, item))
	require.EqualValues(t, 4, calls.Load())
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
}
