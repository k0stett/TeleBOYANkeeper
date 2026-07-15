package botapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const testToken = "123456:TOP_SECRET_TOKEN"

func TestSendMessageDirectMessagesPayload(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/bot"+testToken+"/sendMessage"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		var payload SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		want := SendMessageRequest{
			ChatID:                -4_000_000_000_000,
			DirectMessagesTopicID: 3_000_000_000_001,
			Text:                  "https://t.me/example/987654321",
			ReplyParameters: &ReplyParameters{
				MessageID: 5_000_000_001,
			},
		}
		if !reflect.DeepEqual(payload, want) {
			t.Errorf("payload = %#v, want %#v", payload, want)
		}
		writeJSON(t, w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"message_id": 5_000_000_002,
				"date":       1,
				"chat": map[string]any{
					"id":                 want.ChatID,
					"type":               "supergroup",
					"is_direct_messages": true,
				},
			},
		})
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	request := SendMessageRequest{
		ChatID:                -4_000_000_000_000,
		DirectMessagesTopicID: 3_000_000_000_001,
		Text:                  "https://t.me/example/987654321",
		ReplyParameters:       &ReplyParameters{MessageID: 5_000_000_001},
	}
	message, err := client.SendMessage(context.Background(), request)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if message.MessageID != 5_000_000_002 || message.Chat.ID != request.ChatID || !message.Chat.IsDirectMessages {
		t.Fatalf("unexpected response: %#v", message)
	}
}

