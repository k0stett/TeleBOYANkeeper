package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/botapi"
	"github.com/k0stett/teleboyankeeper/internal/config"
	"github.com/k0stett/teleboyankeeper/internal/content"
	"github.com/k0stett/teleboyankeeper/internal/health"
	"github.com/k0stett/teleboyankeeper/internal/history"
	"github.com/k0stett/teleboyankeeper/internal/imageproc"
	"github.com/k0stett/teleboyankeeper/internal/netx"
	"github.com/k0stett/teleboyankeeper/internal/publicpost"
	"github.com/k0stett/teleboyankeeper/internal/store"
	"github.com/k0stett/teleboyankeeper/internal/workerr"
)

type Collector struct {
	config  config.Config
	bot     *botapi.Client
	store   *store.Store
	content *content.Repository
	monitor *health.Monitor
	history *history.Runner
	logger  *slog.Logger

	processingError atomic.Value // string; non-empty while one update is failing
}

func New(cfg config.Config, bot *botapi.Client, data *store.Store, files *content.Repository, dial netx.DialFunc, logger *slog.Logger) (*Collector, error) {
	if bot == nil || data == nil || files == nil {
		return nil, errors.New("collector dependencies are incomplete")
	}
	if logger == nil {
		logger = slog.Default()
	}
	c := &Collector{config: cfg, bot: bot, store: data, content: files, logger: logger}
	c.processingError.Store("")

	checks := []health.Check{
		{Name: "redis", Run: data.Ping},
		{Name: "telegram_channel_access", Run: func(ctx context.Context) error {
			return bot.CheckChannelDirectMessages(ctx, cfg.ChannelID)
		}},
		{Name: "proxy", Run: func(ctx context.Context) error { return netx.CheckProxy(ctx, cfg.ProxyURL) }},
		{Name: "content_volume", Run: func(context.Context) error { return files.CheckWritable() }},
		{Name: "update_processing", Run: func(context.Context) error {
			if message := c.processingError.Load().(string); message != "" {
				return errors.New(message)
			}
			return nil
		}},
	}
	c.monitor = health.New("collector", cfg.HealthCacheTTL, cfg.HTTPTimeout, checks...)
	c.monitor.AddChecks(c.monitor.HeartbeatCheck(cfg.BotPollTimeout + 45*time.Second))

	if cfg.HistoryEnabled() {
		runner, err := history.New(history.Config{
			APIID:           cfg.APIID,
			APIHash:         cfg.APIHash,
			SessionFile:     cfg.SessionFile,
			ChannelID:       cfg.MTProtoChannelID(),
			ChannelUsername: cfg.ChannelUsername,
			BatchSize:       cfg.HistoryBatchSize,
			SyncInterval:    cfg.HistorySyncInterval,
			MaxFileBytes:    cfg.MaxDownloadBytes,
			Dial:            dial,
			State:           data,
			Sink:            c.storeImage,
			OnSync: func(err error) {
				if err != nil {
					logger.Error("history synchronization failed", "error", err)
				} else {
					logger.Info("history synchronization completed")
				}
			},
			OnSkip: func(messageID int64, err error) {
				logger.Warn("channel image skipped permanently", "message_id", messageID, "error", err)
			},
		})
		if err != nil {
			return nil, err
		}
		c.history = runner
		if cfg.RequireHistory {
			maxAge := 2*cfg.HistorySyncInterval + 2*time.Minute
			c.monitor.AddChecks(health.Check{Name: "history_ready", Run: func(ctx context.Context) error {
				ready, err := data.CatalogReady(ctx)
				if err != nil {
					return err
				}
				if ready {
					return nil
				}
				return runner.Status().Check(maxAge)
			}})
		}
	} else if cfg.RequireHistory {
		// A Telegram Desktop archive importer can satisfy the full-history gate
		// without MTProto credentials by marking the durable catalog ready.
		c.monitor.AddChecks(health.Check{Name: "catalog_ready", Run: func(ctx context.Context) error {
			ready, err := data.CatalogReady(ctx)
			if err != nil {
				return err
			}
			if !ready {
				return errors.New("full catalog is not ready; run import-export or configure MTProto")
			}
			return nil
		}})
	}
	return c, nil
}

