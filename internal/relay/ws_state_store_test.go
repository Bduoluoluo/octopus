package relay

import (
	"testing"
	"time"

	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
)

func TestResolveWSConversationStateFallsBackToStoredState(t *testing.T) {
	history := make(wsConversationHistory)

	stored := &wsConversationState{
		RequestModel:   "gpt-5.4",
		ChannelID:      11,
		ChannelKeyID:   22,
		LastResponseID: "resp_saved",
	}
	history.save("gpt-5.4", stored, time.Minute)

	resolved := history.resolve("gpt-5.4", nil, true)
	if resolved == nil {
		t.Fatalf("expected stored conversation state to be resolved")
	}
	if resolved.LastResponseID != "resp_saved" || resolved.ChannelID != 11 || resolved.ChannelKeyID != 22 {
		t.Fatalf("unexpected resolved state: %#v", resolved)
	}
	if resolved == stored {
		t.Fatalf("expected resolved state to be cloned, got same pointer")
	}
}

func TestResolveWSConversationStatePrefersMatchingLocalState(t *testing.T) {
	history := make(wsConversationHistory)

	history.save("gpt-5.4", &wsConversationState{RequestModel: "gpt-5.4", LastResponseID: "resp_saved"}, time.Minute)
	local := &wsConversationState{RequestModel: "gpt-5.4", LastResponseID: "resp_local"}

	resolved := history.resolve("gpt-5.4", local, true)
	if resolved != local {
		t.Fatalf("expected matching local state to be reused")
	}
}

func TestResolveWSConversationStateDoesNotRestoreStoredStateForFreshConnection(t *testing.T) {
	history := make(wsConversationHistory)

	history.save("gpt-5.4", &wsConversationState{
		RequestModel:   "gpt-5.4",
		LastResponseID: "resp_saved",
		Transcript:     []transformerModel.Message{{Role: "assistant"}},
	}, time.Minute)

	resolved := history.resolve("gpt-5.4", nil, false)
	if resolved != nil {
		t.Fatalf("expected fresh connection to ignore stored continuation state, got %#v", resolved)
	}
}

func TestResolveWSConversationStateRestoresStoredStateForContinuation(t *testing.T) {
	history := make(wsConversationHistory)

	history.save("gpt-5.4", &wsConversationState{
		RequestModel:   "gpt-5.4",
		LastResponseID: "resp_saved",
		Transcript:     []transformerModel.Message{{Role: "assistant"}},
	}, time.Minute)

	local := &wsConversationState{RequestModel: "other-model"}
	resolved := history.resolve("gpt-5.4", local, true)
	if resolved == nil {
		t.Fatalf("expected stored continuation state to be restored")
	}
	if resolved.LastResponseID != "resp_saved" || len(resolved.Transcript) != 1 {
		t.Fatalf("unexpected restored state: %#v", resolved)
	}
}

func TestShouldRestoreStoredWSConversationState(t *testing.T) {
	if (wsConversationHistory{}).resolve("", nil, true) != nil {
		t.Fatalf("expected empty request model to skip restore")
	}
}

func TestResolveWSConversationStateIsSessionScoped(t *testing.T) {
	history := make(wsConversationHistory)

	history.save("gpt-5.4", &wsConversationState{
		RequestModel:   "gpt-5.4",
		LastResponseID: "resp_saved",
	}, time.Minute)

	other := make(wsConversationHistory)
	if resolved := other.resolve("gpt-5.4", nil, true); resolved != nil {
		t.Fatalf("expected different downstream session to not restore state, got %#v", resolved)
	}
}

func TestWSConversationHistoryReleasesExpiredModels(t *testing.T) {
	history := make(wsConversationHistory)
	state := &wsConversationState{RequestModel: "old", LastResponseID: "resp_saved"}
	history.save("old", state, -time.Second)
	if history.resolve("old", nil, true) != nil || len(history) != 0 {
		t.Fatal("expired state survived a restore attempt")
	}
	history.save("old", state, -time.Second)
	history.save("new", &wsConversationState{RequestModel: "new"}, time.Minute)
	if _, ok := history["old"]; ok {
		t.Fatal("expired state retained after switching models")
	}
}

func TestWSConversationStateToSticky(t *testing.T) {
	entry := wsConversationStateToSticky(&wsConversationState{ChannelID: 5, ChannelKeyID: 9})
	if entry == nil {
		t.Fatalf("expected sticky entry to be created")
	}
	if entry.ChannelID != 5 || entry.ChannelKeyID != 9 {
		t.Fatalf("unexpected sticky entry: %#v", entry)
	}
	if wsConversationStateToSticky(&wsConversationState{}) != nil {
		t.Fatalf("expected empty conversation state to produce nil sticky entry")
	}
}

func TestNewIteratorWithPreferenceMovesPreferredChannelFirst(t *testing.T) {
	group := dbmodel.Group{
		Items: []dbmodel.GroupItem{
			{ChannelID: 1, ModelName: "gpt-5.4", Priority: 1},
			{ChannelID: 2, ModelName: "gpt-5.4", Priority: 2},
		},
	}

	iter := balancer.NewIteratorWithPreference(group, 1, "gpt-5.4", &balancer.SessionEntry{ChannelID: 2, ChannelKeyID: 20})
	if !iter.Next() {
		t.Fatalf("expected iterator to have candidates")
	}
	if first := iter.Item(); first.ChannelID != 2 {
		t.Fatalf("expected preferred channel first, got %#v", first)
	}
	if !iter.IsSticky() || iter.StickyKeyID() != 20 {
		t.Fatalf("expected preferred channel to be treated as sticky")
	}
}

func TestFinalChannelKey(t *testing.T) {
	channelID, keyID := finalChannelKey([]dbmodel.ChannelAttempt{
		{ChannelID: 1, ChannelKeyID: 2, Status: dbmodel.AttemptFailed},
		{ChannelID: 3, ChannelKeyID: 4, Status: dbmodel.AttemptSuccess},
	})
	if channelID != 3 || keyID != 4 {
		t.Fatalf("expected success attempt to win, got channel=%d key=%d", channelID, keyID)
	}

	channelID, keyID = finalChannelKey([]dbmodel.ChannelAttempt{{ChannelID: 8, ChannelKeyID: 6, Status: dbmodel.AttemptFailed}})
	if channelID != 8 || keyID != 6 {
		t.Fatalf("expected last failed attempt when no success, got channel=%d key=%d", channelID, keyID)
	}
}
