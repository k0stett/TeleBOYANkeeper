package analyzer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/botapi"
	"github.com/k0stett/teleboyankeeper/internal/catalog"
	"github.com/k0stett/teleboyankeeper/internal/config"
	"github.com/k0stett/teleboyankeeper/internal/content"
	"github.com/k0stett/teleboyankeeper/internal/health"
	"github.com/k0stett/teleboyankeeper/internal/imageproc"
	"github.com/k0stett/teleboyankeeper/internal/netx"
	"github.com/k0stett/teleboyankeeper/internal/publicpost"
	"github.com/k0stett/teleboyankeeper/internal/store"
	"github.com/k0stett/teleboyankeeper/internal/workerr"
)

const successMessage = "Проверка боянометром пройдена успешно."

type Analyzer struct {
	config      config.Config
	bot         *botapi.Client
	store       *store.Store
	content     *content.Repository
	publicPosts publicPostFetcher
	catalog     *catalog.Catalog
	monitor     *health.Monitor
	logger      *slog.Logger

	catalogGeneration atomic.Int64

	validatedDMChats      map[int64]bool
	validatedPrivateChats map[int64]bool
}

type publicPostFetcher interface {
	DownloadImage(context.Context, publicpost.Ref, int64) ([]byte, bool, error)
}

type matchResult struct {
	Match              store.Feature
	Found              bool
	Exact              bool
	Reason             string
	Search             catalog.SearchStats
	SelectedCandidates int
	ComparedCandidates int
	BestCandidate      catalog.Candidate
	BestSimilarity     imageproc.Similarity
	HasBest            bool
}

func New(cfg config.Config, bot *botapi.Client, data *store.Store, files *content.Repository, posts publicPostFetcher, logger *slog.Logger) (*Analyzer, error) {
	if bot == nil || data == nil || files == nil || posts == nil {
		return nil, errors.New("analyzer dependencies are incomplete")
	}
	if logger == nil {
		logger = slog.Default()
	}
	a := &Analyzer{
		config: cfg, bot: bot, store: data, content: files, publicPosts: posts,
		catalog: catalog.New(), logger: logger,
		validatedDMChats: make(map[int64]bool), validatedPrivateChats: make(map[int64]bool),
	}
	a.monitor = health.New("analyzer", cfg.HealthCacheTTL, cfg.HTTPTimeout,
		health.Check{Name: "redis", Run: data.Ping},
		health.Check{Name: "telegram_channel_access", Run: func(ctx context.Context) error {
			return bot.CheckChannelDirectMessages(ctx, cfg.ChannelID)
		}},
		health.Check{Name: "proxy", Run: func(ctx context.Context) error { return netx.CheckProxy(ctx, cfg.ProxyURL) }},
		health.Check{Name: "content_volume", Run: func(context.Context) error { return files.CheckReadable() }},
		health.Check{Name: "catalog", Run: func(context.Context) error {
			if !a.catalog.Loaded() {
				return errors.New("image catalog has not loaded")
			}
			return nil
		}},
	)
	if cfg.RequireHistory {
		a.monitor.AddChecks(health.Check{Name: "catalog_ready", Run: func(ctx context.Context) error {
			ready, err := data.CatalogReady(ctx)
			if err != nil {
				return err
			}
			if !ready {
				return errors.New("full image catalog is not ready")
			}
			return nil
		}})
	}
	// A public-post request may sequentially fetch the widget, fetch its CDN
	// image and call sendMessage. Keep the heartbeat above those three HTTP
	// deadlines so Docker does not report a healthy but busy worker as stalled.
	workerMaxAge := 3*cfg.HTTPTimeout + 2*cfg.BotPollTimeout + 30*time.Second
	a.monitor.AddChecks(a.monitor.HeartbeatCheck(workerMaxAge))
	return a, nil
}

