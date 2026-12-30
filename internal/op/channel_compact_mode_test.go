package op

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestImportIgnoresRetiredCompactMode(t *testing.T) {
	ctx := setupBackupTestDB(t)
	var dump model.DBDump
	require.NoError(t, json.Unmarshal([]byte(`{
		"version":1,
		"channels":[{"id":7,"name":"legacy","compact_mode":"compatible","model":"gpt-4o-mini","enabled":true}],
		"channel_keys":[{"id":8,"channel_id":7,"enabled":true,"channel_key":"source"}],
		"groups":[{"id":9,"name":"public","mode":0}],
		"group_items":[{"id":10,"group_id":9,"channel_id":7,"model_name":"gpt-4o-mini"}]
	}`), &dump))
	_, err := DBImportIncremental(ctx, &dump)
	require.NoError(t, err)
	exported, err := DBExportAll(ctx, false, false)
	require.NoError(t, err)
	require.Len(t, exported.Channels, 1)
	require.Len(t, exported.ChannelKeys, 1)
	require.Len(t, exported.Groups, 1)
	require.Len(t, exported.GroupItems, 1)
	require.Equal(t, "legacy", exported.Channels[0].Name)
	require.Equal(t, exported.Channels[0].ID, exported.ChannelKeys[0].ChannelID)
	require.Equal(t, exported.Channels[0].ID, exported.GroupItems[0].ChannelID)
	require.Equal(t, exported.Groups[0].ID, exported.GroupItems[0].GroupID)
	data, err := json.Marshal(exported)
	require.NoError(t, err)
	require.NotContains(t, string(data), "compact_mode")
}

func TestProjectedChannelIgnoresRetiredCompactMode(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	site, account := createSiteOpTestSiteAccount(t, ctx, "site", "account")
	channel := &model.Channel{Name: "managed", Type: outbound.OutboundTypeOpenAIResponse}
	if err := ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	binding := model.SiteChannelBinding{SiteID: site.ID, SiteAccountID: account.ID, ChannelID: channel.ID, GroupKey: model.SiteDefaultGroupKey}
	if err := db.GetDB().Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	var item model.SiteProjectedChannelSettingsUpdateRequest
	require.NoError(t, json.Unmarshal([]byte(`{"compact_mode":"compatible","param_override":"{\"stream\":true}"}`), &item))
	item.ChannelID = channel.ID
	require.NoError(t, UpdateSiteProjectedChannelSettings(site.ID, account.ID, []model.SiteProjectedChannelSettingsUpdateRequest{item}, ctx))
	if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, BypassManagedCheck: true, Model: &channel.Model}, ctx); err != nil {
		t.Fatal(err)
	}
	view, err := SiteChannelAccountGet(site.ID, account.ID, ctx)
	if err != nil || len(view.Groups) != 1 || len(view.Groups[0].ProjectedChannels) != 1 {
		t.Fatalf("projected channel missing: %+v, err = %v", view, err)
	}
	got := view.Groups[0].ProjectedChannels[0]
	if got.ParamOverride != `{"stream":true}` || got.RouteType != model.SiteModelRouteTypeOpenAIResponse {
		t.Fatalf("unexpected projected settings: %+v", got)
	}
	data, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(data), "compact_mode")
}
