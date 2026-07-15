package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config contains the complete runtime configuration shared by the collector,
// analyzer and the one-shot MTProto authorization command.
type Config struct {
	BotToken          string
	BotAPIBaseURL     string
	ProxyURL          string
	RedisURL          string
	ChannelID         int64
	PrivateChatUserID int64
	ChannelUsername   string
	ChannelLinkBase   string

	ContentDir  string
	SessionFile string
	ExportPath  string
	APIID       int
	APIHash     string
	Phone       string

	HealthAddr               string
	HistorySyncInterval      time.Duration
	HistoryBatchSize         int
	BotPollTimeout           time.Duration
	HTTPTimeout              time.Duration
	HealthCacheTTL           time.Duration
	MaxDownloadBytes         int64
	MaxImportImageBytes      int64
	MaxExportJSONBytes       int64
	MaxImagePixels           int64
	PHashThreshold           int
	DHashThreshold           int
	SimilarityThreshold      float64
	CandidateLimit           int
	AnalyzerMaxAttempts      int
	RequireHistory           bool
	ArchiveAllDatesConfirmed bool
	Debug                    bool
}

func Load() (Config, error) {
	var c Config
	var err error

	c.BotToken = strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	c.BotAPIBaseURL = envString("TELEGRAM_BOT_API_URL", "https://api.telegram.org")
	c.ProxyURL = strings.TrimSpace(os.Getenv("TELEGRAM_PROXY_URL"))
	c.RedisURL = envString("REDIS_URL", "redis://redis:6379/0")
	c.ChannelUsername = strings.TrimPrefix(strings.TrimSpace(os.Getenv("TARGET_CHANNEL_USERNAME")), "@")
	c.ChannelLinkBase = strings.TrimRight(strings.TrimSpace(os.Getenv("TARGET_CHANNEL_LINK_BASE")), "/")
	c.ContentDir = envString("CONTENT_DIR", "/data/content")
	c.SessionFile = envString("TELEGRAM_SESSION_FILE", "/data/session/user.json")
	c.ExportPath = envString("TELEGRAM_EXPORT_PATH", "/import/export")
	c.APIHash = strings.TrimSpace(os.Getenv("TELEGRAM_API_HASH"))
	c.Phone = strings.TrimSpace(os.Getenv("TELEGRAM_PHONE"))
	c.HealthAddr = envString("HEALTH_ADDR", ":8080")

	if c.ChannelID, err = envInt64Required("TARGET_CHANNEL_ID"); err != nil {
		return Config{}, err
	}
	if c.PrivateChatUserID, err = envInt64("PRIVATE_CHAT_USER_ID", 0); err != nil {
		return Config{}, err
	}
	if c.APIID, err = envInt("TELEGRAM_API_ID", 0); err != nil {
		return Config{}, err
	}
	if c.HistorySyncInterval, err = envDuration("HISTORY_SYNC_INTERVAL", 15*time.Minute); err != nil {
		return Config{}, err
	}
	if c.HistoryBatchSize, err = envInt("HISTORY_BATCH_SIZE", 100); err != nil {
		return Config{}, err
	}
	if c.BotPollTimeout, err = envDuration("BOT_POLL_TIMEOUT", 50*time.Second); err != nil {
		return Config{}, err
	}
	if c.HTTPTimeout, err = envDuration("HTTP_TIMEOUT", 20*time.Second); err != nil {
		return Config{}, err
	}
	if c.HealthCacheTTL, err = envDuration("HEALTH_CACHE_TTL", 20*time.Second); err != nil {
		return Config{}, err
	}
	if c.MaxDownloadBytes, err = envBytes("MAX_DOWNLOAD_BYTES", 20<<20); err != nil {
		return Config{}, err
	}
	if c.MaxImportImageBytes, err = envBytes("MAX_IMPORT_IMAGE_BYTES", 64<<20); err != nil {
		return Config{}, err
	}
	if c.MaxExportJSONBytes, err = envBytes("MAX_EXPORT_JSON_BYTES", 8<<30); err != nil {
		return Config{}, err
	}
	if c.MaxImagePixels, err = envInt64("MAX_IMAGE_PIXELS", 8_000_000); err != nil {
		return Config{}, err
	}
	if c.PHashThreshold, err = envInt("PHASH_THRESHOLD", 10); err != nil {
		return Config{}, err
	}
	if c.DHashThreshold, err = envInt("DHASH_THRESHOLD", 14); err != nil {
		return Config{}, err
	}
	if c.SimilarityThreshold, err = envFloat("SIMILARITY_THRESHOLD", 0.92); err != nil {
		return Config{}, err
	}
	if c.CandidateLimit, err = envInt("CANDIDATE_LIMIT", 32); err != nil {
		return Config{}, err
	}
	if c.AnalyzerMaxAttempts, err = envInt("ANALYZER_MAX_ATTEMPTS", 5); err != nil {
		return Config{}, err
	}
	if c.RequireHistory, err = envBool("REQUIRE_HISTORY", true); err != nil {
		return Config{}, err
	}
	if c.ArchiveAllDatesConfirmed, err = envBool("ARCHIVE_ALL_DATES_CONFIRMED", false); err != nil {
		return Config{}, err
	}
	if c.Debug, err = envBool("DEBUG", false); err != nil {
		return Config{}, err
	}

	if c.ChannelLinkBase == "" {
		c.ChannelLinkBase = defaultLinkBase(c.ChannelID, c.ChannelUsername)
	}

	return c, c.validateCommon()
}

func (c Config) ValidateCollector() error {
	if err := c.validateCommon(); err != nil {
		return err
	}
	if c.BotToken == "" {
		return fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}
	return nil
}

