package relay

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/xuanli27/octopus/internal/model"
)

// Keep unary and Responses V2 observations separate. Include routing settings
// (but not key usage counters or latency) so edits invalidate stale results.
type compactCacheKey struct {
	channelID int
	model     string
	v2        bool
}

type compactCapability struct {
	fingerprint [32]byte
	supported   bool
	expires     time.Time
}

var compactCapabilities = struct {
	sync.Mutex
	entries map[compactCacheKey]compactCapability
}{entries: make(map[compactCacheKey]compactCapability)}

func compactFingerprint(ch *model.Channel) [32]byte {
	config := []any{ch.Type, ch.GetBaseUrl(), ch.ProxyMode, ch.ProxyConfigID, ch.ParamOverride,
		ch.PromptSuffix, ch.CustomHeader, ch.CompactMode, ch.Model, ch.CustomModel}
	for _, k := range ch.Keys {
		config = append(config, k.ID, k.Enabled, k.ChannelKey)
	}
	data, _ := json.Marshal(config)
	return sha256.Sum256(data)
}

func (k compactCacheKey) unsupported(fingerprint [32]byte) bool {
	compactCapabilities.Lock()
	defer compactCapabilities.Unlock()
	entry, ok := compactCapabilities.entries[k]
	if !ok || entry.fingerprint != fingerprint || !time.Now().Before(entry.expires) {
		delete(compactCapabilities.entries, k)
		return false
	}
	return !entry.supported
}

func (k compactCacheKey) remember(fingerprint [32]byte, supported bool) {
	if k.channelID <= 0 {
		return
	}
	compactCapabilities.Lock()
	defer compactCapabilities.Unlock()
	entries := compactCapabilities.entries
	if len(entries) >= 8192 {
		for key := range entries {
			delete(entries, key)
			break
		}
	}
	entries[k] = compactCapability{fingerprint, supported, time.Now().Add(24 * time.Hour)}
}
