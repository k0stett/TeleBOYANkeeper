package exportimport

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const completeExport = `{
  "name": "Example Channel",
  "type": "public_channel",
  "id": 1234567890,
  "messages": [
    {"id": 1, "type": "service", "photo": "photos/ignored.jpg"},
    {"id": 4, "type": "message", "text": "text only"},
    {"id": 9, "type": "message", "photo": "photos/photo.jpg", "mime_type": "application/octet-stream"},
    {"id": 12, "type": "message", "file": "files/image.webp", "mime_type": "IMAGE/WEBP", "media_type": "document"},
    {"id": 18, "type": "message", "file": "files/manual.pdf", "mime_type": "application/pdf", "media_type": "document"},
    {"id": 21, "type": "message", "photo": "(File not included. Change data exporting settings to download.)"},
    {"id": 25, "type": "message", "photo_skip_reason": "File exceeds maximum size"},
    {"id": 30, "type": "message", "file": "ignored", "mime_type": "image/png", "file_skip_reason": "not downloaded"},
    {"id": 31, "type": "message", "file": "ignored.pdf", "mime_type": "application/pdf", "file_skip_reason": "not downloaded"},
    {"id": 32, "type": "message", "file": "(File not included. Change data exporting settings to download.)", "mime_type": "image/webp", "media_type": "sticker"},
    {"id": 33, "type": "message", "file": "files/absent.gif", "mime_type": "image/gif"},
    {"id": 34, "type": "message", "file": "(File exceeds maximum size. Change data exporting settings to download.)", "mime_type": "image/gif"},
    {"id": 35, "type": "message", "file": "files/absent.mp4", "mime_type": "video/mp4", "media_type": "animation", "file_skip_reason": "not downloaded"}
  ],
  "future_field": {"nested": [1, {"ok": true}]}
}`

func TestDirectoryIterator(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(completeExport))
	writeFixtureFile(t, filepath.Join(directory, "photos", "photo.jpg"), []byte("jpeg bytes"))
	writeFixtureFile(t, filepath.Join(directory, "files", "image.webp"), []byte("webp bytes"))

	reader, err := Open(directory, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if got, want := reader.Metadata(), (Metadata{Name: "Example Channel", Type: "public_channel", ID: 1234567890}); got != want {
		t.Fatalf("metadata = %#v, want %#v", got, want)
	}

	messages := readAllMessages(t, reader)
	if len(messages) != 13 {
		t.Fatalf("got %d messages, want 13", len(messages))
	}
	if messages[0].ID != 1 || messages[0].Image != nil {
		t.Fatalf("service message = %#v", messages[0])
	}
	if messages[1].ID != 4 || messages[1].Image != nil {
		t.Fatalf("text message = %#v", messages[1])
	}
	assertLoadedImage(t, messages[2], "photos/photo.jpg", "jpeg bytes")
	assertLoadedImage(t, messages[3], "files/image.webp", "webp bytes")
	if messages[4].Image != nil {
		t.Fatalf("non-image document unexpectedly selected: %#v", messages[4])
	}
	for _, index := range []int{5, 6, 7} {
		message := messages[index]
		if message.Image == nil || message.Image.State != ImageUnavailable || message.MediaError == "" {
			t.Fatalf("message %d did not expose unavailable media: %#v", message.ID, message)
		}
		if len(message.Image.Data) != 0 || message.Image.Path != "" {
			t.Fatalf("unavailable media unexpectedly has content: %#v", message.Image)
		}
	}
	if messages[8].Image != nil || messages[8].MediaError != "" {
		t.Fatalf("non-image file skip reason must be ignored: %#v", messages[8])
	}
	if messages[9].Image != nil || messages[9].MediaError != "" {
		t.Fatalf("sticker must use the same exclusion semantics as live collection: %#v", messages[9])
	}
	for _, index := range []int{10, 11, 12} {
		if messages[index].Image != nil || messages[index].MediaError != "" {
			t.Fatalf("animation must not participate in the static-image catalog: %#v", messages[index])
		}
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Fatalf("second EOF = %v", err)
	}
}

