package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

// Feature is the compact representation used by the image matcher. PixelHash
// is the SHA-256 of the normalized 128x128 pixels; PHash and DHash are the two
// perceptual hashes.
type Feature struct {
	MessageID int64  `json:"message_id"`
	Filename  string `json:"filename"`
	PixelHash string `json:"pixel_hash"`
	PHash     uint64 `json:"phash"`
	DHash     uint64 `json:"dhash"`
	Deleted   bool   `json:"deleted,omitempty"`
}

const featureSeparator = "|"

func encodeFeatureValue(f Feature) (string, error) {
	if strings.Contains(f.PixelHash, featureSeparator) {
		return "", errors.New("pixel hash contains reserved separator")
	}
	return f.PixelHash + featureSeparator +
		strconv.FormatUint(f.PHash, 16) + featureSeparator +
		strconv.FormatUint(f.DHash, 16), nil
}

func decodeFeatureValue(value string) (pixelHash string, pHash, dHash uint64, err error) {
	parts := strings.Split(value, featureSeparator)
	if len(parts) != 3 {
		return "", 0, 0, fmt.Errorf("invalid feature value: expected 3 fields, got %d", len(parts))
	}
	pHash, err = strconv.ParseUint(parts[1], 16, 64)
	if err != nil {
		return "", 0, 0, fmt.Errorf("parse phash: %w", err)
	}
	dHash, err = strconv.ParseUint(parts[2], 16, 64)
	if err != nil {
		return "", 0, 0, fmt.Errorf("parse dhash: %w", err)
	}
	return parts[0], pHash, dHash, nil
}

var upsertImageScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[5]) == 1 then
  return 0
end
local id = ARGV[1]
local filename = ARGV[2]
local feature = ARGV[3]
local event = ARGV[4]

redis.call('HSET', KEYS[1], id, filename)
redis.call('HSET', KEYS[2], id, feature)

local current_max = redis.call('GET', KEYS[3])
if (not current_max) or (tonumber(id) > tonumber(current_max)) then
  redis.call('SET', KEYS[3], id)
end

redis.call('PUBLISH', KEYS[4], event)
return 1
`)

// UpsertImage atomically updates all image indexes and publishes the complete
// feature to subscribers. Repeating an identical call is safe.
func (s *Store) UpsertImage(ctx context.Context, f Feature) error {
	if f.MessageID <= 0 {
		return fmt.Errorf("message ID must be positive, got %d", f.MessageID)
	}
	if f.Filename == "" {
		return errors.New("filename is required")
	}
	encoded, err := encodeFeatureValue(f)
	if err != nil {
		return err
	}
	event, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("marshal feature update: %w", err)
	}
	keys := []string{s.keys.messages, s.keys.features, s.keys.maxImageID, s.keys.updates, s.keys.archiveToken}
	result, err := upsertImageScript.Run(ctx, s.client, keys,
		strconv.FormatInt(f.MessageID, 10), f.Filename, encoded, event,
	).Int()
	if err != nil {
		return fmt.Errorf("upsert image %d: %w", f.MessageID, err)
	}
	if result == 0 {
		return ErrArchiveImportInProgress
	}
	return nil
}

var upsertArchiveImageScript = redis.NewScript(`
if redis.call('GET', KEYS[4]) ~= ARGV[4] then
  return 0
end

local id = ARGV[1]
redis.call('HSET', KEYS[1], id, ARGV[2])
redis.call('HSET', KEYS[2], id, ARGV[3])

local current_max = redis.call('GET', KEYS[3])
if (not current_max) or (tonumber(id) > tonumber(current_max)) then
  redis.call('SET', KEYS[3], id)
end

for i = 1, 4 do
  redis.call('PEXPIRE', KEYS[i], ARGV[5])
end

return 1
`)

// UpsertArchiveImage writes to generation-scoped staging indexes only while
// token still identifies the active importer. The canonical catalog is
// replaced atomically after a clean end of the complete export.
func (s *Store) UpsertArchiveImage(ctx context.Context, token string, f Feature) error {
	if token == "" {
		return errors.New("archive import token is required")
	}
	if f.MessageID <= 0 {
		return fmt.Errorf("message ID must be positive, got %d", f.MessageID)
	}
	if f.Filename == "" {
		return errors.New("filename is required")
	}
	encoded, err := encodeFeatureValue(f)
	if err != nil {
		return err
	}
	keys := []string{s.keys.archiveMessages, s.keys.archiveFeatures, s.keys.archiveMaxImageID, s.keys.archiveToken}
	result, err := upsertArchiveImageScript.Run(ctx, s.client, keys,
		strconv.FormatInt(f.MessageID, 10), f.Filename, encoded, token, archiveLeaseTTL.Milliseconds(),
	).Int()
	if err != nil {
		return fmt.Errorf("upsert archive image %d: %w", f.MessageID, err)
	}
	if result == 0 {
		return ErrArchiveImportSuperseded
	}
	return nil
}

var deleteImageScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[4]) == 1 then
  return -1
end
local filename = redis.call('HGET', KEYS[1], ARGV[1])
if not filename then
  return false
end
redis.call('HDEL', KEYS[1], ARGV[1])
redis.call('HDEL', KEYS[2], ARGV[1])
redis.call('PUBLISH', KEYS[3], ARGV[2])
return filename
`)