func (c *Collector) Run(ctx context.Context) error {
	if err := c.content.Ensure(); err != nil {
		return fmt.Errorf("prepare content volume: %w", err)
	}
	if err := c.store.Ping(ctx); err != nil {
		return err
	}
	// getUpdates and webhooks are mutually exclusive. Keep pending updates so a
	// migration to this service does not throw away the Bot API's 24-hour queue.
	if err := c.bot.DeleteWebhook(ctx); err != nil {
		return fmt.Errorf("disable Telegram webhook: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	healthErr := make(chan error, 1)
	go func() { healthErr <- health.Serve(runCtx, c.config.HealthAddr, c.monitor.Handler()) }()

	if c.history != nil {
		go c.runHistory(runCtx)
	} else if c.config.RequireHistory {
		c.logger.Warn("MTProto is disabled; waiting for a Telegram Desktop archive import to satisfy full-history readiness")
	} else {
		c.logger.Warn("historical backfill is disabled; only new channel posts will be collected")
	}

	pollErr := make(chan error, 1)
	go func() { pollErr <- c.poll(runCtx) }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-healthErr:
		if err == nil && ctx.Err() != nil {
			return nil
		}
		if err == nil {
			return errors.New("collector health server stopped unexpectedly")
		}
		return fmt.Errorf("collector health server: %w", err)
	case err := <-pollErr:
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
}

func (c *Collector) runHistory(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := c.history.Run(ctx)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		c.logger.Error("MTProto history worker stopped", "error", err, "retry_in", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (c *Collector) poll(ctx context.Context) error {
	offset, err := c.store.GetUpdateOffset(ctx)
	if err != nil {
		return err
	}
	backoff := time.Second
	timeoutSeconds := int(c.config.BotPollTimeout / time.Second)
	for {
		c.monitor.Touch()
		updates, err := c.bot.GetUpdates(ctx, offset, timeoutSeconds)
		c.monitor.Touch()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.logger.Error("Telegram getUpdates failed", "error", err, "retry_in", backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		processingFailed := false
		for _, update := range updates {
			if err := c.processUpdate(ctx, update); err != nil {
				c.processingError.Store(fmt.Sprintf("update %d is failing: %v", update.UpdateID, err))
				c.logger.Error("failed to persist Telegram update", "update_id", update.UpdateID, "error", err)
				// Do not confirm the offset. The same update is safely retried.
				processingFailed = true
				break
			}
			offset = update.UpdateID + 1
			if err := c.store.SetUpdateOffset(ctx, offset); err != nil {
				c.processingError.Store(fmt.Sprintf("cannot persist Bot API offset: %v", err))
				return err
			}
			c.processingError.Store("")
		}
		if processingFailed {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func (c *Collector) processUpdate(ctx context.Context, update botapi.Update) error {
	if post := firstMessage(update.ChannelPost, update.EditedChannelPost); post != nil {
		if post.Chat.ID != c.config.ChannelID {
			return nil
		}
		if err := c.store.SetLastSeenPostID(ctx, post.MessageID); err != nil {
			return err
		}
		fileID, _, _, ok := post.ImageFile()
		if !ok {
			if update.EditedChannelPost != nil {
				return c.removeStoredImage(ctx, post.MessageID)
			}
			return nil
		}
		data, err := c.bot.DownloadFile(ctx, fileID, c.config.MaxDownloadBytes)
		if err != nil {
			if botapi.IsPermanentFileError(err) {
				c.logger.Warn("channel image skipped permanently", "message_id", post.MessageID, "error", err)
				if update.EditedChannelPost != nil {
					return c.removeStoredImage(ctx, post.MessageID)
				}
				return nil
			}
			return fmt.Errorf("download channel image %d: %w", post.MessageID, err)
		}
		if err := c.storeImage(ctx, post.MessageID, data, ""); err != nil {
			if workerr.IsPermanent(err) {
				c.logger.Warn("channel image skipped permanently", "message_id", post.MessageID, "error", err)
				if update.EditedChannelPost != nil {
					return c.removeStoredImage(ctx, post.MessageID)
				}
				return nil
			}
			return err
		}
		return nil
	}

	message := firstMessage(update.Message, update.EditedMessage)
	if message == nil {
		return nil
	}
	route, allowed := classifyImageRequest(message, c.config.PrivateChatUserID)
	if !allowed {
		return nil
	}
	job, ok := buildImageRequestJob(update.UpdateID, message, route)
	if !ok {
		return nil
	}
	_, err := c.store.EnqueueDM(ctx, job)
	return err
}

func buildImageRequestJob(updateID int64, message *botapi.Message, route imageRequestRoute) (store.DMJob, bool) {
	if message == nil {
		return store.DMJob{}, false
	}
	job := store.DMJob{
		JobID:           fmt.Sprintf("message:%d:%d", message.Chat.ID, message.MessageID),
		UpdateID:        updateID,
		Source:          route.Source,
		SenderUserID:    route.SenderUserID,
		ChatID:          message.Chat.ID,
		MessageID:       message.MessageID,
		TopicID:         route.TopicID,
		MessageThreadID: route.MessageThreadID,
		MediaGroupID:    message.MediaGroupID,
	}
	if fileID, uniqueID, mimeType, ok := message.ImageFile(); ok {
		job.FileID = fileID
		job.FileUniqueID = uniqueID
		job.MIMEType = mimeType
		return job, true
	}
	ref, ok := publicpost.FindOne(message.Text, message.Caption)
	if !ok {
		return store.DMJob{}, false
	}
	job.PublicPostUsername = ref.Username
	job.PublicPostMessageID = ref.MessageID
	return job, true
}

type imageRequestRoute struct {
	Source          store.DMSource
	SenderUserID    int64
	TopicID         int64
	MessageThreadID int64
}

func classifyImageRequest(message *botapi.Message, privateChatUserID int64) (imageRequestRoute, bool) {
	if message.Chat.IsDirectMessages && message.DirectMessagesTopic != nil && message.DirectMessagesTopic.TopicID > 0 {
		return imageRequestRoute{
			Source:  store.DMSourceChannelDirectMessages,
			TopicID: message.DirectMessagesTopic.TopicID,
		}, true
	}
	if privateChatUserID <= 0 || message.Chat.IsDirectMessages || message.DirectMessagesTopic != nil {
		return imageRequestRoute{}, false
	}
	if message.Chat.Type != "private" || message.Chat.ID != privateChatUserID || message.From == nil {
		return imageRequestRoute{}, false
	}
	if message.From.ID != privateChatUserID || message.From.IsBot || message.SenderChat != nil {
		return imageRequestRoute{}, false
	}
	return imageRequestRoute{
		Source:          store.DMSourceOwnerPrivateChat,
		SenderUserID:    message.From.ID,
		MessageThreadID: message.MessageThreadID,
	}, true
}

func (c *Collector) removeStoredImage(ctx context.Context, messageID int64) error {
	filename, found, err := c.store.DeleteImage(ctx, messageID)
	if err != nil {
		return err
	}
	if found {
		if err := c.content.Remove(filename); err != nil {
			// The authoritative catalog is already correct. An orphaned 128x128
			// thumbnail is harmless and can be cleaned up offline.
			c.logger.Warn("obsolete thumbnail could not be removed", "message_id", messageID, "error", err)
		}
	}
	return nil
}

func (c *Collector) storeImage(ctx context.Context, messageID int64, data []byte, _ string) error {
	processed, err := imageproc.ProcessBytes(data, imageproc.Limits{
		MaxBytes:  c.config.MaxDownloadBytes,
		MaxPixels: uint64(c.config.MaxImagePixels),
	})
	if err != nil {
		return workerr.Permanent(err)
	}
	filename, err := c.content.WritePNG(messageID, processed.Feature.PixelHash, processed.PNG)
	if err != nil {
		return err
	}
	return c.store.UpsertImage(ctx, store.Feature{
		MessageID: messageID,
		Filename:  filename,
		PixelHash: processed.Feature.PixelHash,
		PHash:     processed.Feature.PHash,
		DHash:     processed.Feature.DHash,
	})
}

func firstMessage(primary, secondary *botapi.Message) *botapi.Message {
	if primary != nil {
		return primary
	}
	return secondary
}