func TestSelectImageExcludesGIFAndAnimationBeforeAvailabilityCheck(t *testing.T) {
	t.Parallel()
	messageType := "message"
	tests := map[string]wireMessage{
		"GIF MIME type": {
			Type:           &messageType,
			File:           "(File not included. Change data exporting settings to download.)",
			MIMEType:       " IMAGE/GIF; charset=binary ",
			FileSkipReason: json.RawMessage(`"File exceeds maximum size"`),
		},
		"GIF extension": {
			Type:           &messageType,
			File:           "files/animated.GIF",
			MIMEType:       "application/octet-stream",
			FileSkipReason: json.RawMessage(`"not downloaded"`),
		},
		"Telegram animation": {
			Type:            &messageType,
			Photo:           "(File not included. Change data exporting settings to download.)",
			MIMEType:        "video/mp4",
			MediaType:       " Animation ",
			PhotoSkipReason: json.RawMessage(`"not downloaded"`),
		},
	}
	for name, message := range tests {
		message := message
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := selectImage(message); got.state != imageNotApplicable || got.value != "" || got.reason != "" {
				t.Fatalf("selectImage() = %#v, want not applicable", got)
			}
		})
	}
}

func TestZIPWithCommonTopLevelDirectory(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "telegram-export/result.json", data: []byte(completeExport)},
		{name: "telegram-export/photos/photo.jpg", data: []byte("jpeg bytes")},
		{name: "telegram-export/files/image.webp", data: []byte("webp bytes")},
	})

	reader, err := Open(archive, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	messages := readAllMessages(t, reader)
	assertLoadedImage(t, messages[2], "photos/photo.jpg", "jpeg bytes")
	assertLoadedImage(t, messages[3], "files/image.webp", "webp bytes")

	// Reading a ZIP must not extract its common top-level directory.
	if _, err := os.Stat(filepath.Join(filepath.Dir(archive), "telegram-export")); !os.IsNotExist(err) {
		t.Fatalf("ZIP appears to have been extracted: %v", err)
	}
}

func TestRejectsOversizeJSON(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(completeExport))
	_, err := Open(directory, Options{MaxJSONBytes: 32})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
}

func TestRejectsOversizeDirectoryImage(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(singlePhotoExport("photos/large.jpg")))
	writeFixtureFile(t, filepath.Join(directory, "photos", "large.jpg"), bytes.Repeat([]byte{'x'}, 9))
	reader, err := Open(directory, Options{MaxImageBytes: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Next(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
}

func TestRejectsOversizeZIPImage(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "result.json", data: []byte(singlePhotoExport("photos/large.jpg"))},
		{name: "photos/large.jpg", data: bytes.Repeat([]byte{'x'}, 9)},
	})
	reader, err := Open(archive, Options{MaxImageBytes: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Next(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
}

func TestRejectsMediaPathTraversal(t *testing.T) {
	t.Parallel()
	for _, mediaPath := range []string{"../secret.jpg", "photos/../secret.jpg", `..\secret.jpg`, "/etc/passwd", `C:\secret.jpg`} {
		mediaPath := mediaPath
		t.Run(mediaPath, func(t *testing.T) {
			directory := t.TempDir()
			writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(singlePhotoExport(mediaPath)))
			reader, err := Open(directory, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if _, err := reader.Next(); !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestRejectsUnsafeZIPEntry(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "result.json", data: []byte(emptyExport())},
		{name: "../outside", data: []byte("bad")},
	})
	if _, err := Open(archive, Options{}); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("error = %v, want ErrUnsafePath", err)
	}
}

func TestRejectsDirectorySymlink(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(emptyExport()))
	outside := filepath.Join(t.TempDir(), "outside")
	writeFixtureFile(t, outside, []byte("outside"))
	if err := os.Symlink(outside, filepath.Join(directory, "linked.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(directory, Options{}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("error = %v, want ErrSymlink", err)
	}
}

func TestRejectsZIPSymlink(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "result.json", data: []byte(emptyExport())},
		{name: "linked.jpg", data: []byte("target"), mode: os.ModeSymlink | 0o777},
	})
	if _, err := Open(archive, Options{}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("error = %v, want ErrSymlink", err)
	}
}

