package relay

import (
	"container/list"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/xuanli27/octopus/internal/relay/balancer"
)

// open, click and find can refer to a result from an earlier search. Prefer
// the source that returned it, even if normal chat uses round-robin routing.
// Keep only a digest and routing IDs, never queries or search results.
type searchSession struct {
	apiKeyID, groupID int
	digest            [sha256.Size]byte
}

const (
	maxSearchSessions = 2048
	searchSessionTTL  = time.Hour
)

type searchPreference struct {
	session searchSession
	route   balancer.SessionEntry
}

var searchSessions = struct {
	sync.Mutex
	entries map[searchSession]*list.Element
	order   list.List // most recently successful first
}{entries: make(map[searchSession]*list.Element)}

func newSearchSession(apiKeyID, groupID int, id string) searchSession {
	if id == "" || apiKeyID <= 0 || groupID <= 0 {
		return searchSession{}
	}
	return searchSession{apiKeyID, groupID, sha256.Sum256([]byte(id))}
}

func (s searchSession) preferred() *balancer.SessionEntry {
	if s.apiKeyID == 0 {
		return nil
	}
	searchSessions.Lock()
	defer searchSessions.Unlock()
	if elem := searchSessions.entries[s]; elem != nil {
		route := elem.Value.(searchPreference).route
		if time.Since(route.Timestamp) < searchSessionTTL {
			return &route
		}
		searchSessions.order.Remove(elem)
		delete(searchSessions.entries, s)
	}
	return nil
}

func (s searchSession) remember(channelID, keyID int) {
	if s.apiKeyID == 0 {
		return
	}
	searchSessions.Lock()
	defer searchSessions.Unlock()
	pref := searchPreference{
		session: s,
		route:   balancer.SessionEntry{ChannelID: channelID, ChannelKeyID: keyID, Timestamp: time.Now()},
	}
	if elem := searchSessions.entries[s]; elem != nil {
		elem.Value = pref
		searchSessions.order.MoveToFront(elem)
		return
	}
	if len(searchSessions.entries) >= maxSearchSessions {
		oldest := searchSessions.order.Remove(searchSessions.order.Back()).(searchPreference)
		delete(searchSessions.entries, oldest.session)
	}
	searchSessions.entries[s] = searchSessions.order.PushFront(pref)
}
