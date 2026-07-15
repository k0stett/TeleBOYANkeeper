package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const archiveLeaseTTL = 10 * time.Minute

var (
	ErrArchiveImportInProgress = errors.New("Telegram Desktop archive import is in progress")
	ErrArchiveImportSuperseded = errors.New("Telegram Desktop archive import was superseded by another importer")
)

func (s *Store) GetUpdateOffset(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.updateOffset)
	if err != nil {
		return 0, fmt.Errorf("get Bot API update offset: %w", err)
	}
	return v, nil
}

func (s *Store) SetUpdateOffset(ctx context.Context, offset int64) error {
	if err := s.client.Set(ctx, s.keys.updateOffset, offset, 0).Err(); err != nil {
		return fmt.Errorf("set Bot API update offset: %w", err)
	}
	return nil
}

func (s *Store) GetHistoryCursor(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.historyCursor)
	if err != nil {
		return 0, fmt.Errorf("get history cursor: %w", err)
	}
	return v, nil
}

func (s *Store) SetHistoryCursor(ctx context.Context, id int64) error {
	if err := s.client.Set(ctx, s.keys.historyCursor, id, 0).Err(); err != nil {
		return fmt.Errorf("set history cursor: %w", err)
	}
	return nil
}

func (s *Store) GetBackfillOffset(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.backfillOffset)
	if err != nil {
		return 0, fmt.Errorf("get backfill offset: %w", err)
	}
	return v, nil
}

func (s *Store) SetBackfillOffset(ctx context.Context, id int64) error {
	if err := s.client.Set(ctx, s.keys.backfillOffset, id, 0).Err(); err != nil {
		return fmt.Errorf("set backfill offset: %w", err)
	}
	return nil
}

func (s *Store) GetBackfillSnapshot(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.backfillSnapshot)
	if err != nil {
		return 0, fmt.Errorf("get backfill snapshot: %w", err)
	}
	return v, nil
}

func (s *Store) SetBackfillSnapshot(ctx context.Context, id int64) error {
	if err := s.client.Set(ctx, s.keys.backfillSnapshot, id, 0).Err(); err != nil {
		return fmt.Errorf("set backfill snapshot: %w", err)
	}
	return nil
}

var completeBackfillScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[5]) == 1 then
  return 0
end
local current = redis.call('GET', KEYS[1])
if (not current) or (tonumber(ARGV[1]) > tonumber(current)) then
  redis.call('SET', KEYS[1], ARGV[1])
end
redis.call('SET', KEYS[2], '1')
redis.call('DEL', KEYS[3], KEYS[4])
redis.call('INCR', KEYS[6])
return 1
`)

// CompleteBackfill atomically publishes the resulting cursor, marks the
// catalog ready, and removes resumable backfill state.
func (s *Store) CompleteBackfill(ctx context.Context, cursor int64) error {
	keys := []string{s.keys.historyCursor, s.keys.catalogReady, s.keys.backfillOffset, s.keys.backfillSnapshot, s.keys.archiveToken, s.keys.catalogGeneration}
	result, err := completeBackfillScript.Run(ctx, s.client, keys, strconv.FormatInt(cursor, 10)).Int()
	if err != nil {
		return fmt.Errorf("complete history backfill: %w", err)
	}
	if result == 0 {
		return ErrArchiveImportInProgress
	}
	return nil
}

var beginArchiveBackfillScript = redis.NewScript(`
redis.call('DEL', KEYS[3], KEYS[4], KEYS[5])
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('DEL', KEYS[2])
redis.call('INCR', KEYS[6])
return 1
`)

// BeginArchiveBackfill closes the completeness gate and returns a generation
// token. A new invocation supersedes an interrupted or parallel importer;
// stale generations can no longer publish image indexes or readiness.
func (s *Store) BeginArchiveBackfill(ctx context.Context) (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate archive import token: %w", err)
	}
	token := hex.EncodeToString(random)
	if err := beginArchiveBackfillScript.Run(ctx, s.client,
		[]string{
			s.keys.archiveToken, s.keys.catalogReady,
			s.keys.archiveMessages, s.keys.archiveFeatures, s.keys.archiveMaxImageID,
			s.keys.catalogGeneration,
		}, token, archiveLeaseTTL.Milliseconds(),
	).Err(); err != nil {
		return "", fmt.Errorf("begin archive backfill: %w", err)
	}
	return token, nil
}

var keepArchiveBackfillAliveScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
for i = 1, 4 do
  if redis.call('EXISTS', KEYS[i]) == 1 then
    redis.call('PEXPIRE', KEYS[i], ARGV[2])
  end
end
return 1
`)

// KeepArchiveBackfillAlive renews the current importer lease and any staging
// indexes. If a process is killed, the lease expires so live/MTProto writes are
// not blocked indefinitely; a later Begin removes abandoned staging data.
func (s *Store) KeepArchiveBackfillAlive(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("archive import token is required")
	}
	keys := []string{s.keys.archiveToken, s.keys.archiveMessages, s.keys.archiveFeatures, s.keys.archiveMaxImageID}
	result, err := keepArchiveBackfillAliveScript.Run(ctx, s.client, keys, token, archiveLeaseTTL.Milliseconds()).Int()
	if err != nil {
		return fmt.Errorf("renew archive backfill lease: %w", err)
	}
	if result == 0 {
		return ErrArchiveImportSuperseded
	}
	return nil
}

var abortArchiveBackfillScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('DEL', KEYS[1], KEYS[2], KEYS[3], KEYS[4])
  return 1
end
return 0
`)

// AbortArchiveBackfill releases this generation without reopening readiness.
// It is safe after a superseding importer because only the current token can
// be removed.
func (s *Store) AbortArchiveBackfill(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("archive import token is required")
	}
	keys := []string{s.keys.archiveToken, s.keys.archiveMessages, s.keys.archiveFeatures, s.keys.archiveMaxImageID}
	if err := abortArchiveBackfillScript.Run(ctx, s.client, keys, token).Err(); err != nil {
		return fmt.Errorf("abort archive backfill: %w", err)
	}
	return nil
}

var completeArchiveBackfillScript = redis.NewScript(`
if redis.call('GET', KEYS[7]) ~= ARGV[1] then
  return 0
end
local has_messages = redis.call('EXISTS', KEYS[9])
local has_features = redis.call('EXISTS', KEYS[10])
local has_max = redis.call('EXISTS', KEYS[11])
if has_messages ~= has_features or has_messages ~= has_max then
  return -1
end
redis.call('DEL', KEYS[1], KEYS[2], KEYS[3])
if has_messages == 1 then
  redis.call('RENAME', KEYS[9], KEYS[1])
  redis.call('RENAME', KEYS[10], KEYS[2])
  redis.call('RENAME', KEYS[11], KEYS[3])
  redis.call('PERSIST', KEYS[1])
  redis.call('PERSIST', KEYS[2])
  redis.call('PERSIST', KEYS[3])
end
for i = 4, 5 do
  local current = redis.call('GET', KEYS[i])
  if (not current) or (tonumber(ARGV[2]) > tonumber(current)) then
    redis.call('SET', KEYS[i], ARGV[2])
  end
end
redis.call('SET', KEYS[6], '1')
redis.call('DEL', KEYS[7])
redis.call('INCR', KEYS[8])
return 1
`)

// CompleteArchiveBackfill atomically swaps staged image indexes into the
// canonical catalog, advances both channel high-water marks, and publishes
// readiness after a complete Telegram Desktop export was imported. It leaves
// MTProto resume state untouched so the mechanisms can be used independently.
func (s *Store) CompleteArchiveBackfill(ctx context.Context, token string, maxMessageID int64) error {
	if token == "" {
		return errors.New("archive import token is required")
	}
	if maxMessageID <= 0 {
		return fmt.Errorf("archive maximum message ID must be positive, got %d", maxMessageID)
	}
	keys := []string{
		s.keys.messages, s.keys.features, s.keys.maxImageID,
		s.keys.historyCursor, s.keys.lastSeenPostID, s.keys.catalogReady,
		s.keys.archiveToken, s.keys.catalogGeneration,
		s.keys.archiveMessages, s.keys.archiveFeatures, s.keys.archiveMaxImageID,
	}
	result, err := completeArchiveBackfillScript.Run(ctx, s.client, keys, token, strconv.FormatInt(maxMessageID, 10)).Int()
	if err != nil {
		return fmt.Errorf("complete archive backfill: %w", err)
	}
	if result == 0 {
		return ErrArchiveImportSuperseded
	}
	if result == -1 {
		return errors.New("archive staging indexes are inconsistent")
	}
	return nil
}

func (s *Store) CatalogReady(ctx context.Context) (bool, error) {
	v, err := s.client.Get(ctx, s.keys.catalogReady).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get catalog readiness: %w", err)
	}
	return v == "1", nil
}

// CatalogGeneration changes whenever a complete backfill generation becomes
// visible. Analyzer uses it to detect an import that started and finished while
// one DM image was being processed.
func (s *Store) CatalogGeneration(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.catalogGeneration)
	if err != nil {
		return 0, fmt.Errorf("get catalog generation: %w", err)
	}
	return v, nil
}

var setMaximumScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if (not current) or (tonumber(ARGV[1]) > tonumber(current)) then
  redis.call('SET', KEYS[1], ARGV[1])
  return 1
end
return 0
`)

// SetLastSeenPostID advances the high-water mark and never moves it backwards.
func (s *Store) SetLastSeenPostID(ctx context.Context, id int64) error {
	if err := setMaximumScript.Run(ctx, s.client, []string{s.keys.lastSeenPostID}, strconv.FormatInt(id, 10)).Err(); err != nil {
		return fmt.Errorf("set last seen post ID: %w", err)
	}
	return nil
}

func (s *Store) GetLastSeenPostID(ctx context.Context) (int64, error) {
	v, err := getInt64(ctx, s.client, s.keys.lastSeenPostID)
	if err != nil {
		return 0, fmt.Errorf("get last seen post ID: %w", err)
	}
	return v, nil
}
