package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/query"
	querymessages "github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/tg"
	"github.com/k0stett/teleboyankeeper/internal/workerr"
)

var ErrUnauthorized = errors.New("MTProto user session is not authorized; run the auth command")

type State interface {
	GetHistoryCursor(context.Context) (int64, error)
	SetHistoryCursor(context.Context, int64) error
	GetBackfillOffset(context.Context) (int64, error)
	SetBackfillOffset(context.Context, int64) error
	GetBackfillSnapshot(context.Context) (int64, error)
	SetBackfillSnapshot(context.Context, int64) error
	CompleteBackfill(context.Context, int64) error
	CatalogReady(context.Context) (bool, error)
}

type Sink func(ctx context.Context, messageID int64, image []byte, mimeType string) error

type Config struct {
	APIID           int
	APIHash         string
	SessionFile     string
	ChannelID       int64 // positive MTProto ID
	ChannelUsername string
	BatchSize       int
	SyncInterval    time.Duration
	MaxFileBytes    int64
	Dial            dcs.DialFunc
	State           State
	Sink            Sink
	OnSync          func(error)
	OnSkip          func(messageID int64, err error)
}

type Status struct {
	authorized atomic.Bool
	lastOK     atomic.Int64
	lastErr    atomic.Value // string
}

func (s *Status) Authorized() bool { return s.authorized.Load() }

func (s *Status) MarkAuthorized(value bool) { s.authorized.Store(value) }

func (s *Status) MarkSync(err error) {
	if err == nil {
		s.lastOK.Store(time.Now().UnixNano())
		s.lastErr.Store("")
		return
	}
	s.lastErr.Store(err.Error())
}

func (s *Status) Check(maxAge time.Duration) error {
	if !s.authorized.Load() {
		if value := s.lastErr.Load(); value != nil && value.(string) != "" {
			return errors.New(value.(string))
		}
		return ErrUnauthorized
	}
	last := s.lastOK.Load()
	if last == 0 {
		return errors.New("history synchronization has not completed yet")
	}
	if age := time.Since(time.Unix(0, last)); age > maxAge {
		return fmt.Errorf("last successful history synchronization is stale (%s)", age.Round(time.Second))
	}
	return nil
}

type Runner struct {
	config Config
	status Status
}

func New(config Config) (*Runner, error) {
	if config.APIID <= 0 || config.APIHash == "" || config.SessionFile == "" {
		return nil, errors.New("incomplete MTProto configuration")
	}
	if config.ChannelID <= 0 {
		return nil, errors.New("invalid MTProto channel ID")
	}
	if config.BatchSize < 1 || config.BatchSize > 100 {
		return nil, errors.New("history batch size must be between 1 and 100")
	}
	if config.SyncInterval <= 0 || config.MaxFileBytes <= 0 || config.State == nil || config.Sink == nil {
		return nil, errors.New("incomplete history runner configuration")
	}
	return &Runner{config: config}, nil
}

func (r *Runner) Status() *Status { return &r.status }

func (r *Runner) Run(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(r.config.SessionFile), 0o700); err != nil {
		return fmt.Errorf("create session directory: %w", err)
	}
	options := telegram.Options{
		SessionStorage: &telegram.FileSessionStorage{Path: r.config.SessionFile},
		NoUpdates:      true,
		AllowCDN:       true,
	}
	if r.config.Dial != nil {
		options.Resolver = dcs.Plain(dcs.PlainOptions{Dial: r.config.Dial})
	}
	client := telegram.NewClient(r.config.APIID, r.config.APIHash, options)
	err := client.Run(ctx, func(runCtx context.Context) error {
		status, err := client.Auth().Status(runCtx)
		if err != nil {
			return fmt.Errorf("get MTProto auth status: %w", err)
		}
		if !status.Authorized || status.User == nil || status.User.Bot {
			r.status.MarkAuthorized(false)
			return ErrUnauthorized
		}
		r.status.MarkAuthorized(true)

		peer, err := r.resolveChannel(runCtx, client.API())
		if err != nil {
			return err
		}
		for {
			err := r.syncOnce(runCtx, client.API(), peer)
			r.status.MarkSync(err)
			if r.config.OnSync != nil {
				r.config.OnSync(err)
			}

			timer := time.NewTimer(r.config.SyncInterval)
			select {
			case <-runCtx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return runCtx.Err()
			case <-timer.C:
			}
		}
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		r.status.MarkSync(err)
	}
	return err
}

func (r *Runner) resolveChannel(ctx context.Context, raw *tg.Client) (*tg.InputPeerChannel, error) {
	if r.config.ChannelUsername != "" {
		resolved, err := raw.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{
			Username: strings.TrimPrefix(r.config.ChannelUsername, "@"),
		})
		if err != nil {
			return nil, fmt.Errorf("resolve channel username: %w", err)
		}
		for _, chat := range resolved.Chats {
			channel, ok := chat.(*tg.Channel)
			if !ok || channel.ID != r.config.ChannelID {
				continue
			}
			return channel.AsInputPeer(), nil
		}
		return nil, fmt.Errorf("resolved @%s does not match TARGET_CHANNEL_ID", r.config.ChannelUsername)
	}

	iter := query.GetDialogs(raw).BatchSize(100).Iter()
	for iter.Next(ctx) {
		channel, ok := iter.Value().Peer.(*tg.InputPeerChannel)
		if ok && channel.ChannelID == r.config.ChannelID {
			return channel, nil
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("enumerate dialogs: %w", err)
	}
	return nil, fmt.Errorf("target channel %d is not in the MTProto user's dialogs", r.config.ChannelID)
}

