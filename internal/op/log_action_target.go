package op

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"gorm.io/gorm"
)

type LogSiteActionTarget struct {
	SiteID          int    `json:"site_id"`
	SiteName        string `json:"site_name"`
	AccountID       int    `json:"account_id"`
	AccountName     string `json:"account_name"`
	GroupKey        string `json:"group_key"`
	GroupName       string `json:"group_name"`
	ModelName       string `json:"model_name"`
	ModelDisabled   bool   `json:"model_disabled"`
	CanDisableModel bool   `json:"can_disable_model"`
	ChannelID       int    `json:"channel_id"`
	ChannelName     string `json:"channel_name"`
}

type LogSiteActionTargets struct {
	AttemptTargets    []*LogSiteActionTarget `json:"attempt_targets"`
	LegacyErrorTarget *LogSiteActionTarget   `json:"legacy_error_target,omitempty"`
}

type logActionBindingRowsByChannel map[int][]logActionBindingRow

type logActionBindingRow struct {
	ChannelID     int
	ChannelName   string
	SiteID        int
	SiteName      string
	AccountID     int
	AccountName   string
	GroupKey      string
	GroupName     string
	ModelName     string
	ModelDisabled bool
}

func RelayLogSiteActionTargets(ctx context.Context, ids []int64) (map[int64]LogSiteActionTargets, error) {
	result := make(map[int64]LogSiteActionTargets)
	if len(ids) == 0 {
		return result, nil
	}

	logs := make([]model.RelayLog, 0, len(ids))
	var missing []int64
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if item, ok := relayLogFindPending(id); ok {
			logs = append(logs, relayLogLightCopy(item))
		} else if item, ok := relayLogFindRecent(id); ok {
			logs = append(logs, relayLogLightCopy(item))
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		// Actions need routing information only. Never fetch request or response content here.
		var saved []model.RelayLog
		if err := db.GetDB().WithContext(ctx).
			Select("id", "channel_id", "actual_model_name", "request_model_name", "attempts", "error").
			Where("id IN ?", missing).Find(&saved).Error; err != nil {
			return nil, err
		}
		logs = append(logs, saved...)
	}
	if len(logs) == 0 {
		return result, nil
	}

	channelIDs := make(map[int]struct{})
	for _, item := range logs {
		if item.ChannelId > 0 {
			channelIDs[item.ChannelId] = struct{}{}
		}
		for _, attempt := range item.Attempts {
			if attempt.ChannelID > 0 {
				channelIDs[attempt.ChannelID] = struct{}{}
			}
		}
	}
	bindingRows, err := logActionBindingRows(ctx, channelIDs)
	if err != nil {
		return nil, err
	}

	for _, item := range logs {
		view := LogSiteActionTargets{AttemptTargets: make([]*LogSiteActionTarget, len(item.Attempts))}
		fallbackModelName := firstNonEmptyLogActionString(strings.TrimSpace(item.ActualModelName), strings.TrimSpace(item.RequestModelName))
		for index, attempt := range item.Attempts {
			modelName := strings.TrimSpace(attempt.ModelName)
			if modelName == "" {
				modelName = fallbackModelName
			}
			view.AttemptTargets[index] = resolveLogActionTarget(bindingRows[attempt.ChannelID], modelName)
		}
		if item.Error != "" {
			view.LegacyErrorTarget = resolveLogActionTarget(bindingRows[item.ChannelId], fallbackModelName)
		}
		result[item.ID] = view
	}
	return result, nil
}

func logActionBindingRows(ctx context.Context, channelIDs map[int]struct{}) (logActionBindingRowsByChannel, error) {
	rowsByChannel := make(logActionBindingRowsByChannel, len(channelIDs))
	bindings, err := SiteChannelBindingMapByChannelIDs(slices.Collect(maps.Keys(channelIDs)), ctx)
	if err != nil || len(bindings) == 0 {
		return rowsByChannel, err
	}
	siteIDs, accountIDs := make([]int, 0, len(bindings)), make([]int, 0, len(bindings))
	for _, binding := range bindings {
		siteIDs = append(siteIDs, binding.SiteID)
		accountIDs = append(accountIDs, binding.SiteAccountID)
	}

	// Do not load credentials, tokens, raw sync payloads or unrelated accounts
	// when resolving the action for a failed channel.
	var sites []model.Site
	err = db.GetDB().WithContext(ctx).Select("id", "name").Where("id IN ?", siteIDs).
		Preload("Accounts", func(q *gorm.DB) *gorm.DB {
			return q.Select("id", "site_id", "name").Where("id IN ?", accountIDs)
		}).
		Preload("Accounts.UserGroups", func(q *gorm.DB) *gorm.DB {
			return q.Select("site_account_id", "group_key", "name")
		}).
		Preload("Accounts.Models", func(q *gorm.DB) *gorm.DB {
			return q.Select("site_account_id", "group_key", "model_name", "disabled")
		}).Find(&sites).Error
	if err != nil {
		return nil, err
	}

	siteNames := make(map[int]string, len(sites))
	accounts := make(map[int]*model.SiteAccount, len(accountIDs))
	for _, site := range sites {
		siteNames[site.ID] = site.Name
		for i := range site.Accounts {
			account := &site.Accounts[i]
			accounts[account.ID] = account
		}
	}
	for channelID, binding := range bindings {
		channel, err := ChannelGet(channelID, ctx)
		if err != nil || channel == nil {
			continue
		}
		account := accounts[binding.SiteAccountID]
		if account == nil || account.SiteID != binding.SiteID {
			continue
		}
		baseGroupKey, _ := model.ParseSiteChannelBindingKey(binding.GroupKey)
		groupName := siteAccountGroupName(*account, baseGroupKey)
		for _, siteModel := range account.Models {
			if model.NormalizeSiteGroupKey(siteModel.GroupKey) != baseGroupKey {
				continue
			}
			rowsByChannel[channelID] = append(rowsByChannel[channelID], logActionBindingRow{
				ChannelID:     channelID,
				ChannelName:   channel.Name,
				SiteID:        binding.SiteID,
				SiteName:      siteNames[binding.SiteID],
				AccountID:     account.ID,
				AccountName:   account.Name,
				GroupKey:      baseGroupKey,
				GroupName:     groupName,
				ModelName:     siteModel.ModelName,
				ModelDisabled: siteModel.Disabled,
			})
		}
	}
	return rowsByChannel, nil
}

func resolveLogActionTarget(rows []logActionBindingRow, modelName string) *LogSiteActionTarget {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" || len(rows) == 0 {
		return nil
	}
	for _, row := range rows {
		if row.ModelName != modelName {
			continue
		}
		return &LogSiteActionTarget{
			SiteID:          row.SiteID,
			SiteName:        row.SiteName,
			AccountID:       row.AccountID,
			AccountName:     row.AccountName,
			GroupKey:        row.GroupKey,
			GroupName:       row.GroupName,
			ModelName:       modelName,
			ModelDisabled:   row.ModelDisabled,
			CanDisableModel: true,
			ChannelID:       row.ChannelID,
			ChannelName:     row.ChannelName,
		}
	}
	return nil
}

func firstNonEmptyLogActionString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func siteAccountGroupName(account model.SiteAccount, groupKey string) string {
	for _, group := range account.UserGroups {
		if model.NormalizeSiteGroupKey(group.GroupKey) == groupKey {
			return model.NormalizeSiteGroupName(groupKey, group.Name)
		}
	}
	return model.NormalizeSiteGroupName(groupKey, groupKey)
}