// DeleteImage removes a message that no longer contains an image and publishes
// a tombstone to live analyzer catalogs. The returned filename can be removed
// from the content volume; maxImageID remains a historical high-water mark.
func (s *Store) DeleteImage(ctx context.Context, messageID int64) (filename string, found bool, err error) {
	if messageID <= 0 {
		return "", false, fmt.Errorf("message ID must be positive, got %d", messageID)
	}
	event, err := json.Marshal(Feature{MessageID: messageID, Deleted: true})
	if err != nil {
		return "", false, fmt.Errorf("marshal image deletion: %w", err)
	}
	value, err := deleteImageScript.Run(ctx, s.client,
		[]string{s.keys.messages, s.keys.features, s.keys.updates, s.keys.archiveToken},
		strconv.FormatInt(messageID, 10), event,
	).Result()
	if blocked, ok := value.(int64); ok && blocked == -1 && err == nil {
		return "", false, ErrArchiveImportInProgress
	}
	if errors.Is(err, redis.Nil) || value == nil || value == false {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("delete image %d: %w", messageID, err)
	}
	filename, ok := value.(string)
	if !ok || filename == "" {
		return "", false, fmt.Errorf("delete image %d returned an invalid filename", messageID)
	}
	return filename, true, nil
}

// LoadFeatures loads the complete catalog ordered by ascending message ID.
// HSCAN and bounded HMGET batches avoid simultaneously materializing the ID
// set and two complete Redis hashes, which keeps analyzer startup within its
// memory budget for large archives.
func (s *Store) LoadFeatures(ctx context.Context) ([]Feature, error) {
	result := make([]Feature, 0, 1024)
	var cursor uint64
	for {
		pairs, next, err := s.client.HScan(ctx, s.keys.features, cursor, "*", 512).Result()
		if err != nil {
			return nil, fmt.Errorf("scan image features: %w", err)
		}
		if len(pairs)%2 != 0 {
			return nil, errors.New("scan image features returned an odd field/value count")
		}
		fields := make([]string, 0, len(pairs)/2)
		for i := 0; i < len(pairs); i += 2 {
			fields = append(fields, pairs[i])
		}
		if len(fields) != 0 {
			filenames, err := s.client.HMGet(ctx, s.keys.messages, fields...).Result()
			if err != nil {
				return nil, fmt.Errorf("load image filenames: %w", err)
			}
			for i, idText := range fields {
				id, err := strconv.ParseInt(idText, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("parse image ID %q: %w", idText, err)
				}
				filename, ok := filenames[i].(string)
				if !ok || filename == "" {
					return nil, fmt.Errorf("image %d has no filename", id)
				}
				pixel, phash, dhash, err := decodeFeatureValue(pairs[2*i+1])
				if err != nil {
					return nil, fmt.Errorf("decode feature for image %d: %w", id, err)
				}
				result = append(result, Feature{MessageID: id, Filename: filename, PixelHash: pixel, PHash: phash, DHash: dhash})
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].MessageID < result[j].MessageID })
	return result, nil
}

// MaxImageID returns zero for an empty catalog.
func (s *Store) MaxImageID(ctx context.Context) (int64, error) {
	id, err := getInt64(ctx, s.client, s.keys.maxImageID)
	if err != nil {
		return 0, fmt.Errorf("get maximum image ID: %w", err)
	}
	return id, nil
}

// Filename returns the stored filename for a channel message.
func (s *Store) Filename(ctx context.Context, messageID int64) (filename string, found bool, err error) {
	v, err := s.client.HGet(ctx, s.keys.messages, strconv.FormatInt(messageID, 10)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get image filename: %w", err)
	}
	return v, true, nil
}

// FeatureSubscription receives catalog changes published after it was opened.
// To avoid a load/subscribe race, callers should open the subscription first,
// then call LoadFeatures and merge subsequent updates by MessageID.
type FeatureSubscription struct {
	pubsub *redis.PubSub
}

// SubscribeUpdates opens a subscription and waits until Redis confirms it, so
// no update after this method returns is missed.
func (s *Store) SubscribeUpdates(ctx context.Context) (*FeatureSubscription, error) {
	pubsub := s.client.Subscribe(ctx, s.keys.updates)
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return nil, fmt.Errorf("subscribe to image updates: %w", err)
	}
	return &FeatureSubscription{pubsub: pubsub}, nil
}

func (s *FeatureSubscription) Next(ctx context.Context) (Feature, error) {
	message, err := s.pubsub.ReceiveMessage(ctx)
	if err != nil {
		return Feature{}, fmt.Errorf("receive image update: %w", err)
	}
	var feature Feature
	if err := json.Unmarshal([]byte(message.Payload), &feature); err != nil {
		return Feature{}, fmt.Errorf("decode image update: %w", err)
	}
	return feature, nil
}

func (s *FeatureSubscription) Close() error {
	if s == nil || s.pubsub == nil {
		return nil
	}
	return s.pubsub.Close()
}
