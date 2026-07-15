// Package store contains the durable Redis state used by TeleBOYANkeeper.
//
// Every key is versioned and scoped by Telegram channel ID.  The channel ID is
// also used as a Redis Cluster hash tag, so all keys touched by a Lua script are
// guaranteed to belong to the same slot.
package store

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const namespace = "teleboyankeeper:v1"

// Config configures a Store. URL, when set, is parsed using redis.ParseURL;
// explicitly set timeout and pool fields override values parsed from it.
type Config struct {
	URL       string
	Addr      string
	Username  string
	Password  string
	DB        int
	ChannelID int64

	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	PoolSize     int
	TLSConfig    *tls.Config
}

// Store is a channel-scoped Redis store. It is safe for concurrent use.
type Store struct {
	client redis.UniversalClient
	keys   keyspace
}

// New constructs a Store and its Redis client. It does not perform network IO;
// callers can use Ping to verify connectivity.
func New(cfg Config) (*Store, error) {
	var opts *redis.Options
	var err error
	if cfg.URL != "" {
		opts, err = redis.ParseURL(cfg.URL)
		if err != nil {
			return nil, fmt.Errorf("parse redis URL: %w", err)
		}
	} else {
		opts = &redis.Options{
			Addr:      cfg.Addr,
			Username:  cfg.Username,
			Password:  cfg.Password,
			DB:        cfg.DB,
			TLSConfig: cfg.TLSConfig,
		}
		if opts.Addr == "" {
			opts.Addr = "127.0.0.1:6379"
		}
	}

	// These fields are useful with either a URL or discrete settings. Zero
	// deliberately means "use go-redis's default".
	if cfg.DialTimeout != 0 {
		opts.DialTimeout = cfg.DialTimeout
	}
	if cfg.ReadTimeout != 0 {
		opts.ReadTimeout = cfg.ReadTimeout
	}
	if cfg.WriteTimeout != 0 {
		opts.WriteTimeout = cfg.WriteTimeout
	}
	if cfg.PoolSize != 0 {
		opts.PoolSize = cfg.PoolSize
	}
	if cfg.TLSConfig != nil {
		opts.TLSConfig = cfg.TLSConfig
	}

	return NewWithClient(redis.NewClient(opts), cfg.ChannelID), nil
}

// NewWithClient builds a Store around an existing client. Store.Close closes
// that client too. This is primarily useful for tests and custom Redis setups.
func NewWithClient(client redis.UniversalClient, channelID int64) *Store {
	return &Store{client: client, keys: newKeyspace(channelID)}
}

func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.client == nil {
		return errors.New("redis store is not initialized")
	}
	if err := s.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.client == nil {
		return nil
	}
	return s.client.Close()
}

type keyspace struct {
	prefix string

	messages   string
	features   string
	maxImageID string
	updates    string

	updateOffset      string
	historyCursor     string
	backfillOffset    string
	backfillSnapshot  string
	archiveToken      string
	archiveMessages   string
	archiveFeatures   string
	archiveMaxImageID string
	catalogReady      string
	catalogGeneration string
	lastSeenPostID    string

	dmReady    string
	dmPending  string
	dmDead     string
	dmSeen     string
	dmStatuses string
}

func newKeyspace(channelID int64) keyspace {
	prefix := namespace + ":{channel:" + strconv.FormatInt(channelID, 10) + "}"
	return keyspace{
		prefix: prefix,

		messages:   prefix + ":images:messages",
		features:   prefix + ":images:features",
		maxImageID: prefix + ":images:max_id",
		updates:    prefix + ":images:updates",

		updateOffset:      prefix + ":bot:update_offset",
		historyCursor:     prefix + ":history:cursor",
		backfillOffset:    prefix + ":history:backfill_offset",
		backfillSnapshot:  prefix + ":history:backfill_snapshot",
		archiveToken:      prefix + ":history:archive_token",
		archiveMessages:   prefix + ":history:archive_stage:messages",
		archiveFeatures:   prefix + ":history:archive_stage:features",
		archiveMaxImageID: prefix + ":history:archive_stage:max_id",
		catalogReady:      prefix + ":history:catalog_ready",
		catalogGeneration: prefix + ":history:catalog_generation",
		lastSeenPostID:    prefix + ":history:last_seen_post_id",

		dmReady:    prefix + ":dm:ready",
		dmPending:  prefix + ":dm:pending",
		dmDead:     prefix + ":dm:dead",
		dmSeen:     prefix + ":dm:seen",
		dmStatuses: prefix + ":dm:statuses",
	}
}

func getInt64(ctx context.Context, client redis.Cmdable, key string) (int64, error) {
	v, err := client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s as int64: %w", key, err)
	}
	return n, nil
}
