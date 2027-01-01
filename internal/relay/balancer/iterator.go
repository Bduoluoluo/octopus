package balancer

import (
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/xuanli27/octopus/internal/model"
)

// stickySource identifies why a candidate was promoted to the front.
type stickySource string

const (
	stickySourceNone        stickySource = ""
	stickySourcePreferred   stickySource = "preferred"    // HTTP/WS replay or explicit preference
	stickySourceSessionKeep stickySource = "session_keep" // group session stickiness
)

// Iterator 统一的负载均衡迭代器
// 内部编排：策略排序 + 粘性优先 + 决策追踪
type Iterator struct {
	candidates   []model.GroupItem
	index        int
	stickyIdx    int // 粘性通道在 candidates 中的位置，-1 表示无
	stickyKeyID  int
	stickySource stickySource
	mode         model.GroupMode
	modelName    string // 请求模型名（用于熔断检查）
	retryKeys    map[int]map[int]bool
	nextRound    map[int]map[int]bool

	// 内嵌追踪
	attempts []model.ChannelAttempt
	count    int
}

// NewIterator 创建负载均衡迭代器
// 自动处理：策略排序 + 粘性通道提前
func NewIterator(group model.Group, apiKeyID int, requestModel string) *Iterator {
	return NewIteratorWithPreference(group, apiKeyID, requestModel, nil)
}

// NewIteratorWithPreference 创建带优先通道偏好的负载均衡迭代器。
// preferred 非空时，会优先把指定通道提前到候选列表最前面。
func NewIteratorWithPreference(group model.Group, apiKeyID int, requestModel string, preferred *SessionEntry) *Iterator {
	it := &Iterator{
		candidates: GetBalancer(group.Mode).Candidates(group.Items),
		index:      -1,
		stickyIdx:  -1,
		mode:       group.Mode,
		modelName:  requestModel,
	}
	it.prefer(preferred, stickySourcePreferred)
	if it.stickyIdx < 0 && group.SessionKeepTime > 0 {
		ttl := time.Duration(group.SessionKeepTime) * time.Second
		it.prefer(GetSticky(apiKeyID, requestModel, ttl), stickySourceSessionKeep)
	}
	return it
}

func (it *Iterator) prefer(entry *SessionEntry, source stickySource) {
	if entry == nil || entry.ChannelID <= 0 {
		return
	}
	for index, item := range it.candidates {
		if item.ChannelID == entry.ChannelID {
			if index > 0 {
				copy(it.candidates[1:index+1], it.candidates[:index])
				it.candidates[0] = item
			}
			it.stickyIdx = 0
			it.stickyKeyID = entry.ChannelKeyID
			it.stickySource = source
			return
		}
	}
}

// Next 移动到下一个候选，返回 false 表示遍历完成
func (it *Iterator) Next() bool {
	it.index++
	for it.index < len(it.candidates) {
		if it.retryKeys == nil || len(it.retryKeys[it.index]) > 0 {
			return true
		}
		channelID := it.Item().ChannelID
		it.Skip(channelID, 0, fmt.Sprintf("channel_%d", channelID), "not eligible for retry")
		it.index++
	}
	return false
}

func (it *Iterator) ScheduleKeyRetry(keyID int) {
	if it.nextRound == nil {
		it.nextRound = make(map[int]map[int]bool)
	}
	if it.nextRound[it.index] == nil {
		it.nextRound[it.index] = make(map[int]bool)
	}
	it.nextRound[it.index][keyID] = true
}

func (it *Iterator) StartRetryRound() bool {
	if len(it.nextRound) == 0 {
		return false
	}
	it.retryKeys = it.nextRound
	it.nextRound = nil
	it.index = -1
	return true
}

// Item 返回当前候选的 GroupItem
func (it *Iterator) Item() model.GroupItem {
	return it.candidates[it.index]
}

// IsSticky 当前候选是否为粘性通道
func (it *Iterator) IsSticky() bool {
	return it.stickyIdx >= 0 && it.index == it.stickyIdx
}

func (it *Iterator) StickyKeyID() int {
	if !it.IsSticky() {
		return 0
	}
	return it.stickyKeyID
}

// Len 返回候选列表长度
func (it *Iterator) Len() int {
	return len(it.candidates)
}

// Index 返回当前迭代位置（0-based）
func (it *Iterator) Index() int {
	return it.index
}

// Mode 返回分组负载均衡模式
func (it *Iterator) Mode() model.GroupMode {
	return it.mode
}

