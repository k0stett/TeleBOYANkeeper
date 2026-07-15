package config

import (
	"testing"
	"time"
)

func TestDefaultLinkBase(t *testing.T) {
	t.Parallel()
	if got := defaultLinkBase(-1001234567890, "public_name"); got != "https://t.me/public_name" {
		t.Fatalf("public link = %q", got)
	}
	if got := defaultLinkBase(-1001234567890, ""); got != "https://t.me/c/1234567890" {
		t.Fatalf("private link = %q", got)
	}
}

func TestMessageLink(t *testing.T) {
	t.Parallel()
	c := Config{ChannelLinkBase: "https://t.me/example"}
	if got := c.MessageLink(42); got != "https://t.me/example/42" {
		t.Fatalf("link = %q", got)
	}
}

func TestChannelIDBoundary(t *testing.T) {
	t.Parallel()
	c := Config{
		ChannelID:           -1_000_000_000_001,
		RedisURL:            "redis://localhost:6379/0",
		ContentDir:          "/tmp/content",
		ChannelLinkBase:     "https://t.me/c/1",
		HistorySyncInterval: time.Minute,
		HistoryBatchSize:    100,
		BotPollTimeout:      50 * time.Second,
		HTTPTimeout:         20 * time.Second,
		HealthCacheTTL:      20 * time.Second,
		MaxDownloadBytes:    1,
		MaxImportImageBytes: 1,
		MaxExportJSONBytes:  1,
		MaxImagePixels:      1,
		SimilarityThreshold: 0.92,
		CandidateLimit:      1,
		AnalyzerMaxAttempts: 1,
	}
	if err := c.validateCommon(); err != nil {
		t.Fatalf("smallest valid channel ID rejected: %v", err)
	}
	c.ChannelID = -1_000_000_000_000
	if err := c.validateCommon(); err == nil {
		t.Fatal("expected non-channel Bot API ID to be rejected")
	}
}

func TestCollectorAllowsArchiveBackfillWithoutMTProtoKeys(t *testing.T) {
	t.Parallel()
	c := validTestConfig()
	c.BotToken = "123:token"
	c.RequireHistory = true
	if err := c.ValidateCollector(); err != nil {
		t.Fatalf("archive-only collector configuration rejected: %v", err)
	}
}

func TestImporterDoesNotRequireTelegramCredentials(t *testing.T) {
	t.Parallel()
	c := validTestConfig()
	if err := c.ValidateImporter(); err != nil {
		t.Fatalf("archive importer configuration rejected: %v", err)
	}
}

func TestImporterRequiresAllDatesConfirmation(t *testing.T) {
	t.Parallel()
	c := validTestConfig()
	c.ArchiveAllDatesConfirmed = false
	if err := c.ValidateImporter(); err == nil {
		t.Fatal("expected importer to require an explicit complete-date-range confirmation")
	}
}

func TestImporterRequiresPositiveImageLimit(t *testing.T) {
	t.Parallel()
	c := validTestConfig()
	c.MaxImportImageBytes = 0
	if err := c.ValidateImporter(); err == nil {
		t.Fatal("expected importer to require a positive archive image byte limit")
	}
}

func TestImportImageByteLimitEnvironment(t *testing.T) {
	t.Setenv("MAX_IMPORT_IMAGE_BYTES", "")
	got, err := envBytes("MAX_IMPORT_IMAGE_BYTES", 64<<20)
	if err != nil {
		t.Fatalf("default archive image byte limit: %v", err)
	}
	if got != 64<<20 {
		t.Fatalf("default archive image byte limit = %d, want %d", got, int64(64<<20))
	}

	t.Setenv("MAX_IMPORT_IMAGE_BYTES", "96MiB")
	got, err = envBytes("MAX_IMPORT_IMAGE_BYTES", 64<<20)
	if err != nil {
		t.Fatalf("configured archive image byte limit: %v", err)
	}
	if got != 96<<20 {
		t.Fatalf("configured archive image byte limit = %d, want %d", got, int64(96<<20))
	}
}

func TestDebugEnvironment(t *testing.T) {
	t.Setenv("DEBUG", "")
	debug, err := envBool("DEBUG", false)
	if err != nil || debug {
		t.Fatalf("default DEBUG = %v, %v", debug, err)
	}

	t.Setenv("DEBUG", "true")
	debug, err = envBool("DEBUG", false)
	if err != nil || !debug {
		t.Fatalf("enabled DEBUG = %v, %v", debug, err)
	}

	t.Setenv("DEBUG", "not-a-boolean")
	if _, err := envBool("DEBUG", false); err == nil {
		t.Fatal("invalid DEBUG value was accepted")
	}
}

func TestPrivateChatUserIDEnvironmentAndValidation(t *testing.T) {
	t.Setenv("PRIVATE_CHAT_USER_ID", "")
	userID, err := envInt64("PRIVATE_CHAT_USER_ID", 0)
	if err != nil || userID != 0 {
		t.Fatalf("default PRIVATE_CHAT_USER_ID = %d, %v", userID, err)
	}

	t.Setenv("PRIVATE_CHAT_USER_ID", "42424242")
	userID, err = envInt64("PRIVATE_CHAT_USER_ID", 0)
	if err != nil || userID != 42424242 {
		t.Fatalf("configured PRIVATE_CHAT_USER_ID = %d, %v", userID, err)
	}

	t.Setenv("PRIVATE_CHAT_USER_ID", "invalid")
	if _, err := envInt64("PRIVATE_CHAT_USER_ID", 0); err == nil {
		t.Fatal("invalid PRIVATE_CHAT_USER_ID was accepted")
	}

	cfg := validTestConfig()
	cfg.PrivateChatUserID = -1
	if err := cfg.validateCommon(); err == nil {
		t.Fatal("negative PRIVATE_CHAT_USER_ID was accepted")
	}
}

func validTestConfig() Config {
	return Config{
		ChannelID:                -1_001_234_567_890,
		RedisURL:                 "redis://localhost:6379/0",
		ContentDir:               "/tmp/content",
		ExportPath:               "/tmp/export",
		ChannelLinkBase:          "https://t.me/c/1234567890",
		HistorySyncInterval:      time.Minute,
		HistoryBatchSize:         100,
		BotPollTimeout:           50 * time.Second,
		HTTPTimeout:              20 * time.Second,
		HealthCacheTTL:           20 * time.Second,
		MaxDownloadBytes:         1,
		MaxImportImageBytes:      1,
		MaxExportJSONBytes:       1,
		MaxImagePixels:           1,
		SimilarityThreshold:      0.92,
		CandidateLimit:           1,
		AnalyzerMaxAttempts:      1,
		ArchiveAllDatesConfirmed: true,
	}
}
