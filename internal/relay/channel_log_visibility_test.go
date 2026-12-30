package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
)

func TestChannelLogVisibilityAfterFailover(t *testing.T) {
	ctx := setupRelayTestDB(t)
	require.NoError(t, op.RelayLogClear(ctx))
	group := &model.Group{Name: "log-visibility", Mode: model.GroupModeFailover, SessionKeepTime: 60}
	require.NoError(t, op.GroupCreate(group, ctx))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer first" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"resp_log","model":"gpt-4o-mini","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer server.Close()
	first := addKeyFailoverChannel(t, group, server.URL, 1, "first")
	second := addKeyFailoverChannel(t, group, server.URL, 2, "second")
	hide := func(channel *model.Channel, hidden bool) {
		t.Helper()
		_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, HideLogs: &hidden}, ctx)
		require.NoError(t, err)
	}
	const apiKeyID = 12345
	before := op.StatsAPIKeyGet(apiKeyID)
	send := func() {
		t.Helper()
		recorder := httptest.NewRecorder()
		client, _ := gin.CreateTestContext(recorder)
		client.Set("api_key_id", apiKeyID)
		client.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"log-visibility","input":"hi"}`))
		Handler(inbound.InboundTypeOpenAIResponse, client)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	}
	logs := func() []model.RelayLog {
		t.Helper()
		page, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{
			Keyword: group.Name, KeywordMode: op.RelayLogKeywordModeExact, WithTotal: true, PageSize: 10,
		})
		require.NoError(t, err)
		require.Equal(t, len(page.Logs), page.Total)
		return page.Logs
	}

	hide(first, true)
	send()
	visible := logs()
	require.Len(t, visible, 1)
	require.Equal(t, second.ID, visible[0].ChannelId)
	require.Len(t, visible[0].Attempts, 2)
	require.Equal(t, first.ID, visible[0].Attempts[0].ChannelID)
	require.Equal(t, model.AttemptFailed, visible[0].Attempts[0].Status)
	require.Equal(t, model.AttemptSuccess, visible[0].Attempts[1].Status)
	winner, err := op.ChannelGet(second.ID, ctx)
	require.NoError(t, err)
	firstCost := winner.Keys[0].TotalCost
	require.Positive(t, firstCost)

	hide(first, false)
	hide(second, true)
	require.Empty(t, logs())
	sticky := balancer.GetSticky(apiKeyID, group.Name, time.Minute)
	require.NotNil(t, sticky)
	require.Equal(t, second.Keys[0].ID, sticky.ChannelKeyID)
	send()
	require.Empty(t, logs())
	stats := op.StatsAPIKeyGet(apiKeyID)
	require.EqualValues(t, 2, stats.RequestSuccess-before.RequestSuccess)
	require.EqualValues(t, 20, stats.InputToken-before.InputToken)
	require.EqualValues(t, 4, stats.OutputToken-before.OutputToken)
	winner, err = op.ChannelGet(second.ID, ctx)
	require.NoError(t, err)
	require.InDelta(t, 2*firstCost, winner.Keys[0].TotalCost, 1e-12)

	hide(second, false)
	restored := logs()
	require.Len(t, restored, 2)
	require.Equal(t, visible[0].Attempts, restored[1].Attempts)
}
