package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/utils/log"
)

const (
	responsesReplayStoreMaxEntries    = 10000
	responsesReplayStoreMaxSize       = 100 * 1024 * 1024
	responsesReplayStoreSweepInterval = 5 * time.Minute
)

type responsesReplayStateEntry struct {
	state     *wsConversationState
	expiresAt time.Time
	size      int
}

// Entries are immutable. Copying a transcript is done outside the lock.
var responsesReplayStore = struct {
	sync.RWMutex
	entries   map[string]responsesReplayStateEntry
	totalSize int
}{entries: make(map[string]responsesReplayStateEntry)}

func init() {
	go func() {
		ticker := time.NewTicker(responsesReplayStoreSweepInterval)
		defer ticker.Stop()
		for now := range ticker.C {
			sweepExpiredResponsesReplayStates(now)
			pruneExpiredWSResponseConnBindings(now)
			defaultWSAffinityStore.pruneExpired(now)
		}
	}()
}

func sweepExpiredResponsesReplayStates(now time.Time) {
	store := &responsesReplayStore
	store.Lock()
	defer store.Unlock()
	for key, entry := range store.entries {
		if !now.Before(entry.expiresAt) {
			delete(store.entries, key)
			store.totalSize -= entry.size
		}
	}
}

func responsesReplayStateKey(apiKeyID, groupID int, requestModel, responseID string) string {
	requestModel = strings.TrimSpace(requestModel)
	responseID = strings.TrimSpace(responseID)
	if requestModel == "" || responseID == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(responseID))
	hashStr := hex.EncodeToString(hash[:16])
	return fmt.Sprintf("%d:%d:%s:%s", apiKeyID, groupID, requestModel, hashStr)
}

func loadResponsesReplayState(apiKeyID, groupID int, requestModel, responseID string) *wsConversationState {
	key := responsesReplayStateKey(apiKeyID, groupID, requestModel, responseID)
	if key == "" {
		return nil
	}

	store := &responsesReplayStore
	store.RLock()
	entry, ok := store.entries[key]
	store.RUnlock()
	if !ok || !time.Now().Before(entry.expiresAt) {
		return nil
	}
	return cloneWSConversationState(entry.state)
}

func storeResponsesReplayState(apiKeyID, groupID int, requestModel string, state *wsConversationState, ttl time.Duration) {
	requestModel = strings.TrimSpace(requestModel)
	if requestModel == "" || state == nil {
		return
	}
	responseID := strings.TrimSpace(state.LastResponseID)
	if responseID == "" {
		return
	}
	if ttl <= 0 {
		ttl = wsClientMaxAge
	}

	key := responsesReplayStateKey(apiKeyID, groupID, requestModel, responseID)
	if key == "" {
		return
	}

	size := estimateStateSize(state) - len(state.RequestModel) + len(requestModel)
	if size > responsesReplayStoreMaxSize {
		return
	}
	cloned := cloneWSConversationState(state)
	cloned.RequestModel = requestModel

	store := &responsesReplayStore
	store.Lock()
	old, exists := store.entries[key]
	newSize := store.totalSize - old.size + size
	if newSize > responsesReplayStoreMaxSize || (!exists && len(store.entries) >= responsesReplayStoreMaxEntries) {
		store.Unlock()
		log.Warnf("HTTP replay store capacity limit reached, skipping save")
		return
	}
	store.entries[key] = responsesReplayStateEntry{state: cloned, expiresAt: time.Now().Add(ttl), size: size}
	store.totalSize = newSize
	store.Unlock()
}

func estimateStateSize(state *wsConversationState) int {
	if state == nil {
		return 0
	}
	size := 256
	size += len(state.RequestModel) + len(state.LastResponseID)
	size += len(state.ReplayWindowItems)
	for _, msg := range state.Transcript {
		size += estimateMessageSize(msg)
	}
	for _, alias := range state.ReplayAliases {
		size += len(alias) + 16
	}
	return size
}

func estimateMessageSize(msg transformerModel.Message) int {
	size := 128
	if msg.Content.Content != nil {
		size += len(*msg.Content.Content)
	}
	for _, part := range msg.Content.MultipleContent {
		size += 64
		if part.Text != nil {
			size += len(*part.Text)
		}
		if part.ImageURL != nil {
			size += len(part.ImageURL.URL)
		}
	}
	for _, tc := range msg.ToolCalls {
		size += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments) + 32
	}
	if msg.ToolCallID != nil {
		size += len(*msg.ToolCallID)
	}
	if msg.ReasoningContent != nil {
		size += len(*msg.ReasoningContent)
	}
	for _, img := range msg.Images {
		size += 64
		if img.Text != nil {
			size += len(*img.Text)
		}
		if img.ImageURL != nil {
			size += len(img.ImageURL.URL)
		}
	}
	return size
}

func resolveResponsesReplayState(apiKeyID, groupID int, requestModel string, req *transformerModel.InternalLLMRequest) *wsConversationState {
	requestModel = strings.TrimSpace(requestModel)
	if requestModel == "" || req == nil {
		return nil
	}
	prevID := req.OpenAIPreviousResponseID()
	if prevID == "" {
		return nil
	}
	return loadResponsesReplayState(apiKeyID, groupID, requestModel, prevID)
}

func resetResponsesReplayStore() {
	store := &responsesReplayStore
	store.Lock()
	clear(store.entries)
	store.totalSize = 0
	store.Unlock()
}