// currentReason builds a human-readable selection reason for the current candidate.
func (it *Iterator) currentReason(channelKeyID int) string {
	if it.index < 0 || it.index >= len(it.candidates) {
		return ""
	}
	item := it.candidates[it.index]
	parts := []string{
		fmt.Sprintf("mode=%s", groupModeLabel(it.mode)),
		fmt.Sprintf("order=%d/%d", it.index+1, len(it.candidates)),
	}

	switch it.mode {
	case model.GroupModeFailover:
		parts = append(parts, fmt.Sprintf("priority=%d", item.Priority))
	case model.GroupModeWeighted:
		weight := item.Weight
		if weight <= 0 {
			weight = 1
		}
		parts = append(parts, fmt.Sprintf("weight=%d", weight))
	}

	if it.IsSticky() {
		switch it.stickySource {
		case stickySourcePreferred:
			parts = append(parts, "sticky=replay_or_preference")
		case stickySourceSessionKeep:
			parts = append(parts, "sticky=session_keep")
		default:
			parts = append(parts, "sticky=true")
		}
		if it.stickyKeyID > 0 && channelKeyID > 0 && channelKeyID != it.stickyKeyID {
			parts = append(parts, fmt.Sprintf("fallback_key=%d", channelKeyID))
		} else if it.stickyKeyID > 0 {
			parts = append(parts, fmt.Sprintf("sticky_key=%d", it.stickyKeyID))
		}
	}

	return strings.Join(parts, " ")
}

func groupModeLabel(mode model.GroupMode) string {
	switch mode {
	case model.GroupModeRoundRobin:
		return "round_robin"
	case model.GroupModeRandom:
		return "random"
	case model.GroupModeFailover:
		return "failover"
	case model.GroupModeWeighted:
		return "weighted"
	default:
		return fmt.Sprintf("mode_%d", int(mode))
	}
}

func (it *Iterator) baseAttempt(channelID, channelKeyID int, channelName string) model.ChannelAttempt {
	return model.ChannelAttempt{
		ChannelID:    channelID,
		ChannelKeyID: channelKeyID,
		ChannelName:  channelName,
		ModelName:    it.candidates[it.index].ModelName,
		AttemptNum:   it.count,
		Sticky:       it.IsSticky(),
		Reason:       it.currentReason(channelKeyID),
	}
}

// Skip 记录当前通道被跳过（通道禁用、无Key、类型不兼容等）
func (it *Iterator) Skip(channelID, channelKeyID int, channelName, msg string) {
	it.count++
	attempt := it.baseAttempt(channelID, channelKeyID, channelName)
	attempt.Status = model.AttemptSkipped
	attempt.Msg = msg
	it.attempts = append(it.attempts, attempt)
}

func (it *Iterator) ChannelKeys(channel *model.Channel) iter.Seq2[model.ChannelKey, int] {
	return it.ChannelKeysForCircuit(channel, it.Item().ModelName)
}

// ChannelKeysForCircuit lets an optional endpoint track its own failures
// without opening the circuit for ordinary requests to the same model.
func (it *Iterator) ChannelKeysForCircuit(channel *model.Channel, circuitModel string) iter.Seq2[model.ChannelKey, int] {
	return func(yield func(model.ChannelKey, int) bool) {
		keys := channel.OrderedKeys(model.ChannelKeySelectOptions{
			PreferredKeyID: it.StickyKeyID(),
			AllowedKeyIDs:  it.retryKeys[it.index],
		})
		if len(keys) == 0 {
			it.Skip(channel.ID, 0, channel.Name, "no available key")
			return
		}
		for index, key := range keys {
			if it.skipCircuitBreak(channel.ID, key.ID, channel.Name, circuitModel) {
				continue
			}
			if !yield(key, len(keys)-index-1) {
				return
			}
		}
	}
}

func (it *Iterator) skipCircuitBreak(channelID, channelKeyID int, channelName, modelName string) bool {
	tripped, remaining := IsTripped(channelID, channelKeyID, modelName)
	if !tripped {
		return false
	}
	msg := "circuit breaker tripped"
	if remaining > 0 {
		msg = fmt.Sprintf("circuit breaker tripped, remaining cooldown: %ds", int(remaining.Seconds()))
	}
	it.count++
	attempt := it.baseAttempt(channelID, channelKeyID, channelName)
	attempt.Status = model.AttemptCircuitBreak
	attempt.Msg = msg
	it.attempts = append(it.attempts, attempt)
	return true
}

// StartAttempt 开始一次真实转发尝试，返回 Span 用于记录结果
func (it *Iterator) StartAttempt(channelID, channelKeyID int, channelName string) *AttemptSpan {
	it.count++
	return &AttemptSpan{
		attempt:   it.baseAttempt(channelID, channelKeyID, channelName),
		startTime: time.Now(),
		iter:      it,
	}
}

// Attempts 返回所有决策记录（交给日志模块持久化）
func (it *Iterator) Attempts() []model.ChannelAttempt {
	return it.attempts
}

// AttemptSpan 管理单次通道尝试的生命周期（计时、状态、结果）
type AttemptSpan struct {
	attempt   model.ChannelAttempt
	startTime time.Time
	iter      *Iterator
	ended     bool
}

// End 结束尝试：设置状态，自动计算耗时，追加到 Iterator
func (s *AttemptSpan) End(status model.AttemptStatus, statusCode int, msg string) {
	if s.ended {
		return
	}
	s.ended = true
	s.attempt.Status = status
	s.attempt.Duration = int(time.Since(s.startTime).Milliseconds())
	s.attempt.Msg = msg
	s.iter.attempts = append(s.iter.attempts, s.attempt)
}

// Duration 返回从开始到现在的耗时
func (s *AttemptSpan) Duration() time.Duration {
	return time.Since(s.startTime)
}