func (r *Runner) syncOnce(ctx context.Context, raw *tg.Client, peer *tg.InputPeerChannel) error {
	ready, err := r.config.State.CatalogReady(ctx)
	if err != nil {
		return fmt.Errorf("read catalog state: %w", err)
	}
	if !ready {
		if err := r.backfill(ctx, raw, peer); err != nil {
			return err
		}
	}
	return r.incremental(ctx, raw, peer)
}

func (r *Runner) backfill(ctx context.Context, raw *tg.Client, peer *tg.InputPeerChannel) error {
	offset, err := r.config.State.GetBackfillOffset(ctx)
	if err != nil {
		return fmt.Errorf("read backfill offset: %w", err)
	}
	snapshot, err := r.config.State.GetBackfillSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("read backfill snapshot: %w", err)
	}

	iter := query.Messages(raw).GetHistory(peer).BatchSize(r.config.BatchSize).OffsetID(int(offset)).Iter()
	for iter.Next(ctx) {
		elem := iter.Value()
		id := int64(elem.Msg.GetID())
		if snapshot == 0 {
			snapshot = id
			if err := r.config.State.SetBackfillSnapshot(ctx, snapshot); err != nil {
				return fmt.Errorf("save backfill snapshot: %w", err)
			}
		}
		if err := r.consume(ctx, raw, elem); err != nil {
			if !workerr.IsPermanent(err) {
				return err
			}
			if r.config.OnSkip != nil {
				r.config.OnSkip(id, err)
			}
		}
		if err := r.config.State.SetBackfillOffset(ctx, id); err != nil {
			return fmt.Errorf("save backfill offset: %w", err)
		}
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("iterate channel history: %w", err)
	}
	if err := r.config.State.CompleteBackfill(ctx, snapshot); err != nil {
		return fmt.Errorf("complete backfill: %w", err)
	}
	return nil
}

func (r *Runner) incremental(ctx context.Context, raw *tg.Client, peer *tg.InputPeerChannel) error {
	cursor, err := r.config.State.GetHistoryCursor(ctx)
	if err != nil {
		return fmt.Errorf("read history cursor: %w", err)
	}
	newCursor := cursor
	iter := query.Messages(raw).GetHistory(peer).BatchSize(r.config.BatchSize).Iter()
	for iter.Next(ctx) {
		elem := iter.Value()
		id := int64(elem.Msg.GetID())
		if id <= cursor {
			break
		}
		if id > newCursor {
			newCursor = id
		}
		if err := r.consume(ctx, raw, elem); err != nil {
			if !workerr.IsPermanent(err) {
				return err
			}
			if r.config.OnSkip != nil {
				r.config.OnSkip(id, err)
			}
		}
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("iterate new channel history: %w", err)
	}
	if newCursor != cursor {
		if err := r.config.State.SetHistoryCursor(ctx, newCursor); err != nil {
			return fmt.Errorf("save history cursor: %w", err)
		}
	}
	return nil
}

func (r *Runner) consume(ctx context.Context, raw *tg.Client, elem querymessages.Elem) error {
	if isStickerDocument(elem) {
		return nil
	}
	file, ok := elem.File()
	if !ok || !isCatalogImageMIME(file.MIMEType) {
		return nil
	}
	writer := &boundedBuffer{limit: r.config.MaxFileBytes}
	if _, err := downloader.NewDownloader().WithAllowCDN(true).Download(raw, file.Location).Stream(ctx, writer); err != nil {
		if writer.exceeded {
			return workerr.Permanentf("image in message %d exceeds MAX_DOWNLOAD_BYTES", elem.Msg.GetID())
		}
		return fmt.Errorf("download image from message %d: %w", elem.Msg.GetID(), err)
	}
	if writer.exceeded {
		return workerr.Permanentf("image in message %d exceeds MAX_DOWNLOAD_BYTES", elem.Msg.GetID())
	}
	if err := r.config.Sink(ctx, int64(elem.Msg.GetID()), writer.Bytes(), file.MIMEType); err != nil {
		return fmt.Errorf("store image from message %d: %w", elem.Msg.GetID(), err)
	}
	return nil
}

func isCatalogImageMIME(mediaType string) bool {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	return strings.HasPrefix(mediaType, "image/") && len(mediaType) > len("image/") && mediaType != "image/gif"
}

func isStickerDocument(elem querymessages.Elem) bool {
	document, ok := elem.Document()
	if !ok {
		return false
	}
	for _, attribute := range document.Attributes {
		switch attribute.(type) {
		case *tg.DocumentAttributeSticker, *tg.DocumentAttributeCustomEmoji:
			return true
		}
	}
	return false
}

type boundedBuffer struct {
	bytes.Buffer
	limit    int64
	exceeded bool
}

func (w *boundedBuffer) Write(p []byte) (int, error) {
	remaining := w.limit - int64(w.Len())
	if remaining <= 0 || int64(len(p)) > remaining {
		w.exceeded = true
		return 0, fmt.Errorf("file exceeds %d bytes", w.limit)
	}
	return w.Buffer.Write(p)
}
