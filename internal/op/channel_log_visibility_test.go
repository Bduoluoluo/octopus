package op

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"gorm.io/gorm"
)

func TestChannelLogVisibility(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	require.NoError(t, settingRefreshCache(ctx))
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)

	first := model.Channel{Name: "first"}
	second := model.Channel{Name: "second"}
	require.NoError(t, ChannelCreate(&first, ctx))
	require.NoError(t, ChannelCreate(&second, ctx))
	require.False(t, first.HideLogs)
	t.Cleanup(func() {
		channelCache.Del(first.ID, second.ID)
		StatsChannelRecentClear(first.ID)
	})
	setHidden := func(hidden bool) {
		t.Helper()
		updated, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: first.ID, HideLogs: &hidden}, ctx)
		require.NoError(t, err)
		require.Equal(t, hidden, updated.HideLogs)
	}
	visible := model.RelayLog{
		ID: 101, Time: 101, ChannelId: second.ID, ChannelName: second.Name, Success: true,
		Attempts: []model.ChannelAttempt{
			{ChannelID: first.ID, ChannelName: first.Name, Status: model.AttemptFailed, Msg: "limited"},
			{ChannelID: second.ID, ChannelName: second.Name, Status: model.AttemptSuccess},
		},
		TotalAttempts: 2,
	}
	hidden := model.RelayLog{
		ID: 102, Time: 102, ChannelId: first.ID, ChannelName: first.Name,
		RequestContent: "private request", Error: "failed",
	}
	require.NoError(t, db.GetDB().Create(&[]model.RelayLog{visible, hidden}).Error)
	before, err := RelayLogListWithFilter(ctx, RelayLogListFilter{WithTotal: true})
	require.NoError(t, err)
	require.Equal(t, 2, before.Total)

	StatsChannelRecentRecord(first.ID, false)
	setHidden(true)
	_, tracked := recentChannelHealth.Load(first.ID)
	require.True(t, tracked, "log-only changes should preserve live health data")
	require.NoError(t, channelRefreshCache(ctx))
	reloaded, err := ChannelGet(first.ID, ctx)
	require.NoError(t, err)
	require.True(t, reloaded.HideLogs)
	renamed := "renamed"
	updated, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: first.ID, Name: &renamed}, ctx)
	require.NoError(t, err)
	require.True(t, updated.HideLogs)

	stream := RelayLogSubscribeWithContent(false)
	defer RelayLogUnsubscribe(stream)
	visible.Time, hidden.Time = 103, 104
	hidden.Success = true
	hidden.Error = ""
	require.NoError(t, RelayLogAdd(ctx, hidden))
	require.NoError(t, RelayLogAdd(ctx, visible))
	require.Len(t, stream, 1)
	pushed := <-stream
	require.Equal(t, second.ID, pushed.ChannelId)
	require.Equal(t, visible.Attempts, pushed.Attempts)
	require.Equal(t, 2, RelayLogPendingLen())
	relayLogPendingLock.Lock()
	pendingID := relayLogPending[0].ID
	relayLogPendingLock.Unlock()

	checkHidden := func() {
		t.Helper()
		for _, filter := range []RelayLogListFilter{
			{ChannelIDs: []int{first.ID}},
			{Keyword: "first"},
			{Status: RelayLogStatusError},
			{Keyword: "private", KeywordScope: RelayLogKeywordScopeContent, StartTime: intPtr(100), EndTime: intPtr(105)},
		} {
			filter.WithTotal = true
			page, err := RelayLogListWithFilter(ctx, filter)
			require.NoError(t, err)
			require.Zero(t, page.Total)
			require.Empty(t, page.Logs)
		}
		page, err := RelayLogListWithFilter(ctx, RelayLogListFilter{WithTotal: true, Page: 2, PageSize: 1})
		require.NoError(t, err)
		require.Equal(t, 2, page.Total)
		require.Len(t, page.Logs, 1)
		require.Equal(t, visible.ID, page.Logs[0].ID)
		require.Equal(t, visible.Attempts, page.Logs[0].Attempts)
		firstPage, err := RelayLogListWithFilter(ctx, RelayLogListFilter{Limit: 1})
		require.NoError(t, err)
		require.Len(t, firstPage.Logs, 1)
		require.Equal(t, pushed.ID, firstPage.Logs[0].ID)
		require.True(t, firstPage.HasMore)
		require.NotNil(t, firstPage.NextCursor)
		lastPage, err := RelayLogListWithFilter(ctx, RelayLogListFilter{
			Limit: 1, BeforeTime: &firstPage.NextCursor.Time, BeforeID: &firstPage.NextCursor.ID,
		})
		require.NoError(t, err)
		require.False(t, lastPage.HasMore)
		require.Len(t, lastPage.Logs, 1)
		require.Equal(t, visible.ID, lastPage.Logs[0].ID)
		for _, id := range []int64{hidden.ID, pendingID} {
			_, err := RelayLogGet(ctx, id)
			require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		}
		targets, err := RelayLogSiteActionTargets(ctx, []int64{hidden.ID, pendingID, visible.ID, pushed.ID})
		require.NoError(t, err)
		require.Len(t, targets, 2)
		require.Len(t, targets[visible.ID].AttemptTargets, 2)
		require.Len(t, targets[pushed.ID].AttemptTargets, 2)
	}
	checkHidden()
	require.NoError(t, RelayLogFlushPending(ctx))
	checkHidden()
	var stored int64
	require.NoError(t, db.GetDB().Model(&model.RelayLog{}).Count(&stored).Error)
	require.EqualValues(t, 4, stored)

	setHidden(false)
	after, err := RelayLogListWithFilter(ctx, RelayLogListFilter{WithTotal: true, ChannelIDs: []int{first.ID}})
	require.NoError(t, err)
	require.Equal(t, 2, after.Total)
	for _, id := range []int64{hidden.ID, pendingID} {
		detail, err := RelayLogGet(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "private request", detail.RequestContent)
	}
	require.NoError(t, RelayLogAdd(ctx, hidden))
	require.Len(t, stream, 1)
	require.Equal(t, first.ID, (<-stream).ChannelId)
}

func TestChannelLogVisibilityWithoutPersistence(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	require.NoError(t, settingRefreshCache(ctx))
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)
	require.NoError(t, SettingSetString(model.SettingKeyRelayLogKeepEnabled, "false"))
	t.Cleanup(func() { require.NoError(t, SettingSetString(model.SettingKeyRelayLogKeepEnabled, "true")) })
	channel := model.Channel{Name: "memory", HideLogs: true}
	require.NoError(t, ChannelCreate(&channel, ctx))
	t.Cleanup(func() { channelCache.Del(channel.ID) })
	stream := RelayLogSubscribe()
	defer RelayLogUnsubscribe(stream)
	require.NoError(t, RelayLogAdd(ctx, model.RelayLog{Time: time.Now().Unix(), ChannelId: channel.ID, Success: true}))
	require.Empty(t, stream)
	require.Zero(t, RelayLogPendingLen())
	result, err := RelayLogListWithFilter(ctx, RelayLogListFilter{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, result.Logs)
	show := false
	_, err = ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, HideLogs: &show}, ctx)
	require.NoError(t, err)
	result, err = RelayLogListWithFilter(ctx, RelayLogListFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Logs, 1)
	require.Equal(t, channel.ID, result.Logs[0].ChannelId)
}
