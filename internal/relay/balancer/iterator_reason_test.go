package balancer

import (
	"slices"
	"strings"
	"testing"

	"github.com/xuanli27/octopus/internal/model"
)

func TestKeyFailoverPerModelAndRound(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	channel := &model.Channel{ID: 1, Keys: []model.ChannelKey{
		{ID: 11, Enabled: true, ChannelKey: "eleven"},
		{ID: 3, Enabled: true, ChannelKey: "three"},
		{ID: 1, Enabled: true, ChannelKey: " "},
		{ID: 2, Enabled: false, ChannelKey: "two"},
		{ID: 9, Enabled: true, ChannelKey: "nine"},
		{ID: 5, Enabled: true, ChannelKey: "five"},
	}}
	group := model.Group{Mode: model.GroupModeFailover, Items: []model.GroupItem{
		{ChannelID: 1, ModelName: "primary", Priority: 1},
		{ChannelID: 1, ModelName: "secondary", Priority: 2},
	}}
	iterator := NewIteratorWithPreference(group, 1, "alias", &SessionEntry{ChannelID: 1, ChannelKeyID: 9})
	for count := int64(0); count < getThreshold(); count++ {
		RecordFailure(1, 5, "primary", FailureHard)
	}
	checkKeys := func(name string, want []int, retryKey int) {
		t.Helper()
		if !iterator.Next() || iterator.Item().ModelName != name {
			t.Fatalf("missing candidate %s", name)
		}
		var actual []int
		for key := range iterator.ChannelKeys(channel) {
			actual = append(actual, key.ID)
			if key.ID == retryKey {
				iterator.ScheduleKeyRetry(key.ID)
			}
		}
		if !slices.Equal(actual, want) {
			t.Fatalf("%s: got %v, want %v", name, actual, want)
		}
	}
	checkKeys("primary", []int{9, 3, 11}, 3)
	checkKeys("secondary", []int{3, 5, 9, 11}, 5)
	if iterator.Next() || !iterator.StartRetryRound() {
		t.Fatal("expected second round")
	}
	checkKeys("primary", []int{3}, 0)
	checkKeys("secondary", []int{5}, 0)
	if iterator.Next() || iterator.StartRetryRound() {
		t.Fatal("unexpected extra round")
	}
	if channel.Keys[0].ID != 11 {
		t.Fatal("cached key order changed")
	}
}

func TestIteratorRecordsRouteReasonOnAttempt(t *testing.T) {
	group := model.Group{
		Mode: model.GroupModeFailover,
		Items: []model.GroupItem{
			{ChannelID: 1, ModelName: "gpt-4o", Priority: 10},
			{ChannelID: 2, ModelName: "gpt-4o", Priority: 1},
		},
	}

	iter := NewIterator(group, 7, "gpt-4o")
	if !iter.Next() {
		t.Fatal("expected first candidate")
	}

	span := iter.StartAttempt(1, 11, "primary")
	span.End(model.AttemptFailed, 500, "upstream 500")

	attempts := iter.Attempts()
	if len(attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(attempts))
	}
	reason := attempts[0].Reason
	if !strings.Contains(reason, "mode=failover") {
		t.Fatalf("reason missing mode: %q", reason)
	}
	if !strings.Contains(reason, "order=1/2") {
		t.Fatalf("reason missing order: %q", reason)
	}
	if !strings.Contains(reason, "priority=") {
		t.Fatalf("reason missing priority: %q", reason)
	}
	if attempts[0].Msg != "upstream 500" {
		t.Fatalf("msg should remain outcome detail, got %q", attempts[0].Msg)
	}
}

func TestIteratorPreferredStickyReason(t *testing.T) {
	group := model.Group{
		Mode: model.GroupModeRoundRobin,
		Items: []model.GroupItem{
			{ChannelID: 1, ModelName: "m"},
			{ChannelID: 2, ModelName: "m"},
		},
	}
	iter := NewIteratorWithPreference(group, 1, "m", &SessionEntry{ChannelID: 2, ChannelKeyID: 99})
	if !iter.Next() {
		t.Fatal("expected candidate")
	}
	if !iter.IsSticky() {
		t.Fatal("expected sticky preferred candidate first")
	}
	iter.Skip(2, 99, "sticky-ch", "channel disabled")
	attempts := iter.Attempts()
	if len(attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(attempts))
	}
	if !strings.Contains(attempts[0].Reason, "sticky=replay_or_preference") {
		t.Fatalf("expected sticky preference reason, got %q", attempts[0].Reason)
	}
	if !strings.Contains(attempts[0].Reason, "sticky_key=99") {
		t.Fatalf("expected sticky_key in reason, got %q", attempts[0].Reason)
	}
}

func TestIteratorWeightedReason(t *testing.T) {
	group := model.Group{
		Mode: model.GroupModeWeighted,
		Items: []model.GroupItem{
			{ChannelID: 1, ModelName: "m", Weight: 3},
		},
	}
	iter := NewIterator(group, 1, "m")
	if !iter.Next() {
		t.Fatal("expected candidate")
	}
	span := iter.StartAttempt(1, 1, "ch")
	span.End(model.AttemptSuccess, 200, "")
	reason := iter.Attempts()[0].Reason
	if !strings.Contains(reason, "mode=weighted") || !strings.Contains(reason, "weight=3") {
		t.Fatalf("unexpected weighted reason: %q", reason)
	}
}
