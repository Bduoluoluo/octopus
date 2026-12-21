package relay

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	transformerModel "github.com/xuanli27/octopus/internal/transformer/model"
	openaiOutbound "github.com/xuanli27/octopus/internal/transformer/outbound/openai"
)

const (
	responsesReplayStoreMaxEntries    = 10000
	responsesReplayStoreSweepInterval = 5 * time.Minute
)

// HTTP continuation IDs often share nearly the entire JSON input. Each
// segment contains only the new bytes, excluding the final array bracket.
// Its bytes are immutable. Only the cache mutex protects reference counts.
type replaySegment struct {
	parent     *replaySegment
	data       []byte
	length     int
	refs       int
	chainBytes int64 // includes retained ancestors even if their IDs have expired
}

func (s *replaySegment) size() int64 {
	// The allocator rounds large byte slices up to a page boundary.
	return int64(cap(s.data)) + 64
}

func (s *replaySegment) items() []byte {
	if s == nil {
		return nil
	}
	raw := make([]byte, s.length+1)
	raw[s.length] = ']'
	for part := s; part != nil; part = part.parent {
		copy(raw[part.length-len(part.data):], part.data)
	}
	return raw
}

type responsesReplayStateEntry struct {
	key       string
	state     *wsConversationState
	window    *replaySegment
	createdAt time.Time
	expiresAt time.Time
	size      int64
	recent    *list.Element
}

type replayCache struct {
	sync.Mutex
	entries   map[string]*responsesReplayStateEntry
	recent    list.List
	totalSize int64
}

var responsesReplayStore = replayCache{entries: make(map[string]*responsesReplayStateEntry)}

func replayLimits() (int64, time.Duration) {
	mb, err := op.SettingGetInt(model.SettingKeyResponsesReplayMaxMB)
	if err != nil || mb < 0 {
		mb = 32
	}
	minutes, err := op.SettingGetInt(model.SettingKeyResponsesReplayTTLMinutes)
	if err != nil || minutes < 1 {
		minutes = 30
	}
	return int64(mb) << 20, time.Duration(minutes) * time.Minute
}

func (store *replayCache) remove(entry *responsesReplayStateEntry) {
	delete(store.entries, entry.key)
	store.recent.Remove(entry.recent)
	store.totalSize -= entry.size
	for part := entry.window; part != nil; part = part.parent {
		part.refs--
		if part.refs > 0 {
			break
		}
		store.totalSize -= part.size()
	}
}

func (store *replayCache) trim(limit int64) {
	for store.totalSize > limit || len(store.entries) > responsesReplayStoreMaxEntries {
		store.remove(store.recent.Back().Value.(*responsesReplayStateEntry))
	}
}

func init() {
	go func() {
		ticker := time.NewTicker(responsesReplayStoreSweepInterval)
		defer ticker.Stop()
		for now := range ticker.C {
			PruneResponsesReplayStates(now)
			pruneExpiredWSResponseConnBindings(now)
			defaultWSAffinityStore.pruneExpired(now)
		}
	}()
}

// PruneResponsesReplayStates applies retention and capacity changes immediately.
func PruneResponsesReplayStates(now time.Time) {
	limit, ttl := replayLimits()
	store := &responsesReplayStore
	store.Lock()
	defer store.Unlock()
	for _, entry := range store.entries {
		if !now.Before(entry.expiresAt) || now.Sub(entry.createdAt) >= ttl {
			store.remove(entry)
		}
	}
	store.trim(limit)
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

	limit, ttl := replayLimits()
	store := &responsesReplayStore
	store.Lock()
	store.trim(limit)
	entry := store.entries[key]
	now := time.Now()
	if entry != nil && (!now.Before(entry.expiresAt) || now.Sub(entry.createdAt) >= ttl) {
		store.remove(entry)
		entry = nil
	}
	if entry != nil {
		store.recent.MoveToFront(entry.recent)
	}
	store.Unlock()
	if entry == nil {
		return nil
	}
	state := cloneWSConversationState(entry.state)
	state.ReplayWindowItems = entry.window.items()
	state.httpWindow = entry.window
	return state
}