func TestPrivateSendMessageOmitsDirectMessagesTopic(t *testing.T) {
	t.Parallel()
	payload, err := json.Marshal(SendMessageRequest{
		ChatID: 42_424_242,
		Text:   "Проверка боянометром пройдена успешно.",
		ReplyParameters: &ReplyParameters{
			MessageID: 42, AllowSendingWithoutReply: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["direct_messages_topic_id"]; exists {
		t.Fatalf("private payload contains direct_messages_topic_id: %s", payload)
	}
	if _, exists := fields["message_thread_id"]; exists {
		t.Fatalf("root private-chat payload contains message_thread_id: %s", payload)
	}
}

func TestGetUpdatesAllowedTypes(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Offset         int64    `json:"offset"`
			Timeout        int      `json:"timeout"`
			AllowedUpdates []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if payload.Offset != 9_000_000_000 || payload.Timeout != 7 {
			t.Errorf("unexpected offset/timeout: %#v", payload)
		}
		if !reflect.DeepEqual(payload.AllowedUpdates, AllowedUpdates()) {
			t.Errorf("allowed_updates = %q, want %q", payload.AllowedUpdates, AllowedUpdates())
		}
		writeJSON(t, w, map[string]any{"ok": true, "result": []any{}})
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	updates, err := client.GetUpdates(context.Background(), 9_000_000_000, 7)
	if err != nil {
		t.Fatalf("GetUpdates: %v", err)
	}
	if len(updates) != 0 {
		t.Fatalf("updates = %#v", updates)
	}
}

func TestDeleteWebhookKeepsPendingUpdates(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if value, exists := payload["drop_pending_updates"]; !exists || value != false {
			t.Errorf("drop_pending_updates = %#v (exists %v), want false", value, exists)
		}
		writeJSON(t, w, map[string]any{"ok": true, "result": true})
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	if err := client.DeleteWebhook(context.Background()); err != nil {
		t.Fatalf("DeleteWebhook: %v", err)
	}
}

func TestCheckChannelDirectMessages(t *testing.T) {
	t.Parallel()
	const botID int64 = 9_876_543_210
	const channelID int64 = -1_001_234_567_890
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			writeJSON(t, w, map[string]any{"ok": true, "result": map[string]any{
				"id": botID, "is_bot": true, "first_name": "keeper",
			}})
		case strings.HasSuffix(r.URL.Path, "/getChatMember"):
			var request struct {
				ChatID int64 `json:"chat_id"`
				UserID int64 `json:"user_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request.ChatID != channelID || request.UserID != botID {
				t.Fatalf("unexpected membership request: %#v", request)
			}
			writeJSON(t, w, map[string]any{"ok": true, "result": map[string]any{
				"status":                     "administrator",
				"user":                       map[string]any{"id": botID, "is_bot": true, "first_name": "keeper"},
				"can_manage_direct_messages": true,
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	if err := client.CheckChannelDirectMessages(context.Background(), channelID); err != nil {
		t.Fatalf("CheckChannelDirectMessages: %v", err)
	}
}

func TestErrorsRedactToken(t *testing.T) {
	t.Run("transport error", func(t *testing.T) {
		client := newTestClient(t, "https://telegram.invalid", &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request %s failed for token %s", r.URL.String(), testToken)
			}),
		})
		_, err := client.GetMe(context.Background())
		assertTokenRedacted(t, err)
	})

	t.Run("API description", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, map[string]any{
				"ok":          false,
				"error_code":  401,
				"description": "bad token " + testToken + " / " + url.PathEscape(testToken),
			})
		}))
		defer server.Close()

		client := newTestClient(t, server.URL, server.Client())
		_, err := client.GetMe(context.Background())
		assertTokenRedacted(t, err)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != 401 {
			t.Fatalf("error = %T %v, want APIError 401", err, err)
		}
	})
}

func TestDownloadFileEnforcesStreamingSizeLimit(t *testing.T) {
	t.Parallel()

	const limit = int64(8)
	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + testToken + "/getFile":
			writeJSON(t, w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"file_id":        "image-id",
					"file_unique_id": "unique-id",
					"file_path":      "photos/image.jpg",
				},
			})
		case "/file/bot" + testToken + "/photos/image.jpg":
			downloads.Add(1)
			// Deliberately omit Content-Length to exercise the streaming guard.
			w.Header().Set("Content-Length", "-1")
			_, _ = w.Write([]byte("123456789"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	contents, err := client.DownloadFile(context.Background(), "image-id", limit)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("DownloadFile error = %v, want ErrFileTooLarge", err)
	}
	if contents != nil {
		t.Fatalf("partial contents leaked: %q", contents)
	}
	if downloads.Load() != 1 {
		t.Fatalf("download requests = %d, want 1", downloads.Load())
	}
}

func TestDownloadFileRejectsKnownOversizeBeforeDownload(t *testing.T) {
	t.Parallel()

	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/file/") {
			downloads.Add(1)
		}
		writeJSON(t, w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"file_id":   "large-id",
				"file_size": 1025,
				"file_path": "large.jpg",
			},
		})
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, server.Client())
	_, err := client.DownloadFile(context.Background(), "large-id", 1024)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("DownloadFile error = %v, want ErrFileTooLarge", err)
	}
	if downloads.Load() != 0 {
		t.Fatalf("oversize file was downloaded")
	}
}

func TestImageHelpers(t *testing.T) {
	t.Parallel()

	message := Message{
		Photo: []PhotoSize{
			{FileID: "medium", FileUniqueID: "u-medium", Width: 320, Height: 320, FileSize: 20},
			{FileID: "small", FileUniqueID: "u-small", Width: 100, Height: 100, FileSize: 10},
			{FileID: "large", FileUniqueID: "u-large", Width: 1280, Height: 720, FileSize: 30},
		},
		Document: &Document{FileID: "document", FileUniqueID: "u-document", MimeType: "image/png"},
	}
	fileID, uniqueID, mimeType, ok := message.ImageFile()
	if !ok || fileID != "large" || uniqueID != "u-large" || mimeType != "image/jpeg" {
		t.Fatalf("ImageFile = %q, %q, %q, %v", fileID, uniqueID, mimeType, ok)
	}

	documentMessage := Message{Document: &Document{
		FileID: "document", FileUniqueID: "u-document", MimeType: "image/png",
	}}
	fileID, uniqueID, mimeType, ok = documentMessage.ImageFile()
	if !ok || fileID != "document" || uniqueID != "u-document" || mimeType != "image/png" {
		t.Fatalf("document ImageFile = %q, %q, %q, %v", fileID, uniqueID, mimeType, ok)
	}

	if IsImageDocument(&Document{MimeType: "application/pdf", FileName: "misleading.png"}) {
		t.Fatal("non-image MIME type must take precedence over filename")
	}
}

func TestImageFileExcludesGIFDocuments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		document Document
		want     bool
	}{
		{name: "jpeg MIME", document: Document{MimeType: "image/jpeg"}, want: true},
		{name: "png MIME", document: Document{MimeType: "image/png"}, want: true},
		{name: "webp MIME", document: Document{MimeType: "image/webp"}, want: true},
		{name: "case insensitive MIME", document: Document{MimeType: " IMAGE/PNG "}, want: true},
		{name: "gif MIME", document: Document{MimeType: "image/gif"}},
		{name: "gif MIME with parameter", document: Document{MimeType: "image/gif; charset=binary"}},
		{name: "gif filename fallback", document: Document{FileName: "animation.GIF"}},
		{name: "png filename fallback", document: Document{FileName: "picture.png"}, want: true},
		{name: "incomplete image MIME", document: Document{MimeType: "image/"}},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			test.document.FileID = "document"
			if got := IsImageDocument(&test.document); got != test.want {
				t.Fatalf("IsImageDocument() = %v, want %v", got, test.want)
			}
			_, _, _, ok := (Message{Document: &test.document}).ImageFile()
			if ok != test.want {
				t.Fatalf("ImageFile() ok = %v, want %v", ok, test.want)
			}
		})
	}
}

func newTestClient(t *testing.T, baseURL string, httpClient *http.Client) *Client {
	t.Helper()
	client, err := New(Config{Token: testToken, BaseURL: baseURL, HTTPClient: httpClient})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func assertTokenRedacted(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	message := err.Error()
	for _, secret := range []string{testToken, url.PathEscape(testToken), url.QueryEscape(testToken)} {
		if secret != "" && strings.Contains(message, secret) {
			t.Fatalf("error exposes token: %q", message)
		}
	}
	if !strings.Contains(message, "[REDACTED]") {
		t.Fatalf("error does not show redaction marker: %q", message)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
