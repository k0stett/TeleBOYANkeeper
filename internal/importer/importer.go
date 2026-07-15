// Package importer commits a Telegram Desktop export to the canonical image
// repository and Redis catalog.
package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/exportimport"
	"github.com/k0stett/teleboyankeeper/internal/imageproc"
	"github.com/k0stett/teleboyankeeper/internal/store"
)

// Reader is the streaming subset exposed by exportimport.Reader.
type Reader interface {
	Metadata() exportimport.Metadata
	Next() (exportimport.Message, error)
}

// State is the durable catalog subset used by a one-shot archive import.
type State interface {
	Ping(context.Context) error
	BeginArchiveBackfill(context.Context) (string, error)
	KeepArchiveBackfillAlive(context.Context, string) error
	AbortArchiveBackfill(context.Context, string) error
	UpsertArchiveImage(context.Context, string, store.Feature) error
	CompleteArchiveBackfill(context.Context, string, int64) error
}

// Content stores normalized PNG files.
type Content interface {
	Ensure() error
	WritePNG(messageID int64, pixelHash string, data []byte) (string, error)
}

type Config struct {
	ChannelID      int64
	MaxImageBytes  int64
	MaxImagePixels int64
}

type Stats struct {
	Messages     int64
	Images       int64
	MaxMessageID int64
}

// Run imports a complete, individual-channel Telegram Desktop JSON export.
// Catalog readiness is published only after the iterator reaches a clean EOF.
// Retrying the same export is safe because filenames and Redis writes are
// deterministic. The caller must keep collector and analyzer stopped while it
// runs so a stale export cannot overwrite a newer live edit.
func Run(ctx context.Context, cfg Config, source Reader, state State, content Content, logger *slog.Logger) (Stats, error) {
	if source == nil || state == nil || content == nil {
		return Stats{}, errors.New("archive importer dependencies are incomplete")
	}
	if cfg.ChannelID <= 0 {
		return Stats{}, fmt.Errorf("archive importer channel ID must be positive, got %d", cfg.ChannelID)
	}
	if cfg.MaxImageBytes <= 0 || cfg.MaxImagePixels <= 0 {
		return Stats{}, errors.New("archive importer image limits must be positive")
	}
	if logger == nil {
		logger = slog.Default()
	}

	metadata := source.Metadata()
	if metadata.ID != cfg.ChannelID {
		return Stats{}, fmt.Errorf("export channel ID %d does not match configured channel ID %d", metadata.ID, cfg.ChannelID)
	}
	if metadata.Type != "public_channel" && metadata.Type != "private_channel" {
		return Stats{}, fmt.Errorf("export type %q is not a Telegram channel", metadata.Type)
	}
	if err := state.Ping(ctx); err != nil {
		return Stats{}, err
	}
	if err := content.Ensure(); err != nil {
		return Stats{}, fmt.Errorf("prepare content volume: %w", err)
	}
	token, err := state.BeginArchiveBackfill(ctx)
	if err != nil {
		return Stats{}, err
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := state.AbortArchiveBackfill(abortCtx, token); err != nil {
			logger.Error("failed to release interrupted archive generation", "error", err)
		}
	}()

	var stats Stats
	var previousID int64
	nextLeaseRefresh := time.Now().Add(time.Minute)
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if time.Now().After(nextLeaseRefresh) {
			if err := state.KeepArchiveBackfillAlive(ctx, token); err != nil {
				return stats, err
			}
			nextLeaseRefresh = time.Now().Add(time.Minute)
		}
		message, err := source.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("read Telegram export after message %d: %w", previousID, err)
		}
		if message.ID <= previousID {
			return stats, fmt.Errorf("export message IDs are not strictly increasing: %d follows %d", message.ID, previousID)
		}
		previousID = message.ID
		stats.Messages++
		stats.MaxMessageID = message.ID

		if message.MediaError != "" || (message.Image != nil && message.Image.State == exportimport.ImageUnavailable) {
			reason := message.MediaError
			if reason == "" {
				reason = message.Image.UnavailableReason
			}
			return stats, fmt.Errorf("message %d image is absent from the export (%s); export Photos and Files for all dates with a sufficient size limit", message.ID, reason)
		}
		if message.Image == nil {
			continue
		}
		if message.Image.State != exportimport.ImageLoaded {
			return stats, fmt.Errorf("message %d has unknown exported image state %q", message.ID, message.Image.State)
		}

		processed, err := imageproc.ProcessBytes(message.Image.Data, imageproc.Limits{
			MaxBytes:  cfg.MaxImageBytes,
			MaxPixels: uint64(cfg.MaxImagePixels),
		})
		if err != nil {
			return stats, fmt.Errorf("process message %d image %q: %w", message.ID, message.Image.Path, err)
		}
		filename, err := content.WritePNG(message.ID, processed.Feature.PixelHash, processed.PNG)
		if err != nil {
			return stats, fmt.Errorf("store message %d image: %w", message.ID, err)
		}
		if err := state.UpsertArchiveImage(ctx, token, store.Feature{
			MessageID: message.ID,
			Filename:  filename,
			PixelHash: processed.Feature.PixelHash,
			PHash:     processed.Feature.PHash,
			DHash:     processed.Feature.DHash,
		}); err != nil {
			return stats, fmt.Errorf("index message %d image: %w", message.ID, err)
		}
		stats.Images++
		if stats.Messages%1000 == 0 {
			logger.Info("Telegram export import progress", "messages", stats.Messages, "images", stats.Images, "last_message_id", stats.MaxMessageID)
		}
	}

	if stats.Messages == 0 || stats.MaxMessageID <= 0 {
		return stats, errors.New("Telegram export contains no messages; catalog remains not ready")
	}
	if err := state.CompleteArchiveBackfill(ctx, token, stats.MaxMessageID); err != nil {
		return stats, err
	}
	completed = true
	return stats, nil
}