// The raw window is authoritative for HTTP replay. Keeping a second copy of
// the same conversation as normalized chat messages offers no extra fidelity.
func saveHTTPReplayTurn(apiKeyID, groupID int, requestModel string, state *wsConversationState, req *transformerModel.InternalLLMRequest, resp *transformerModel.InternalLLMResponse, ttl time.Duration) {
	if state == nil || req == nil || resp == nil || strings.TrimSpace(resp.ID) == "" {
		return
	}
	limit, _ := replayLimits()
	if limit == 0 || int64(len(req.RawInputItems))+int64(len(resp.RawResponsesOutputItems)) > limit {
		return
	}
	// A converted Chat response can have choices but no native Responses output.
	if len(resp.RawResponsesOutputItems) == 0 && len(resp.Choices) > 0 {
		output, err := openaiOutbound.MarshalResponsesInputItems(assistantMessagesFromResponse(resp))
		if err != nil || len(output) == 0 {
			return
		}
		converted := *resp
		converted.RawResponsesOutputItems = output
		resp = &converted
	}
	raw, ok := buildNextReplayWindow(state.ReplayWindowItems, req, resp)
	if !ok {
		return
	}
	if len(state.ReplayWindowItems) < 2 || !bytes.HasPrefix(raw, state.ReplayWindowItems[:len(state.ReplayWindowItems)-1]) {
		state.httpWindow = nil
	}
	state.ReplayWindowItems = raw
	state.LastResponseID = strings.TrimSpace(resp.ID)
	state.Transcript = nil
	storeResponsesReplayState(apiKeyID, groupID, requestModel, state, ttl)
}

func storeResponsesReplayState(apiKeyID, groupID int, requestModel string, state *wsConversationState, ttl time.Duration) {
	if state == nil {
		return
	}
	requestModel = strings.TrimSpace(requestModel)
	key := responsesReplayStateKey(apiKeyID, groupID, requestModel, state.LastResponseID)
	if key == "" {
		return
	}
	limit, maxTTL := replayLimits()
	if ttl <= 0 || ttl > maxTTL {
		ttl = maxTTL
	}
	snapshot := *state
	snapshot.RequestModel = requestModel
	snapshot.ReplayWindowItems = nil
	size := int64(estimateStateSize(&snapshot) + len(key) + 96)
	raw := bytes.TrimSpace(state.ReplayWindowItems)
	if size+int64(len(raw))+64 > limit {
		return
	}
	var window *replaySegment
	if len(raw) > 0 {
		if raw[0] != '[' || raw[len(raw)-1] != ']' {
			return
		}
		start := 0
		parent := state.httpWindow
		if parent != nil {
			start = parent.length
		}
		end := len(raw) - 1
		if start > end {
			return
		}
		window = &replaySegment{parent: parent, length: end, data: bytes.Clone(raw[start:end])}
		window.chainBytes = window.size()
		if parent != nil {
			window.chainBytes += parent.chainBytes
		}
		if size+window.chainBytes > limit {
			// An entry that cannot fit on its own must not evict other sessions.
			return
		}
	}

	now := time.Now()
	entry := &responsesReplayStateEntry{
		key: key, state: cloneWSConversationState(&snapshot), window: window,
		createdAt: now, expiresAt: now.Add(ttl), size: size,
	}
	store := &responsesReplayStore
	store.Lock()
	defer store.Unlock()
	// A parent may have been evicted during a slow upstream request. Charge
	// any segments that have become live again, including the shared prefix.
	for part := window; part != nil; part = part.parent {
		part.refs++
		if part.refs > 1 {
			break
		}
		store.totalSize += part.size()
	}
	if old := store.entries[key]; old != nil {
		store.remove(old)
	}
	entry.recent = store.recent.PushFront(entry)
	store.entries[key] = entry
	store.totalSize += size
	store.trim(limit)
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
	store.trim(0)
	store.Unlock()
}
