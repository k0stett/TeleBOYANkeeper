package analyzer

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/botapi"
	"github.com/k0stett/teleboyankeeper/internal/catalog"
	"github.com/k0stett/teleboyankeeper/internal/config"
	"github.com/k0stett/teleboyankeeper/internal/content"
	"github.com/k0stett/teleboyankeeper/internal/imageproc"
	"github.com/k0stett/teleboyankeeper/internal/store"
)

func TestFindMatchExactChoosesOldest(t *testing.T) {
	t.Parallel()
	query := processedPattern(t, false)
	a := testAnalyzer(t)
	a.catalog.Replace([]store.Feature{
		{MessageID: 20, PixelHash: query.Feature.PixelHash},
		{MessageID: 10, PixelHash: query.Feature.PixelHash},
	})
	result := a.findMatch(query)
	if !result.Found || !result.Exact || result.Match.MessageID != 10 {
		t.Fatalf("result = %#v", result)
	}
}

func TestFindMatchConfirmsNearDuplicate(t *testing.T) {
	t.Parallel()
	stored := processedPattern(t, false)
	query := processedPattern(t, true)
	a := testAnalyzer(t)
	filename, err := a.content.WritePNG(42, stored.Feature.PixelHash, stored.PNG)
	if err != nil {
		t.Fatal(err)
	}
	a.catalog.Replace([]store.Feature{{
		MessageID: 42, Filename: filename, PixelHash: stored.Feature.PixelHash,
		PHash: stored.Feature.PHash, DHash: stored.Feature.DHash,
	}})
	result := a.findMatch(query)
	if !result.Found || result.Exact || result.Match.MessageID != 42 {
		t.Fatalf("result = %#v; hash distances p=%d d=%d", result,
			imageproc.Hamming(query.Feature.PHash, stored.Feature.PHash),
			imageproc.Hamming(query.Feature.DHash, stored.Feature.DHash))
	}
}

func TestFindMatchRetainsCandidateBelowSimilarityThreshold(t *testing.T) {
	t.Parallel()
	stored := processedPattern(t, false)
	query := processedPattern(t, true)
	a := testAnalyzer(t)
	a.config.SimilarityThreshold = 1
	filename, err := a.content.WritePNG(42, stored.Feature.PixelHash, stored.PNG)
	if err != nil {
		t.Fatal(err)
	}
	a.catalog.Replace([]store.Feature{{
		MessageID: 42, Filename: filename, PixelHash: stored.Feature.PixelHash,
		PHash: stored.Feature.PHash, DHash: stored.Feature.DHash,
	}})

	result := a.findMatch(query)
	if result.Found || !result.HasBest || result.BestCandidate.Feature.MessageID != 42 {
		t.Fatalf("result = %#v", result)
	}
	if result.Reason != "similarity_below_threshold" || result.BestSimilarity.Score() >= 1 {
		t.Fatalf("unexpected diagnostic result = %#v", result)
	}
}

func TestDebugDMResultLogIsOptInAndDoesNotExposeFileID(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	a := testAnalyzer(t)
	a.logger = slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	job := &store.DMJob{MessageID: 77, Attempts: 1, FileID: "secret-file-id"}
	result := matchResult{
		Reason: "similarity_below_threshold",
		Search: catalog.SearchStats{
			CatalogSize: 5, PHashCandidates: 3, DHashCandidates: 4, HashCandidates: 2,
		},
		SelectedCandidates: 2,
		ComparedCandidates: 2,
		BestCandidate: catalog.Candidate{
			Feature: store.Feature{MessageID: 42}, PHashDistance: 7, DHashDistance: 9,
		},
		BestSimilarity: imageproc.Similarity{Mean: 0.9, P10: 0.7, Minimum: 0.5},
		HasBest:        true,
	}

	a.logDMResult(job, result, 12*time.Millisecond)
	if output.Len() != 0 {
		t.Fatalf("DEBUG=false emitted a diagnostic log: %s", output.String())
	}
	a.config.Debug = true
	a.logDMResult(job, result, 12*time.Millisecond)
	logLine := output.String()
	for _, expected := range []string{
		`"level":"DEBUG"`, `"msg":"DM image analyzed"`, `"dm_message_id":77`,
		`"source":"channel_direct_messages"`,
		`"result":"no_match"`, `"reason":"similarity_below_threshold"`,
		`"hash_candidates":2`, `"best_message_id":42`, `"best_phash_distance":7`,
		`"best_dhash_distance":9`, `"best_similarity_score":0.85`,
	} {
		if !strings.Contains(logLine, expected) {
			t.Fatalf("diagnostic log %q does not contain %q", logLine, expected)
		}
	}
	if strings.Contains(logLine, job.FileID) {
		t.Fatalf("diagnostic log exposed Telegram file_id: %s", logLine)
	}
}

