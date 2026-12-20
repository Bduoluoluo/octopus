package relay

import (
	"maps"
	"strings"
	"time"

	"github.com/xuanli27/octopus/internal/relay/balancer"
)

type wsConversationStateEntry struct {
	state     *wsConversationState
	expiresAt time.Time
}

// Each downstream connection processes one turn at a time. Its histories are
// private to that message loop and become unreachable when the socket closes.
type wsConversationHistory map[string]wsConversationStateEntry

func (history wsConversationHistory) save(requestModel string, state *wsConversationState, ttl time.Duration) {
	requestModel = strings.TrimSpace(requestModel)
	if requestModel == "" || state == nil {
		return
	}
	now := time.Now()
	maps.DeleteFunc(history, func(_ string, entry wsConversationStateEntry) bool {
		return !now.Before(entry.expiresAt)
	})
	history[requestModel] = wsConversationStateEntry{state: state, expiresAt: now.Add(ttl)}
}

func (history wsConversationHistory) resolve(requestModel string, localState *wsConversationState, allowRestore bool) *wsConversationState {
	requestModel = strings.TrimSpace(requestModel)
	if requestModel == "" || localState.MatchesRequestModel(requestModel) {
		return localState
	}
	if !allowRestore {
		return nil
	}
	entry, ok := history[requestModel]
	if !ok {
		return nil
	}
	if !time.Now().Before(entry.expiresAt) {
		delete(history, requestModel)
		return nil
	}
	return cloneWSConversationState(entry.state)
}

func wsConversationStateToSticky(state *wsConversationState) *balancer.SessionEntry {
	if state == nil || state.ChannelID <= 0 {
		return nil
	}
	return &balancer.SessionEntry{
		ChannelID:    state.ChannelID,
		ChannelKeyID: state.ChannelKeyID,
		Timestamp:    time.Now(),
	}
}

func wsConversationStateTTL(sessionKeepTimeSec int) time.Duration {
	if sessionKeepTimeSec <= 0 || sessionKeepTimeSec >= int(wsClientMaxAge/time.Second) {
		return wsClientMaxAge
	}
	return time.Duration(sessionKeepTimeSec) * time.Second
}
