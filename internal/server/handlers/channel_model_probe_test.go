package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/relay"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestChannelCompactProbeModes(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"compaction","encrypted_content":"opaque"}}

data: {"type":"response.completed","response":{"id":"resp_test","status":"completed"}}

`)
	}))
	defer server.Close()
	probe := func(mode string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(testModelRequest{
			Mode: mode, Model: "demo",
			Channel: &model.Channel{
				Type: outbound.OutboundTypeOpenAIResponse, Model: "demo",
				BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
				Keys:     []model.ChannelKey{{ChannelKey: "source"}},
			},
		})
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/test-model", bytes.NewReader(body))
		testChannelModel(ctx)
		return recorder
	}

	retired := probe("compact_compatible")
	require.Equal(t, http.StatusBadRequest, retired.Code)
	require.Contains(t, retired.Body.String(), "unsupported model test mode")
	require.Zero(t, calls.Load())

	direct := probe("compact_direct")
	require.Equal(t, http.StatusOK, direct.Code, direct.Body.String())
	var response struct{ Data relay.CompactProbeResult }
	require.NoError(t, json.Unmarshal(direct.Body.Bytes(), &response))
	require.Empty(t, response.Data.Error)
	require.Equal(t, "native", response.Data.CompactPath)
	require.Equal(t, http.StatusOK, response.Data.StatusCode)
	require.EqualValues(t, 1, calls.Load())
}