func TestAuthorizedJobSource(t *testing.T) {
	t.Parallel()
	const ownerID int64 = 42_424_242
	a := testAnalyzer(t)
	a.config.PrivateChatUserID = ownerID

	tests := []struct {
		name       string
		job        store.DMJob
		wantSource store.DMSource
		wantError  bool
	}{
		{
			name:       "legacy channel direct message",
			job:        store.DMJob{ChatID: -2001, TopicID: 4},
			wantSource: store.DMSourceChannelDirectMessages,
		},
		{
			name:       "explicit channel direct message",
			job:        store.DMJob{Source: store.DMSourceChannelDirectMessages, ChatID: -2001, TopicID: 4},
			wantSource: store.DMSourceChannelDirectMessages,
		},
		{
			name: "owner private chat",
			job: store.DMJob{
				Source: store.DMSourceOwnerPrivateChat, ChatID: ownerID, SenderUserID: ownerID,
			},
			wantSource: store.DMSourceOwnerPrivateChat,
		},
		{
			name: "different private chat",
			job: store.DMJob{
				Source: store.DMSourceOwnerPrivateChat, ChatID: ownerID + 1, SenderUserID: ownerID,
			},
			wantError: true,
		},
		{
			name: "different private sender",
			job: store.DMJob{
				Source: store.DMSourceOwnerPrivateChat, ChatID: ownerID, SenderUserID: ownerID + 1,
			},
			wantError: true,
		},
		{
			name: "owner feature disabled",
			job: store.DMJob{
				Source: store.DMSourceOwnerPrivateChat, ChatID: ownerID, SenderUserID: ownerID,
			},
			wantError: true,
		},
		{
			name: "owner source with direct-messages topic",
			job: store.DMJob{
				Source: store.DMSourceOwnerPrivateChat, ChatID: ownerID, SenderUserID: ownerID, TopicID: 1,
			},
			wantError: true,
		},
		{
			name:      "unknown source",
			job:       store.DMJob{Source: "untrusted", ChatID: ownerID, SenderUserID: ownerID},
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "owner feature disabled" {
				a.config.PrivateChatUserID = 0
				defer func() { a.config.PrivateChatUserID = ownerID }()
			}
			got, err := a.authorizedJobSource(&test.job)
			if (err != nil) != test.wantError || got != test.wantSource {
				t.Fatalf("source = %q, error = %v; want %q, error=%v", got, err, test.wantSource, test.wantError)
			}
		})
	}
}

func TestValidateOwnerPrivateChatChecksTelegramAndCaches(t *testing.T) {
	t.Parallel()
	const ownerID int64 = 42_424_242
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			ChatID int64 `json:"chat_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.ChatID != ownerID {
			t.Fatalf("getChat chat_id = %d", request.ChatID)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"result": map[string]any{
				"id": ownerID, "type": "private", "first_name": "owner",
			},
		})
	}))
	defer server.Close()
	client, err := botapi.New(botapi.Config{Token: "123:test", BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	a := testAnalyzer(t)
	a.bot = client
	a.config.PrivateChatUserID = ownerID
	if err := a.validateOwnerPrivateChat(context.Background(), ownerID); err != nil {
		t.Fatal(err)
	}
	if err := a.validateOwnerPrivateChat(context.Background(), ownerID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("getChat calls = %d, want 1", calls.Load())
	}
}

func testAnalyzer(t *testing.T) *Analyzer {
	t.Helper()
	return &Analyzer{
		config: config.Config{
			MaxDownloadBytes: 1 << 20, MaxImagePixels: 1_000_000,
			PHashThreshold: 10, DHashThreshold: 14, SimilarityThreshold: 0.92, CandidateLimit: 32,
		},
		content:               content.New(t.TempDir()),
		catalog:               catalog.New(),
		logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		validatedDMChats:      make(map[int64]bool),
		validatedPrivateChats: make(map[int64]bool),
	}
}

func processedPattern(t *testing.T, alter bool) *imageproc.Processed {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, imageproc.NormalizedSize, imageproc.NormalizedSize))
	for y := 0; y < imageproc.NormalizedSize; y++ {
		for x := 0; x < imageproc.NormalizedSize; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 2) % 256), G: uint8((y * 2) % 256), B: uint8((x + y) % 256), A: 255,
			})
		}
	}
	if alter {
		img.SetNRGBA(64, 64, color.NRGBA{R: 255, A: 255})
	}
	feature, err := imageproc.ComputeFeature(img)
	if err != nil {
		t.Fatal(err)
	}
	pngBytes, err := imageproc.EncodePNG(img)
	if err != nil {
		t.Fatal(err)
	}
	return &imageproc.Processed{Image: img, PNG: pngBytes, Feature: feature}
}
