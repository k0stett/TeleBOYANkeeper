package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// Run with REDIS_TEST_URL=redis://127.0.0.1:6379/15. The test uses a unique
// channel namespace and removes only those keys; it never flushes a database.
func TestRedisImageAndQueueIntegration(t *testing.T) {
	rawURL := os.Getenv("REDIS_TEST_URL")
	if rawURL == "" {
		t.Skip("REDIS_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	channelID := -time.Now().UnixNano()
	s, err := New(Config{URL: rawURL, ChannelID: channelID})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer cleanupIntegrationKeys(s)

	sub, err := s.SubscribeUpdates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	first := Feature{MessageID: 20, Filename: "20.png", PixelHash: "bb", PHash: 2, DHash: 3}
	second := Feature{MessageID: 10, Filename: "10.png", PixelHash: "aa", PHash: 4, DHash: 5}
	if err := s.UpsertImage(ctx, first); err != nil {
		t.Fatal(err)
	}
	if event, err := sub.Next(ctx); err != nil || event.MessageID != first.MessageID || event.Deleted {
		t.Fatalf("upsert event = %#v, %v", event, err)
	}
	if err := s.UpsertImage(ctx, second); err != nil {
		t.Fatal(err)
	}
	features, err := s.LoadFeatures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(features) != 2 || features[0].MessageID != 10 || features[1].MessageID != 20 {
		t.Fatalf("features are not sorted: %#v", features)
	}
	filename, found, err := s.DeleteImage(ctx, first.MessageID)
	if err != nil || !found || filename != first.Filename {
		t.Fatalf("DeleteImage = %q, %v, %v", filename, found, err)
	}
	// Consume the second upsert event before the deletion tombstone.
	if _, err := sub.Next(ctx); err != nil {
		t.Fatal(err)
	}
	if event, err := sub.Next(ctx); err != nil || event.MessageID != first.MessageID || !event.Deleted {
		t.Fatalf("delete event = %#v, %v", event, err)
	}

	// Archive completion publishes readiness and monotonically advances both
	// cursors without disturbing an in-progress MTProto backfill.
	if err := s.SetBackfillOffset(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackfillSnapshot(ctx, 99); err != nil {
		t.Fatal(err)
	}
	firstToken, err := s.BeginArchiveBackfill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteArchiveBackfill(ctx, firstToken, 20); err != nil {
		t.Fatal(err)
	}
	staleToken, err := s.BeginArchiveBackfill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	activeToken, err := s.BeginArchiveBackfill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.KeepArchiveBackfillAlive(ctx, staleToken); !errors.Is(err, ErrArchiveImportSuperseded) {
		t.Fatalf("stale KeepArchiveBackfillAlive error = %v", err)
	}
	if err := s.KeepArchiveBackfillAlive(ctx, activeToken); err != nil {
		t.Fatal(err)
	}
	if ready, err := s.CatalogReady(ctx); err != nil || ready {
		t.Fatalf("CatalogReady while archive import is in progress = %v, %v", ready, err)
	}
	if err := s.UpsertArchiveImage(ctx, staleToken, Feature{
		MessageID: 30, Filename: "30.png", PixelHash: "cc", PHash: 6, DHash: 7,
	}); !errors.Is(err, ErrArchiveImportSuperseded) {
		t.Fatalf("stale UpsertArchiveImage error = %v", err)
	}
	if err := s.UpsertImage(ctx, Feature{
		MessageID: 40, Filename: "40.png", PixelHash: "dd", PHash: 8, DHash: 9,
	}); !errors.Is(err, ErrArchiveImportInProgress) {
		t.Fatalf("concurrent UpsertImage error = %v", err)
	}
	if _, _, err := s.DeleteImage(ctx, second.MessageID); !errors.Is(err, ErrArchiveImportInProgress) {
		t.Fatalf("concurrent DeleteImage error = %v", err)
	}
	if err := s.CompleteArchiveBackfill(ctx, staleToken, 30); !errors.Is(err, ErrArchiveImportSuperseded) {
		t.Fatalf("stale CompleteArchiveBackfill error = %v", err)
	}
	if err := s.CompleteBackfill(ctx, 30); !errors.Is(err, ErrArchiveImportInProgress) {
		t.Fatalf("concurrent CompleteBackfill error = %v", err)
	}
	archiveFeature := Feature{MessageID: 8, Filename: "8.png", PixelHash: "ee", PHash: 10, DHash: 11}
	if err := s.UpsertArchiveImage(ctx, activeToken, archiveFeature); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteArchiveBackfill(ctx, activeToken, 10); err != nil {
		t.Fatal(err)
	}
	features, err = s.LoadFeatures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(features) != 1 || features[0] != archiveFeature {
		t.Fatalf("archive did not atomically replace canonical catalog: %#v", features)
	}
	if ready, err := s.CatalogReady(ctx); err != nil || !ready {
		t.Fatalf("CatalogReady = %v, %v", ready, err)
	}
	if generation, err := s.CatalogGeneration(ctx); err != nil || generation != 5 {
		t.Fatalf("CatalogGeneration = %d, %v", generation, err)
	}
	if cursor, err := s.GetHistoryCursor(ctx); err != nil || cursor != 20 {
		t.Fatalf("GetHistoryCursor = %d, %v", cursor, err)
	}
	if lastSeen, err := s.GetLastSeenPostID(ctx); err != nil || lastSeen != 20 {
		t.Fatalf("GetLastSeenPostID = %d, %v", lastSeen, err)
	}
	if offset, err := s.GetBackfillOffset(ctx); err != nil || offset != 7 {
		t.Fatalf("GetBackfillOffset after archive import = %d, %v", offset, err)
	}
	if snapshot, err := s.GetBackfillSnapshot(ctx); err != nil || snapshot != 99 {
		t.Fatalf("GetBackfillSnapshot after archive import = %d, %v", snapshot, err)
	}

	jobs := []DMJob{
		{JobID: "one", ChatID: -1, MessageID: 1, TopicID: 1, FileID: "f1"},
		{JobID: "two", ChatID: -1, MessageID: 2, TopicID: 1, FileID: "f2"},
	}
	for _, job := range jobs {
		if added, err := s.EnqueueDM(ctx, job); err != nil || !added {
			t.Fatalf("enqueue %s = %v, %v", job.JobID, added, err)
		}
	}
	job, err := s.TakeDM(ctx, time.Second)
	if err != nil || job.JobID != "one" {
		t.Fatalf("first take = %#v, %v", job, err)
	}
	if err := s.RetryDM(ctx, job, "transient"); err != nil {
		t.Fatal(err)
	}
	job, err = s.TakeDM(ctx, time.Second)
	if err != nil || job.JobID != "one" || job.Attempts != 1 {
		t.Fatalf("retry take = %#v, %v", job, err)
	}
	if err := s.AckDM(ctx, job); err != nil {
		t.Fatal(err)
	}
	job, err = s.TakeDM(ctx, time.Second)
	if err != nil || job.JobID != "two" {
		t.Fatalf("second take = %#v, %v", job, err)
	}
	if recovered, err := s.RecoverPending(ctx); err != nil || recovered != 1 {
		t.Fatalf("RecoverPending = %d, %v", recovered, err)
	}
	job, err = s.TakeDM(ctx, time.Second)
	if err != nil || job.JobID != "two" {
		t.Fatalf("recovered take = %#v, %v", job, err)
	}
}

func cleanupIntegrationKeys(s *Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, s.keys.prefix+"*", 128).Result()
		if err != nil {
			return
		}
		if len(keys) != 0 {
			_ = s.client.Del(ctx, keys...).Err()
		}
		cursor = next
		if cursor == 0 {
			return
		}
	}
}