func (a *Analyzer) Run(ctx context.Context) error {
	if err := a.store.Ping(ctx); err != nil {
		return err
	}
	if err := a.content.CheckReadable(); err != nil {
		return fmt.Errorf("content volume: %w", err)
	}
	if err := a.initializeCatalog(ctx); err != nil {
		return err
	}
	if recovered, err := a.store.RecoverPending(ctx); err != nil {
		return err
	} else if recovered > 0 {
		a.logger.Warn("recovered jobs left by a previous analyzer", "count", recovered)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	healthErr := make(chan error, 1)
	go func() { healthErr <- health.Serve(runCtx, a.config.HealthAddr, a.monitor.Handler()) }()
	workerErr := make(chan error, 1)
	go func() { workerErr <- a.work(runCtx) }()

	select {
	case <-ctx.Done():
		return nil
	case err := <-healthErr:
		if err == nil && ctx.Err() != nil {
			return nil
		}
		if err == nil {
			return errors.New("analyzer health server stopped unexpectedly")
		}
		return fmt.Errorf("analyzer health server: %w", err)
	case err := <-workerErr:
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
}

func (a *Analyzer) initializeCatalog(ctx context.Context) error {
	subscription, err := a.store.SubscribeUpdates(ctx)
	if err != nil {
		return err
	}
	count, err := a.reloadCatalog(ctx)
	if err != nil {
		_ = subscription.Close()
		return err
	}
	a.logger.Info("image catalog loaded", "images", count, "generation", a.catalogGeneration.Load())
	go a.watchCatalog(ctx, subscription)
	return nil
}

func (a *Analyzer) reloadCatalog(ctx context.Context) (int, error) {
	for {
		if err := a.waitForCatalogReady(ctx); err != nil {
			return 0, err
		}
		generationBefore, err := a.store.CatalogGeneration(ctx)
		if err != nil {
			return 0, err
		}
		features, err := a.store.LoadFeatures(ctx)
		if err != nil {
			return 0, err
		}
		generationAfter, err := a.store.CatalogGeneration(ctx)
		if err != nil {
			return 0, err
		}
		if a.config.RequireHistory {
			ready, err := a.store.CatalogReady(ctx)
			if err != nil {
				return 0, err
			}
			if !ready || generationBefore != generationAfter {
				continue
			}
		}
		a.catalog.Replace(features)
		a.catalogGeneration.Store(generationAfter)
		return len(features), nil
	}
}

func (a *Analyzer) watchCatalog(ctx context.Context, subscription *store.FeatureSubscription) {
	defer func() { _ = subscription.Close() }()
	for {
		feature, err := subscription.Next(ctx)
		if err == nil {
			a.catalog.Upsert(feature)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		a.logger.Error("catalog subscription interrupted", "error", err)
		_ = subscription.Close()

		for ctx.Err() == nil {
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			fresh, subErr := a.store.SubscribeUpdates(ctx)
			if subErr != nil {
				a.logger.Error("catalog resubscribe failed", "error", subErr)
				continue
			}
			count, loadErr := a.reloadCatalog(ctx)
			if loadErr != nil {
				_ = fresh.Close()
				a.logger.Error("catalog reload failed", "error", loadErr)
				continue
			}
			a.logger.Info("image catalog reloaded after subscription recovery", "images", count, "generation", a.catalogGeneration.Load())
			subscription = fresh
			break
		}
	}
}

func (a *Analyzer) work(ctx context.Context) error {
	for {
		if err := a.waitForCatalogReady(ctx); err != nil {
			return err
		}
		a.monitor.Touch()
		job, err := a.store.TakeDM(ctx, 5*time.Second)
		a.monitor.Touch()
		if errors.Is(err, store.ErrQueueEmpty) {
			continue
		}
		if err != nil {
			return err
		}

		err = a.processJob(ctx, job)
		if err == nil {
			if err := a.store.AckDM(ctx, job); err != nil {
				return err
			}
			continue
		}

		var permanent *permanentError
		if errors.As(err, &permanent) || job.Attempts+1 >= a.config.AnalyzerMaxAttempts {
			job.Attempts++
			if deadErr := a.store.DeadLetter(ctx, job, err.Error()); deadErr != nil {
				return errors.Join(err, deadErr)
			}
			a.logger.Error("image request moved to dead letter", "job_id", job.JobID, "error", err)
			continue
		}

		delay := min(time.Duration(1<<min(job.Attempts, 5))*time.Second, 30*time.Second)
		a.logger.Warn("image request processing will be retried", "job_id", job.JobID, "error", err, "retry_in", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if retryErr := a.store.RetryDM(ctx, job, err.Error()); retryErr != nil {
			return errors.Join(err, retryErr)
		}
	}
}

func (a *Analyzer) processJob(ctx context.Context, job *store.DMJob) error {
	started := time.Now()
	if err := a.waitForCatalogReady(ctx); err != nil {
		return err
	}
	if job.ChatID == 0 || job.MessageID <= 0 {
		return permanent("invalid durable DM job")
	}
	if err := validateJobInput(job); err != nil {
		return err
	}
	if err := a.validateImageRequest(ctx, job); err != nil {
		return err
	}
	data, found, err := a.loadRequestImage(ctx, job)
	if err != nil {
		return err
	}
	if !found {
		a.logSkippedPublicPost(job)
		return nil
	}
	query, err := imageproc.ProcessBytes(data, imageproc.Limits{
		MaxBytes: a.config.MaxDownloadBytes, MaxPixels: uint64(a.config.MaxImagePixels),
	})
	if err != nil {
		return permanent("decode image request: %v", err)
	}

	text, result, err := a.stableReplyText(ctx, query)
	if err != nil {
		return err
	}
	_, err = a.bot.SendMessage(ctx, botapi.SendMessageRequest{
		ChatID:                job.ChatID,
		MessageThreadID:       job.MessageThreadID,
		DirectMessagesTopicID: job.TopicID,
		Text:                  text,
		ReplyParameters: &botapi.ReplyParameters{
			MessageID: job.MessageID, AllowSendingWithoutReply: true,
		},
	})
	if err != nil {
		return fmt.Errorf("reply to image request: %w", err)
	}
	a.logDMResult(job, result, time.Since(started))
	return nil
}

func validateJobInput(job *store.DMJob) error {
	if job == nil {
		return permanent("image request job is nil")
	}
	publicPostSet := job.PublicPostUsername != "" || job.PublicPostMessageID != 0
	if (job.FileID != "") == publicPostSet {
		return permanent("image request must have exactly one input")
	}
	if publicPostSet {
		ref := publicpost.Ref{Username: job.PublicPostUsername, MessageID: job.PublicPostMessageID}
		if err := ref.Validate(); err != nil {
			return permanent("invalid public Telegram post reference: %v", err)
		}
	}
	return nil
}

func (a *Analyzer) loadRequestImage(ctx context.Context, job *store.DMJob) ([]byte, bool, error) {
	if job.FileID != "" {
		data, err := a.bot.DownloadFile(ctx, job.FileID, a.config.MaxDownloadBytes)
		if err != nil {
			if botapi.IsPermanentFileError(err) {
				return nil, false, permanent("download Telegram image: %v", err)
			}
			return nil, false, fmt.Errorf("download Telegram image: %w", err)
		}
		return data, true, nil
	}
	if a.publicPosts == nil {
		return nil, false, permanent("public Telegram post fetcher is unavailable")
	}
	ref := publicpost.Ref{Username: job.PublicPostUsername, MessageID: job.PublicPostMessageID}
	data, found, err := a.publicPosts.DownloadImage(ctx, ref, a.config.MaxDownloadBytes)
	if err != nil {
		if workerr.IsPermanent(err) {
			return nil, false, permanent("download public Telegram post image: %v", err)
		}
		return nil, false, fmt.Errorf("download public Telegram post image: %w", err)
	}
	return data, found, nil
}

func (a *Analyzer) validateImageRequest(ctx context.Context, job *store.DMJob) error {
	source, err := a.authorizedJobSource(job)
	if err != nil {
		return err
	}
	switch source {
	case store.DMSourceChannelDirectMessages:
		return a.validateDMChat(ctx, job.ChatID)
	case store.DMSourceOwnerPrivateChat:
		return a.validateOwnerPrivateChat(ctx, job.ChatID)
	default:
		return permanent("unsupported image request source %q", source)
	}
}

func (a *Analyzer) authorizedJobSource(job *store.DMJob) (store.DMSource, error) {
	if job == nil {
		return "", permanent("image request job is nil")
	}
	source := job.Source
	if source == "" {
		// Jobs queued before the source field was introduced can only be legacy
		// Channel Direct Messages, which always carry a positive topic ID.
		if job.TopicID <= 0 {
			return "", permanent("legacy image request has no direct-messages topic")
		}
		source = store.DMSourceChannelDirectMessages
	}
	switch source {
	case store.DMSourceChannelDirectMessages:
		if job.TopicID <= 0 || job.MessageThreadID != 0 {
			return "", permanent("invalid Channel Direct Message job")
		}
	case store.DMSourceOwnerPrivateChat:
		ownerID := a.config.PrivateChatUserID
		if ownerID <= 0 || job.TopicID != 0 || job.ChatID != ownerID || job.SenderUserID != ownerID {
			return "", permanent("unauthorized owner private-chat job")
		}
	default:
		return "", permanent("unsupported image request source %q", source)
	}
	return source, nil
}

func (a *Analyzer) stableReplyText(ctx context.Context, query *imageproc.Processed) (string, matchResult, error) {
	if !a.config.RequireHistory {
		result := a.findMatch(query)
		if result.Found {
			return a.config.MessageLink(result.Match.MessageID), result, nil
		}
		return successMessage, result, nil
	}

	for {
		if err := a.waitForCatalogReady(ctx); err != nil {
			return "", matchResult{}, err
		}
		generation, err := a.store.CatalogGeneration(ctx)
		if err != nil {
			return "", matchResult{}, err
		}
		if generation != a.catalogGeneration.Load() {
			if _, err := a.reloadCatalog(ctx); err != nil {
				return "", matchResult{}, err
			}
			continue
		}

		result := a.findMatch(query)
		text := successMessage
		if result.Found {
			text = a.config.MessageLink(result.Match.MessageID)
		}

		// A complete import can begin and finish while one DM is being decoded.
		// Only publish a result calculated against the same durable generation.
		if err := a.waitForCatalogReady(ctx); err != nil {
			return "", matchResult{}, err
		}
		after, err := a.store.CatalogGeneration(ctx)
		if err != nil {
			return "", matchResult{}, err
		}
		if after == generation {
			return text, result, nil
		}
	}
}

func (a *Analyzer) waitForCatalogReady(ctx context.Context) error {
	if !a.config.RequireHistory {
		return nil
	}
	for {
		ready, err := a.store.CatalogReady(ctx)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		a.monitor.Touch()
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (a *Analyzer) validateDMChat(ctx context.Context, chatID int64) error {
	if a.validatedDMChats[chatID] {
		return nil
	}
	chat, err := a.bot.GetChat(ctx, chatID)
	if err != nil {
		return fmt.Errorf("validate direct-messages chat: %w", err)
	}
	if !chat.IsDirectMessages || chat.ParentChat == nil || chat.ParentChat.ID != a.config.ChannelID {
		return permanent("direct-messages chat %d does not belong to target channel", chatID)
	}
	a.validatedDMChats[chatID] = true
	return nil
}

func (a *Analyzer) validateOwnerPrivateChat(ctx context.Context, chatID int64) error {
	if a.validatedPrivateChats[chatID] {
		return nil
	}
	chat, err := a.bot.GetChat(ctx, chatID)
	if err != nil {
		return fmt.Errorf("validate owner private chat: %w", err)
	}
	if chat.ID != a.config.PrivateChatUserID || chat.Type != "private" || chat.IsDirectMessages || chat.ParentChat != nil {
		return permanent("chat %d is not the configured owner private chat", chatID)
	}
	a.validatedPrivateChats[chatID] = true
	return nil
}

func (a *Analyzer) findMatch(query *imageproc.Processed) matchResult {
	if exact, ok := a.catalog.Exact(query.Feature.PixelHash); ok {
		return matchResult{Match: exact, Found: true, Exact: true, Reason: "exact_pixel_hash"}
	}
	candidates, stats := a.catalog.Search(
		query.Feature.PHash, query.Feature.DHash,
		a.config.PHashThreshold, a.config.DHashThreshold, a.config.CandidateLimit,
	)
	result := matchResult{
		Reason:             "hash_filter_empty",
		Search:             stats,
		SelectedCandidates: len(candidates),
	}
	if len(candidates) == 0 {
		return result
	}
	result.Reason = "no_comparable_candidates"
	bestScore := -1.0
	for _, candidate := range candidates {
		encoded, err := a.content.Read(candidate.Feature.Filename)
		if err != nil {
			a.logger.Error("candidate thumbnail cannot be read", "message_id", candidate.Feature.MessageID, "error", err)
			continue
		}
		stored, err := imageproc.ProcessBytes(encoded, imageproc.Limits{
			MaxBytes: a.config.MaxDownloadBytes, MaxPixels: uint64(a.config.MaxImagePixels),
		})
		if err != nil {
			a.logger.Error("candidate thumbnail is corrupt", "message_id", candidate.Feature.MessageID, "error", err)
			continue
		}
		_, similarity, err := imageproc.ConfirmSimilar(query.Image, stored.Image, a.config.SimilarityThreshold)
		if err != nil {
			continue
		}
		result.ComparedCandidates++
		score := similarity.Score()
		if score > bestScore || (math.Abs(score-bestScore) < 1e-9 && candidate.Feature.MessageID < result.BestCandidate.Feature.MessageID) {
			result.BestCandidate, result.BestSimilarity = candidate, similarity
			result.HasBest, bestScore = true, score
		}
	}
	if !result.HasBest {
		return result
	}
	if bestScore < a.config.SimilarityThreshold {
		result.Reason = "similarity_below_threshold"
		return result
	}
	result.Match = result.BestCandidate.Feature
	result.Found = true
	result.Reason = "similarity_passed"
	return result
}

func (a *Analyzer) logDMResult(job *store.DMJob, result matchResult, elapsed time.Duration) {
	if !a.config.Debug {
		return
	}
	resultName := "no_match"
	if result.Exact {
		resultName = "exact_match"
	} else if result.Found {
		resultName = "perceptual_match"
	}
	attrs := []any{
		"dm_message_id", job.MessageID,
		"source", jobSourceName(job),
		"input", jobInputName(job),
		"attempt", job.Attempts + 1,
		"result", resultName,
		"reason", result.Reason,
		"catalog_generation", a.catalogGeneration.Load(),
		"catalog_images", a.catalog.Count(),
		"phash_threshold", a.config.PHashThreshold,
		"dhash_threshold", a.config.DHashThreshold,
		"similarity_threshold", a.config.SimilarityThreshold,
		"elapsed_ms", elapsed.Milliseconds(),
	}
	if result.Exact {
		attrs = append(attrs, "match_message_id", result.Match.MessageID)
		a.logger.Debug("DM image analyzed", attrs...)
		return
	}
	attrs = append(attrs,
		"phash_candidates", result.Search.PHashCandidates,
		"dhash_candidates", result.Search.DHashCandidates,
		"hash_candidates", result.Search.HashCandidates,
		"selected_candidates", result.SelectedCandidates,
		"compared_candidates", result.ComparedCandidates,
		"candidate_limit_reached", result.Search.CandidateLimitReached,
	)
	if result.HasBest {
		prefix := "best_"
		if result.Found {
			prefix = "match_"
		}
		attrs = append(attrs,
			prefix+"message_id", result.BestCandidate.Feature.MessageID,
			prefix+"phash_distance", result.BestCandidate.PHashDistance,
			prefix+"dhash_distance", result.BestCandidate.DHashDistance,
			prefix+"similarity_score", result.BestSimilarity.Score(),
			prefix+"similarity_mean", result.BestSimilarity.Mean,
			prefix+"similarity_p10", result.BestSimilarity.P10,
			prefix+"similarity_minimum", result.BestSimilarity.Minimum,
		)
	} else if result.Search.HasNearest {
		attrs = append(attrs,
			"nearest_message_id", result.Search.Nearest.Feature.MessageID,
			"nearest_phash_distance", result.Search.Nearest.PHashDistance,
			"nearest_dhash_distance", result.Search.Nearest.DHashDistance,
		)
	}
	a.logger.Debug("DM image analyzed", attrs...)
}

func (a *Analyzer) logSkippedPublicPost(job *store.DMJob) {
	if !a.config.Debug {
		return
	}
	a.logger.Debug("public Telegram post skipped",
		"dm_message_id", job.MessageID,
		"source", jobSourceName(job),
		"input", jobInputName(job),
		"attempt", job.Attempts+1,
		"reason", "no_static_photo",
	)
}

func jobInputName(job *store.DMJob) string {
	if job != nil && job.PublicPostUsername != "" {
		return "public_post"
	}
	return "telegram_file"
}

func jobSourceName(job *store.DMJob) string {
	if job.Source == store.DMSourceOwnerPrivateChat {
		return string(store.DMSourceOwnerPrivateChat)
	}
	return string(store.DMSourceChannelDirectMessages)
}

type permanentError struct{ error }

func permanent(format string, args ...any) error {
	return &permanentError{error: fmt.Errorf(format, args...)}
}
