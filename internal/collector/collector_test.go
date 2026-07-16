package collector

import (
	"testing"

	"github.com/k0stett/teleboyankeeper/internal/botapi"
	"github.com/k0stett/teleboyankeeper/internal/store"
)

func TestClassifyImageRequest(t *testing.T) {
	t.Parallel()
	const ownerID int64 = 42_424_242
	owner := func() *botapi.Message {
		return &botapi.Message{
			MessageID: 1,
			Chat:      botapi.Chat{ID: ownerID, Type: "private"},
			From:      &botapi.User{ID: ownerID},
		}
	}

	tests := []struct {
		name      string
		message   *botapi.Message
		allowedID int64
		want      bool
		wantRoute imageRequestRoute
	}{
		{
			name: "channel direct message",
			message: &botapi.Message{
				Chat:                botapi.Chat{ID: -2_001_234_567_890, IsDirectMessages: true},
				DirectMessagesTopic: &botapi.DirectMessagesTopic{TopicID: 17},
			},
			want: true,
			wantRoute: imageRequestRoute{
				Source: store.DMSourceChannelDirectMessages, TopicID: 17,
			},
		},
		{
			name: "configured owner",
			message: func() *botapi.Message {
				m := owner()
				m.MessageThreadID = 23
				return m
			}(),
			allowedID: ownerID,
			want:      true,
			wantRoute: imageRequestRoute{
				Source: store.DMSourceOwnerPrivateChat, SenderUserID: ownerID, MessageThreadID: 23,
			},
		},
		{name: "owner feature disabled", message: owner()},
		{
			name: "different sender",
			message: func() *botapi.Message {
				m := owner()
				m.From.ID++
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "different private chat",
			message: func() *botapi.Message {
				m := owner()
				m.Chat.ID++
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "missing sender",
			message: func() *botapi.Message {
				m := owner()
				m.From = nil
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "bot sender",
			message: func() *botapi.Message {
				m := owner()
				m.From.IsBot = true
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "sender chat",
			message: func() *botapi.Message {
				m := owner()
				m.SenderChat = &botapi.Chat{ID: -1001, Type: "channel"}
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "group carrying owner from",
			message: func() *botapi.Message {
				m := owner()
				m.Chat.Type = "group"
				return m
			}(),
			allowedID: ownerID,
		},
		{
			name: "direct messages flag without topic",
			message: func() *botapi.Message {
				m := owner()
				m.Chat.IsDirectMessages = true
				return m
			}(),
			allowedID: ownerID,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			route, ok := classifyImageRequest(test.message, test.allowedID)
			if ok != test.want || route != test.wantRoute {
				t.Fatalf("route = %#v, %v; want %#v, %v", route, ok, test.wantRoute, test.want)
			}
		})
	}
}

func TestBuildImageRequestJob(t *testing.T) {
	t.Parallel()
	route := imageRequestRoute{Source: store.DMSourceChannelDirectMessages, TopicID: 17}
	message := func() *botapi.Message {
		return &botapi.Message{
			MessageID: 91,
			Chat:      botapi.Chat{ID: -2_001_234_567_890, IsDirectMessages: true},
		}
	}

	t.Run("Telegram photo takes priority over link", func(t *testing.T) {
		m := message()
		m.Text = "https://t.me/example_channel/12345"
		m.Photo = []botapi.PhotoSize{{FileID: "small", Width: 10, Height: 10}, {FileID: "large", FileUniqueID: "unique", Width: 100, Height: 100}}
		job, ok := buildImageRequestJob(123, m, route)
		if !ok || job.FileID != "large" || job.FileUniqueID != "unique" || job.PublicPostUsername != "" || job.PublicPostMessageID != 0 {
			t.Fatalf("job = %#v, %v", job, ok)
		}
	})

	t.Run("public post in text", func(t *testing.T) {
		m := message()
		m.Text = "Проверить: https://t.me/example_channel/12345"
		job, ok := buildImageRequestJob(123, m, route)
		if !ok || job.FileID != "" || job.PublicPostUsername != "example_channel" || job.PublicPostMessageID != 12345 {
			t.Fatalf("job = %#v, %v", job, ok)
		}
		if job.JobID != "message:-2001234567890:91" || job.UpdateID != 123 || job.TopicID != 17 {
			t.Fatalf("job routing = %#v", job)
		}
	})

	t.Run("public post in caption", func(t *testing.T) {
		m := message()
		m.Caption = "https://telegram.me/Example_Channel/42?single"
		job, ok := buildImageRequestJob(124, m, route)
		if !ok || job.PublicPostUsername != "example_channel" || job.PublicPostMessageID != 42 {
			t.Fatalf("job = %#v, %v", job, ok)
		}
	})

	t.Run("ambiguous links are ignored", func(t *testing.T) {
		m := message()
		m.Text = "https://t.me/example_channel/12345 https://t.me/other_channel/7"
		if job, ok := buildImageRequestJob(125, m, route); ok {
			t.Fatalf("ambiguous job = %#v", job)
		}
	})

	t.Run("unsupported content is ignored", func(t *testing.T) {
		m := message()
		m.Text = "https://example.com/image.jpg"
		if job, ok := buildImageRequestJob(126, m, route); ok {
			t.Fatalf("unsupported job = %#v", job)
		}
	})
}
