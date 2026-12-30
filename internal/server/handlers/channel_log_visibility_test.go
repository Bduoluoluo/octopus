package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
)

func TestChannelLogVisibilityAPI(t *testing.T) {
	require.NoError(t, db.InitDB("sqlite", filepath.Join(t.TempDir(), "visibility.db"), false))
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, op.InitCache())
	channel := model.Channel{Name: "visibility-api"}
	require.NoError(t, op.ChannelCreate(&channel, t.Context()))
	entry := model.RelayLog{ID: 481, ChannelId: channel.ID, ChannelName: channel.Name, RequestContent: "retained body"}
	require.NoError(t, db.GetDB().Create(&entry).Error)

	router := gin.New()
	router.POST("/api/v1/channel/update", updateChannel)
	router.GET("/api/v1/channel/list", listChannel)
	router.GET("/api/v1/log/list", listLog)
	router.GET("/api/v1/log/:id", getLog)
	call := func(method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, want, res.Code, res.Body.String())
		return res.Body.String()
	}
	for _, hidden := range []bool{true, false} {
		field := fmt.Sprintf(`"hide_logs":%t`, hidden)
		body := fmt.Sprintf(`{"id":%d,%s}`, channel.ID, field)
		require.Contains(t, call(http.MethodPost, "/api/v1/channel/update", body, http.StatusOK), field)
		require.Contains(t, call(http.MethodGet, "/api/v1/channel/list", "", http.StatusOK), field)
		list := call(http.MethodGet, "/api/v1/log/list?include_content=true", "", http.StatusOK)
		if hidden {
			require.NotContains(t, list, entry.RequestContent)
			require.NotContains(t, call(http.MethodGet, "/api/v1/log/481", "", http.StatusNotFound), entry.RequestContent)
			backup, err := op.DBExportAll(t.Context(), true, false)
			require.NoError(t, err)
			require.Len(t, backup.RelayLogs, 1)
			require.Equal(t, entry.RequestContent, backup.RelayLogs[0].RequestContent)
		} else {
			require.Contains(t, list, entry.RequestContent)
			require.Contains(t, call(http.MethodGet, "/api/v1/log/481", "", http.StatusOK), entry.RequestContent)
		}
	}
}
