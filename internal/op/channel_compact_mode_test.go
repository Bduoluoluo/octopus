package op

import (
	"errors"
	"testing"

	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestChannelCompactMode(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	channel := &model.Channel{Name: "compact", Type: outbound.OutboundTypeOpenAIResponse, CompactMode: "invalid"}
	if err := ChannelCreate(channel, ctx); !errors.Is(err, model.ErrInvalidCompactMode) {
		t.Fatalf("invalid create: %v", err)
	}
	channel.CompactMode = ""
	if err := ChannelCreate(channel, ctx); err != nil || channel.CompactMode != "auto" {
		t.Fatalf("default mode = %q, err = %v", channel.CompactMode, err)
	}
	invalid := "unknown"
	if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, CompactMode: &invalid}, ctx); !errors.Is(err, model.ErrInvalidCompactMode) {
		t.Fatalf("invalid update: %v", err)
	}
	for _, mode := range []string{"native", "compatible", "auto"} {
		if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, CompactMode: &mode}, ctx); err != nil {
			t.Fatal(err)
		}
		name := "channel-" + mode
		if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, Name: &name}, ctx); err != nil {
			t.Fatal(err)
		}
		if err := channelRefreshCache(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := ChannelGet(channel.ID, ctx)
		if err != nil || got.CompactMode != mode {
			t.Fatalf("expected %q after reload, got %+v, err = %v", mode, got, err)
		}
	}
}

func TestProjectedChannelCompactMode(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	site, account := createSiteOpTestSiteAccount(t, ctx, "site", "account")
	channel := &model.Channel{Name: "managed", Type: outbound.OutboundTypeOpenAIResponse, CompactMode: "native"}
	if err := ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	binding := model.SiteChannelBinding{SiteID: site.ID, SiteAccountID: account.ID, ChannelID: channel.ID, GroupKey: model.SiteDefaultGroupKey}
	if err := db.GetDB().Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	save := func(mode *string) error {
		req := []model.SiteProjectedChannelSettingsUpdateRequest{{ChannelID: channel.ID, CompactMode: mode}}
		return UpdateSiteProjectedChannelSettings(site.ID, account.ID, req, ctx)
	}
	invalid, mode := "bad", "compatible"
	if err := save(&invalid); !errors.Is(err, model.ErrInvalidCompactMode) {
		t.Fatalf("invalid projected update: %v", err)
	}
	if err := save(&mode); err != nil {
		t.Fatal(err)
	}
	if err := save(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, BypassManagedCheck: true, Model: &channel.Model}, ctx); err != nil {
		t.Fatal(err)
	}
	view, err := SiteChannelAccountGet(site.ID, account.ID, ctx)
	if err != nil || len(view.Groups) != 1 || len(view.Groups[0].ProjectedChannels) != 1 {
		t.Fatalf("projected channel missing: %+v, err = %v", view, err)
	}
	got := view.Groups[0].ProjectedChannels[0]
	if got.CompactMode != mode || got.RouteType != model.SiteModelRouteTypeOpenAIResponse {
		t.Fatalf("unexpected projected settings: %+v", got)
	}
}
