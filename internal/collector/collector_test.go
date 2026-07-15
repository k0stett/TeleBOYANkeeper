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
