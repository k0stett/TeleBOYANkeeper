package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/k0stett/teleboyankeeper/internal/analyzer"
	"github.com/k0stett/teleboyankeeper/internal/botapi"
	"github.com/k0stett/teleboyankeeper/internal/collector"
	"github.com/k0stett/teleboyankeeper/internal/config"
	"github.com/k0stett/teleboyankeeper/internal/content"
	"github.com/k0stett/teleboyankeeper/internal/exportimport"
	"github.com/k0stett/teleboyankeeper/internal/health"
	"github.com/k0stett/teleboyankeeper/internal/history"
	"github.com/k0stett/teleboyankeeper/internal/importer"
	"github.com/k0stett/teleboyankeeper/internal/netx"
	"github.com/k0stett/teleboyankeeper/internal/publicpost"
	"github.com/k0stett/teleboyankeeper/internal/store"
)

var version = "dev"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: configuredLogLevel()}))
	slog.SetDefault(logger)
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("command failed", "error", err)
		os.Exit(1)
	}
}

func configuredLogLevel() slog.Level {
	debug, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("DEBUG")))
	if err == nil && debug {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

func run(args []string, logger *slog.Logger) error {
	if len(args) == 0 {
		return usageError()
	}
	switch args[0] {
	case "collector":
		return runCollector(logger)
	case "analyzer":
		return runAnalyzer(logger)
	case "auth":
		return runAuth(logger)
	case "import-export":
		return runImportExport(logger)
	case "healthcheck":
		if len(args) != 2 {
			return errors.New("usage: teleboyankeeper healthcheck <http://host/healthz>")
		}
		return health.CheckURL(context.Background(), args[1])
	case "version", "--version", "-version":
		fmt.Println(version)
		return nil
	default:
		return usageError()
	}
}

func runCollector(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.ValidateCollector(); err != nil {
		return err
	}
	bot, data, dial, err := dependencies(cfg)
	if err != nil {
		return err
	}
	defer data.Close()
	service, err := collector.New(cfg, bot, data, content.New(cfg.ContentDir), dial, logger)
	if err != nil {
		return err
	}
	logger.Info("starting collector", "version", version, "channel_id", cfg.ChannelID, "history_enabled", cfg.HistoryEnabled())
	ctx, cancel := signalContext()
	defer cancel()
	return service.Run(ctx)
}

func runAnalyzer(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.ValidateAnalyzer(); err != nil {
		return err
	}
	bot, data, _, err := dependencies(cfg)
	if err != nil {
		return err
	}
	defer data.Close()
	postHTTP, err := netx.NewHTTPClient(netx.Config{
		ProxyURL:              cfg.ProxyURL,
		DialTimeout:           cfg.HTTPTimeout,
		TLSHandshakeTimeout:   cfg.HTTPTimeout,
		ResponseHeaderTimeout: cfg.HTTPTimeout,
		RequestTimeout:        cfg.HTTPTimeout,
	})
	if err != nil {
		return err
	}
	posts, err := publicpost.New(publicpost.Config{
		HTTPClient: postHTTP, RequestTimeout: cfg.HTTPTimeout,
	})
	if err != nil {
		return err
	}
	service, err := analyzer.New(cfg, bot, data, content.New(cfg.ContentDir), posts, logger)
	if err != nil {
		return err
	}
	logger.Info("starting analyzer", "version", version, "channel_id", cfg.ChannelID)
	ctx, cancel := signalContext()
	defer cancel()
	return service.Run(ctx)
}

func runAuth(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.ValidateAuth(); err != nil {
		return err
	}
	dial, err := netx.NewDialFunc(netx.Config{ProxyURL: cfg.ProxyURL, DialTimeout: cfg.HTTPTimeout})
	if err != nil {
		return err
	}
	logger.Info("starting one-time Telegram user authorization", "session_file", cfg.SessionFile)
	ctx, cancel := signalContext()
	defer cancel()
	if err := history.Authorize(ctx, history.AuthConfig{
		APIID: cfg.APIID, APIHash: cfg.APIHash, Phone: cfg.Phone, SessionFile: cfg.SessionFile, Dial: dial,
	}); err != nil {
		return err
	}
	logger.Info("Telegram user session saved")
	return nil
}

func runImportExport(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.ValidateImporter(); err != nil {
		return err
	}
	data, err := newStore(cfg)
	if err != nil {
		return err
	}
	defer data.Close()
	source, err := exportimport.Open(cfg.ExportPath, exportimport.Options{
		MaxJSONBytes:  cfg.MaxExportJSONBytes,
		MaxImageBytes: cfg.MaxImportImageBytes,
	})
	if err != nil {
		return err
	}

	logger.Info("starting Telegram Desktop export import",
		"version", version,
		"export_path", cfg.ExportPath,
		"channel_id", source.Metadata().ID,
		"channel_name", source.Metadata().Name,
	)
	ctx, cancel := signalContext()
	defer cancel()
	stats, runErr := importer.Run(ctx, importer.Config{
		ChannelID:      cfg.MTProtoChannelID(),
		MaxImageBytes:  cfg.MaxImportImageBytes,
		MaxImagePixels: cfg.MaxImagePixels,
	}, source, data, content.New(cfg.ContentDir), logger)
	closeErr := source.Close()
	if runErr != nil {
		return runErr
	}
	if closeErr != nil {
		return fmt.Errorf("close Telegram export: %w", closeErr)
	}
	logger.Info("Telegram Desktop export import completed",
		"messages", stats.Messages,
		"images", stats.Images,
		"max_message_id", stats.MaxMessageID,
	)
	return nil
}

func dependencies(cfg config.Config) (*botapi.Client, *store.Store, netx.DialFunc, error) {
	httpClient, err := netx.NewHTTPClient(netx.Config{
		ProxyURL:              cfg.ProxyURL,
		DialTimeout:           cfg.HTTPTimeout,
		TLSHandshakeTimeout:   cfg.HTTPTimeout,
		ResponseHeaderTimeout: cfg.BotPollTimeout + cfg.HTTPTimeout,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	bot, err := botapi.New(botapi.Config{
		Token: cfg.BotToken, BaseURL: cfg.BotAPIBaseURL, HTTPClient: httpClient,
		RequestTimeout: cfg.HTTPTimeout, DownloadTimeout: cfg.HTTPTimeout + 2*cfg.BotPollTimeout,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	data, err := newStore(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	dial, err := netx.NewDialFunc(netx.Config{ProxyURL: cfg.ProxyURL, DialTimeout: cfg.HTTPTimeout})
	if err != nil {
		_ = data.Close()
		return nil, nil, nil, err
	}
	return bot, data, dial, nil
}

func newStore(cfg config.Config) (*store.Store, error) {
	return store.New(store.Config{
		URL: cfg.RedisURL, ChannelID: cfg.ChannelID,
		DialTimeout: cfg.HTTPTimeout, ReadTimeout: cfg.HTTPTimeout, WriteTimeout: cfg.HTTPTimeout, PoolSize: 6,
	})
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func usageError() error {
	return errors.New("usage: teleboyankeeper <collector|analyzer|auth|import-export|healthcheck|version>")
}
