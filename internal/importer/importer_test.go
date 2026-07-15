package importer

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"testing"

	"github.com/k0stett/teleboyankeeper/internal/content"
	"github.com/k0stett/teleboyankeeper/internal/exportimport"
	"github.com/k0stett/teleboyankeeper/internal/store"
)

type fakeReader struct {
	metadata exportimport.Metadata
	messages []exportimport.Message
	err      error
	index    int
}

func (f *fakeReader) Metadata() exportimport.Metadata { return f.metadata }

func (f *fakeReader) Next() (exportimport.Message, error) {
	if f.index < len(f.messages) {
		message := f.messages[f.index]
		f.index++
		return message, nil
	}
	if f.err != nil {
		err := f.err
		f.err = nil
		return exportimport.Message{}, err
	}
	return exportimport.Message{}, io.EOF
}

type fakeState struct {
	features  []store.Feature
	begun     bool
	completed int64
	token     string
}

func (f *fakeState) Ping(context.Context) error { return nil }
func (f *fakeState) BeginArchiveBackfill(context.Context) (string, error) {
	f.begun = true
	f.token = "test-token"
	return f.token, nil
}
func (f *fakeState) KeepArchiveBackfillAlive(_ context.Context, token string) error {
	if token != f.token {
		return store.ErrArchiveImportSuperseded
	}
	return nil
}
func (f *fakeState) AbortArchiveBackfill(_ context.Context, token string) error {
	if token == f.token {
		f.token = ""
	}
	return nil
}
func (f *fakeState) UpsertArchiveImage(_ context.Context, token string, feature store.Feature) error {
	if token != f.token {
		return store.ErrArchiveImportSuperseded
	}
	f.features = append(f.features, feature)
	return nil
}
func (f *fakeState) CompleteArchiveBackfill(_ context.Context, token string, id int64) error {
	if token != f.token {
		return store.ErrArchiveImportSuperseded
	}
	f.completed = id
	f.token = ""
	return nil
}

func TestRunImportsImagesAndCompletesCatalog(t *testing.T) {
	t.Parallel()
	state := &fakeState{}
	reader := &fakeReader{
		metadata: exportimport.Metadata{ID: 123, Type: "public_channel"},
		messages: []exportimport.Message{
			{ID: 1, Type: "service"},
			{ID: 4, Type: "message", Image: &exportimport.Image{State: exportimport.ImageLoaded, Path: "photos/1.png", Data: testPNG(t)}},
			{ID: 9, Type: "message"},
		},
	}
	stats, err := Run(context.Background(), Config{ChannelID: 123, MaxImageBytes: 1 << 20, MaxImagePixels: 1 << 20}, reader, state, content.New(t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Messages != 3 || stats.Images != 1 || stats.MaxMessageID != 9 {
		t.Fatalf("stats = %#v", stats)
	}
	if !state.begun || state.token != "" || state.completed != 9 || len(state.features) != 1 || state.features[0].MessageID != 4 {
		t.Fatalf("state = %#v", state)
	}
}

func TestRunRefusesIncompleteMediaWithoutCompleting(t *testing.T) {
	t.Parallel()
	state := &fakeState{}
	reader := &fakeReader{
		metadata: exportimport.Metadata{ID: 123, Type: "private_channel"},
		messages: []exportimport.Message{{
			ID: 1, Type: "message", MediaError: "photo: file_size",
			Image: &exportimport.Image{State: exportimport.ImageUnavailable, UnavailableReason: "photo: file_size"},
		}},
	}
	_, err := Run(context.Background(), Config{ChannelID: 123, MaxImageBytes: 1 << 20, MaxImagePixels: 1 << 20}, reader, state, content.New(t.TempDir()), nil)
	if err == nil {
		t.Fatal("expected incomplete export to fail")
	}
	if state.completed != 0 {
		t.Fatalf("catalog completed at %d", state.completed)
	}
	if !state.begun {
		t.Fatal("archive completeness gate was not closed")
	}
	if state.token != "" {
		t.Fatal("failed import did not release its generation token")
	}
}

func TestRunRefusesWrongChannelAndOutOfOrderIDs(t *testing.T) {
	t.Parallel()
	config := Config{ChannelID: 123, MaxImageBytes: 1, MaxImagePixels: 1}
	for name, reader := range map[string]*fakeReader{
		"wrong channel": {metadata: exportimport.Metadata{ID: 999, Type: "public_channel"}},
		"wrong type":    {metadata: exportimport.Metadata{ID: 123, Type: "public_supergroup"}},
		"out of order": {
			metadata: exportimport.Metadata{ID: 123, Type: "public_channel"},
			messages: []exportimport.Message{{ID: 2, Type: "message"}, {ID: 1, Type: "message"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := &fakeState{}
			if _, err := Run(context.Background(), config, reader, state, content.New(t.TempDir()), nil); err == nil {
				t.Fatal("expected import to fail")
			}
			if state.completed != 0 {
				t.Fatalf("catalog completed at %d", state.completed)
			}
		})
	}
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	var output bytes.Buffer
	if err := png.Encode(&output, img); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