func TestRejectsAmbiguousResultJSON(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "result.json", data: []byte(emptyExport())},
		{name: "second/result.json", data: []byte(emptyExport())},
	})
	if _, err := Open(archive, Options{}); !errors.Is(err, ErrAmbiguousExport) {
		t.Fatalf("error = %v, want ErrAmbiguousExport", err)
	}
}

func TestRejectsDuplicateNormalizedZIPPath(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "export.zip")
	writeZIP(t, archive, []zipFixture{
		{name: "result.json", data: []byte(emptyExport())},
		{name: "photos/image.jpg", data: []byte("one")},
		{name: "photos/./image.jpg", data: []byte("two")},
	})
	if _, err := Open(archive, Options{}); !errors.Is(err, ErrAmbiguousExport) {
		t.Fatalf("error = %v, want ErrAmbiguousExport", err)
	}
}

func TestRejectsMalformedExport(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"root array":              `[]`,
		"full account export":     `{"personal_information":{},"chats":{"list":[]}}`,
		"metadata after messages": `{"messages":[],"name":"x","type":"public_channel","id":1}`,
		"messages not array":      `{"name":"x","type":"public_channel","id":1,"messages":{}}`,
		"missing message id":      `{"name":"x","type":"public_channel","id":1,"messages":[{"type":"message"}]}`,
		"zero message id":         `{"name":"x","type":"public_channel","id":1,"messages":[{"id":0,"type":"message"}]}`,
		"missing message type":    `{"name":"x","type":"public_channel","id":1,"messages":[{"id":1}]}`,
		"trailing JSON":           emptyExport() + `{}`,
	}
	for name, document := range tests {
		name, document := name, document
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(document))
			reader, err := Open(directory, Options{})
			if err != nil {
				if !errors.Is(err, ErrInvalidExport) {
					t.Fatalf("Open error = %v, want ErrInvalidExport", err)
				}
				return
			}
			defer reader.Close()
			for {
				_, err = reader.Next()
				if err != nil {
					break
				}
			}
			if !errors.Is(err, ErrInvalidExport) {
				t.Fatalf("Next error = %v, want ErrInvalidExport", err)
			}
		})
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeFixtureFile(t, filepath.Join(directory, "result.json"), []byte(emptyExport()))
	reader, err := Open(directory, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Next(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Next after Close = %v, want os.ErrClosed", err)
	}
}

func readAllMessages(t *testing.T, reader *Reader) []Message {
	t.Helper()
	var messages []Message
	for {
		message, err := reader.Next()
		if err == io.EOF {
			return messages
		}
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
}

func assertLoadedImage(t *testing.T, message Message, wantPath, wantData string) {
	t.Helper()
	if message.Image == nil {
		t.Fatalf("message %d has no image", message.ID)
	}
	if message.Image.State != ImageLoaded || message.Image.Path != wantPath || string(message.Image.Data) != wantData {
		t.Fatalf("image = %#v, want loaded %q with %q", message.Image, wantPath, wantData)
	}
	if message.MediaError != "" {
		t.Fatalf("loaded message has MediaError %q", message.MediaError)
	}
}

func singlePhotoExport(mediaPath string) string {
	return fmt.Sprintf(`{"name":"chat","type":"public_channel","id":1,"messages":[{"id":7,"type":"message","photo":%q}]}`, mediaPath)
}

func emptyExport() string {
	return `{"name":"chat","type":"public_channel","id":1,"messages":[]}`
}

func writeFixtureFile(t *testing.T, filename string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0o640); err != nil {
		t.Fatal(err)
	}
}

type zipFixture struct {
	name string
	data []byte
	mode os.FileMode
}

func writeZIP(t *testing.T, filename string, fixtures []zipFixture) {
	t.Helper()
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(file)
	for _, fixture := range fixtures {
		header := &zip.FileHeader{Name: fixture.name, Method: zip.Deflate}
		if fixture.mode != 0 {
			header.SetMode(fixture.mode)
		}
		entry, err := archive.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(entry, strings.NewReader(string(fixture.data))); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
