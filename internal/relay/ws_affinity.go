package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
	"gorm.io/gorm/clause"
)

const wsAffinityMaxTTL = time.Hour

type wsAffinityScope struct {
	APIKeyID     int
	GroupID      int
	RequestModel string
	ResponseID   string
}

type wsAffinityEntry struct {
	ChannelID     int
	ChannelKeyID  int
	UpstreamModel string
	ExpiresAt     time.Time
}

type dbWSAffinityStore struct {
	hot sync.Map // string -> wsAffinityEntry
}

var defaultWSAffinityStore dbWSAffinityStore

func getWSAffinityStore() *dbWSAffinityStore {
	return &defaultWSAffinityStore
}

func (s *dbWSAffinityStore) pruneExpired(now time.Time) {
	s.hot.Range(func(key, value any) bool {
		entry := value.(wsAffinityEntry)
		if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt) {
			s.hot.CompareAndDelete(key, entry)
		}
		return true
	})
}

func (s *dbWSAffinityStore) Get(ctx context.Context, scope wsAffinityScope) (*wsAffinityEntry, bool) {
	key, hash, ok := normalizeWSAffinityScope(scope)
	if !ok {
		return nil, false
	}
	now := time.Now()
	if cached, found := s.hot.Load(key); found {
		entry := cached.(wsAffinityEntry)
		if entry.ExpiresAt.IsZero() || now.Before(entry.ExpiresAt) {
			return &entry, true
		}
		s.hot.CompareAndDelete(key, entry)
	}

	dbConn := db.GetDB()
	if dbConn == nil {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var record model.WSResponseAffinity
	if err := dbConn.WithContext(ctx).
		Where("api_key_id = ? AND group_id = ? AND request_model = ? AND response_id_hash = ?", scope.APIKeyID, scope.GroupID, strings.TrimSpace(scope.RequestModel), hash).
		First(&record).Error; err != nil {
		return nil, false
	}
	if !record.ExpiresAt.IsZero() && !now.Before(record.ExpiresAt) {
		_ = dbConn.WithContext(ctx).Where("expires_at <= ?", now).Delete(&record).Error
		return nil, false
	}
	entry := wsAffinityEntry{
		ChannelID:     record.ChannelID,
		ChannelKeyID:  record.ChannelKeyID,
		UpstreamModel: strings.TrimSpace(record.UpstreamModel),
		ExpiresAt:     record.ExpiresAt,
	}
	cached, _ := s.hot.LoadOrStore(key, entry)
	entry = cached.(wsAffinityEntry)
	return &entry, true
}

func (s *dbWSAffinityStore) Set(ctx context.Context, scope wsAffinityScope, entry wsAffinityEntry, ttl time.Duration) error {
	key, hash, ok := normalizeWSAffinityScope(scope)
	if !ok || entry.ChannelID <= 0 || entry.ChannelKeyID <= 0 {
		return nil
	}
	if ttl <= 0 || ttl > wsAffinityMaxTTL {
		ttl = wsAffinityMaxTTL
	}
	expiresAt := time.Now().Add(ttl)
	entry.ExpiresAt = expiresAt
	entry.UpstreamModel = strings.TrimSpace(entry.UpstreamModel)
	s.hot.Store(key, entry)

	dbConn := db.GetDB()
	if dbConn == nil {
		return fmt.Errorf("db is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	record := model.WSResponseAffinity{
		APIKeyID:       scope.APIKeyID,
		GroupID:        scope.GroupID,
		RequestModel:   strings.TrimSpace(scope.RequestModel),
		ResponseIDHash: hash,
		ChannelID:      entry.ChannelID,
		ChannelKeyID:   entry.ChannelKeyID,
		UpstreamModel:  entry.UpstreamModel,
		ExpiresAt:      expiresAt,
	}
	return dbConn.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "api_key_id"},
			{Name: "group_id"},
			{Name: "request_model"},
			{Name: "response_id_hash"},
		},
		DoUpdates: clause.AssignmentColumns([]string{"channel_id", "channel_key_id", "upstream_model", "expires_at", "updated_at"}),
	}).Create(&record).Error
}

func (s *dbWSAffinityStore) Delete(ctx context.Context, scope wsAffinityScope) error {
	key, hash, ok := normalizeWSAffinityScope(scope)
	if !ok {
		return nil
	}
	s.hot.Delete(key)
	dbConn := db.GetDB()
	if dbConn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return dbConn.WithContext(ctx).
		Where("api_key_id = ? AND group_id = ? AND request_model = ? AND response_id_hash = ?", scope.APIKeyID, scope.GroupID, strings.TrimSpace(scope.RequestModel), hash).
		Delete(&model.WSResponseAffinity{}).Error
}

func normalizeWSAffinityScope(scope wsAffinityScope) (cacheKey string, responseHash string, ok bool) {
	requestModel := strings.TrimSpace(scope.RequestModel)
	responseID := strings.TrimSpace(scope.ResponseID)
	if scope.APIKeyID <= 0 || scope.GroupID <= 0 || requestModel == "" || responseID == "" {
		return "", "", false
	}
	responseHash = hashWSResponseID(responseID)
	cacheKey = fmt.Sprintf("%d:%d:%s:%s", scope.APIKeyID, scope.GroupID, requestModel, responseHash)
	return cacheKey, responseHash, true
}

func hashWSResponseID(responseID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(responseID)))
	return hex.EncodeToString(sum[:])
}

func resetWSAffinityStoreForTest() {
	defaultWSAffinityStore.hot.Clear()
}