func (c Config) ValidateAnalyzer() error {
	if err := c.validateCommon(); err != nil {
		return err
	}
	if c.BotToken == "" {
		return fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}
	return nil
}

func (c Config) ValidateAuth() error {
	if c.APIID <= 0 || c.APIHash == "" {
		return fmt.Errorf("TELEGRAM_API_ID and TELEGRAM_API_HASH are required for auth")
	}
	if c.Phone == "" {
		return fmt.Errorf("TELEGRAM_PHONE is required for auth")
	}
	if c.SessionFile == "" {
		return fmt.Errorf("TELEGRAM_SESSION_FILE is required for auth")
	}
	return nil
}

// ValidateImporter validates the one-shot Telegram Desktop JSON archive import.
// It deliberately does not require a bot token or MTProto application keys.
func (c Config) ValidateImporter() error {
	if err := c.validateCommon(); err != nil {
		return err
	}
	if c.ExportPath == "" {
		return fmt.Errorf("TELEGRAM_EXPORT_PATH is required for import-export")
	}
	if c.MaxExportJSONBytes < 1 {
		return fmt.Errorf("MAX_EXPORT_JSON_BYTES must be positive")
	}
	if !c.ArchiveAllDatesConfirmed {
		return fmt.Errorf("ARCHIVE_ALL_DATES_CONFIRMED=true is required after exporting the complete date range")
	}
	return nil
}

func (c Config) HistoryEnabled() bool {
	return c.APIID > 0 && c.APIHash != ""
}

// MTProtoChannelID converts a Bot API channel ID (-100...) into the positive
// MTProto channel ID used by gotd.
func (c Config) MTProtoChannelID() int64 {
	return -c.ChannelID - 1_000_000_000_000
}

func (c Config) MessageLink(messageID int64) string {
	return fmt.Sprintf("%s/%d", c.ChannelLinkBase, messageID)
}

func (c Config) validateCommon() error {
	if c.ChannelID > -1_000_000_000_001 {
		return fmt.Errorf("TARGET_CHANNEL_ID must be a Bot API channel ID in -100... form")
	}
	if c.PrivateChatUserID < 0 {
		return fmt.Errorf("PRIVATE_CHAT_USER_ID must be positive or zero")
	}
	if c.RedisURL == "" {
		return fmt.Errorf("REDIS_URL is required")
	}
	if c.ContentDir == "" {
		return fmt.Errorf("CONTENT_DIR is required")
	}
	if (c.APIID > 0) != (c.APIHash != "") {
		return fmt.Errorf("TELEGRAM_API_ID and TELEGRAM_API_HASH must be set together")
	}
	if c.HistoryBatchSize < 1 || c.HistoryBatchSize > 100 {
		return fmt.Errorf("HISTORY_BATCH_SIZE must be between 1 and 100")
	}
	if c.HistorySyncInterval <= 0 || c.HTTPTimeout <= 0 || c.HealthCacheTTL <= 0 {
		return fmt.Errorf("history, HTTP, and health durations must be positive")
	}
	if c.BotPollTimeout < time.Second || c.BotPollTimeout > 60*time.Second {
		return fmt.Errorf("BOT_POLL_TIMEOUT must be between 1s and 60s")
	}
	if c.MaxDownloadBytes < 1 || c.MaxImportImageBytes < 1 || c.MaxExportJSONBytes < 1 || c.MaxImagePixels < 1 {
		return fmt.Errorf("download, import image, export JSON, and pixel limits must be positive")
	}
	if c.PHashThreshold < 0 || c.PHashThreshold > 64 || c.DHashThreshold < 0 || c.DHashThreshold > 64 {
		return fmt.Errorf("hash thresholds must be between 0 and 64")
	}
	if math.IsNaN(c.SimilarityThreshold) || math.IsInf(c.SimilarityThreshold, 0) || c.SimilarityThreshold < 0 || c.SimilarityThreshold > 1 {
		return fmt.Errorf("SIMILARITY_THRESHOLD must be between 0 and 1")
	}
	if c.CandidateLimit < 1 || c.AnalyzerMaxAttempts < 1 {
		return fmt.Errorf("candidate and retry limits must be positive")
	}
	if c.ChannelLinkBase == "" {
		return fmt.Errorf("unable to derive TARGET_CHANNEL_LINK_BASE")
	}
	return nil
}

func defaultLinkBase(channelID int64, username string) string {
	if username != "" {
		return "https://t.me/" + username
	}
	internal := -channelID - 1_000_000_000_000
	if internal <= 0 {
		return ""
	}
	return fmt.Sprintf("https://t.me/c/%d", internal)
}

func envString(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envInt64Required(key string) (int64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return 0, fmt.Errorf("%s is required", key)
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return parsed, nil
}

func envInt(key string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return parsed, nil
}

func envInt64(key string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return parsed, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration: %w", key, err)
	}
	return parsed, nil
}

func envFloat(key string, fallback float64) (float64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a number: %w", key, err)
	}
	return parsed, nil
}

func envBool(key string, fallback bool) (bool, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", key, err)
	}
	return parsed, nil
}

func envBytes(key string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	multiplier := int64(1)
	upper := strings.ToUpper(value)
	for suffix, factor := range map[string]int64{"KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "KB": 1_000, "MB": 1_000_000, "GB": 1_000_000_000} {
		if strings.HasSuffix(upper, suffix) {
			multiplier = factor
			value = strings.TrimSpace(value[:len(value)-len(suffix)])
			break
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 || n > (1<<63-1)/multiplier {
		return 0, fmt.Errorf("%s must be a positive byte count (for example 20MiB)", key)
	}
	return n * multiplier, nil
}
