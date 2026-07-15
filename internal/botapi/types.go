// Package botapi implements the small subset of the Telegram Bot API used by
// TeleBOYANkeeper. It deliberately uses the standard library instead of a Bot
// API SDK so that the wire format remains explicit and easy to audit.
package botapi

import (
	"mime"
	"path/filepath"
	"strings"
)

// User represents a Telegram user or bot.
type User struct {
	ID                        int64  `json:"id"`
	IsBot                     bool   `json:"is_bot"`
	FirstName                 string `json:"first_name"`
	LastName                  string `json:"last_name,omitempty"`
	Username                  string `json:"username,omitempty"`
	LanguageCode              string `json:"language_code,omitempty"`
	CanJoinGroups             bool   `json:"can_join_groups,omitempty"`
	CanReadAllGroupMessages   bool   `json:"can_read_all_group_messages,omitempty"`
	SupportsInlineQueries     bool   `json:"supports_inline_queries,omitempty"`
	CanConnectToBusiness      bool   `json:"can_connect_to_business,omitempty"`
	HasMainWebApp             bool   `json:"has_main_web_app,omitempty"`
	HasTopicsEnabled          bool   `json:"has_topics_enabled,omitempty"`
	AllowsUsersToCreateTopics bool   `json:"allows_users_to_create_topics,omitempty"`
}

// Chat is the compact chat representation included in messages.
type Chat struct {
	ID               int64  `json:"id"`
	Type             string `json:"type"`
	Title            string `json:"title,omitempty"`
	Username         string `json:"username,omitempty"`
	FirstName        string `json:"first_name,omitempty"`
	LastName         string `json:"last_name,omitempty"`
	IsForum          bool   `json:"is_forum,omitempty"`
	IsDirectMessages bool   `json:"is_direct_messages,omitempty"`
}

// ChatFullInfo is returned by getChat. Fields not needed by the application
// are intentionally omitted; encoding/json safely ignores future API fields.
type ChatFullInfo struct {
	Chat
	AccentColorID    int64    `json:"accent_color_id"`
	MaxReactionCount int64    `json:"max_reaction_count"`
	ActiveUsernames  []string `json:"active_usernames,omitempty"`
	ParentChat       *Chat    `json:"parent_chat,omitempty"`
	Description      string   `json:"description,omitempty"`
	InviteLink       string   `json:"invite_link,omitempty"`
	LinkedChatID     int64    `json:"linked_chat_id,omitempty"`
}

// ChatMember contains the administrator capability needed for Channel Direct
// Messages. Other member-specific fields are intentionally omitted.
type ChatMember struct {
	Status                  string `json:"status"`
	User                    User   `json:"user"`
	CanManageDirectMessages bool   `json:"can_manage_direct_messages,omitempty"`
}

// DirectMessagesTopic identifies the per-user topic inside a channel direct
// messages chat.
type DirectMessagesTopic struct {
	TopicID int64 `json:"topic_id"`
	User    *User `json:"user,omitempty"`
}

// PhotoSize represents one available size of a Telegram photo.
type PhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	Width        int64  `json:"width"`
	Height       int64  `json:"height"`
	FileSize     int64  `json:"file_size,omitempty"`
}

// Document represents a general Telegram file.
type Document struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
	FileName     string     `json:"file_name,omitempty"`
	MimeType     string     `json:"mime_type,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
}

// File is the result of getFile.
type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int64  `json:"file_size,omitempty"`
	FilePath     string `json:"file_path,omitempty"`
}

// Message contains the fields used for channel posts and channel direct
// messages. Telegram message identifiers and all peer/topic identifiers use
// int64 to avoid truncation.
type Message struct {
	MessageID           int64                `json:"message_id"`
	MessageThreadID     int64                `json:"message_thread_id,omitempty"`
	DirectMessagesTopic *DirectMessagesTopic `json:"direct_messages_topic,omitempty"`
	From                *User                `json:"from,omitempty"`
	SenderChat          *Chat                `json:"sender_chat,omitempty"`
	Date                int64                `json:"date"`
	Chat                Chat                 `json:"chat"`
	IsTopicMessage      bool                 `json:"is_topic_message,omitempty"`
	ReplyToMessage      *Message             `json:"reply_to_message,omitempty"`
	Text                string               `json:"text,omitempty"`
	Photo               []PhotoSize          `json:"photo,omitempty"`
	Document            *Document            `json:"document,omitempty"`
	Caption             string               `json:"caption,omitempty"`
	MediaGroupID        string               `json:"media_group_id,omitempty"`
}

// Update is a long-polling update relevant to this application.
type Update struct {
	UpdateID          int64    `json:"update_id"`
	Message           *Message `json:"message,omitempty"`
	EditedMessage     *Message `json:"edited_message,omitempty"`
	ChannelPost       *Message `json:"channel_post,omitempty"`
	EditedChannelPost *Message `json:"edited_channel_post,omitempty"`
}

// ReplyParameters identifies a message to reply to.
type ReplyParameters struct {
	MessageID                int64 `json:"message_id"`
	ChatID                   int64 `json:"chat_id,omitempty"`
	AllowSendingWithoutReply bool  `json:"allow_sending_without_reply,omitempty"`
}

// SendMessageRequest is the JSON payload accepted by sendMessage.
type SendMessageRequest struct {
	ChatID                int64            `json:"chat_id"`
	MessageThreadID       int64            `json:"message_thread_id,omitempty"`
	DirectMessagesTopicID int64            `json:"direct_messages_topic_id,omitempty"`
	Text                  string           `json:"text"`
	ReplyParameters       *ReplyParameters `json:"reply_parameters,omitempty"`
}

// LargestPhoto returns the photo with the greatest pixel area. Telegram
// normally orders sizes from smallest to largest, but relying on dimensions
// also handles synthetic and out-of-order updates.
func LargestPhoto(photos []PhotoSize) (PhotoSize, bool) {
	if len(photos) == 0 {
		return PhotoSize{}, false
	}

	best := photos[0]
	for _, candidate := range photos[1:] {
		bestArea := best.Width * best.Height
		candidateArea := candidate.Width * candidate.Height
		if candidateArea > bestArea || (candidateArea == bestArea && candidate.FileSize > best.FileSize) {
			best = candidate
		}
	}
	return best, true
}

// IsImageDocument reports whether a document is a catalog image. GIF files are
// deliberately excluded because the catalog compares still pictures only.
// Telegram normally supplies a MIME type; a conservative filename fallback
// covers old/synthetic updates where it is absent.
func IsImageDocument(document *Document) bool {
	if document == nil {
		return false
	}
	if mediaType := strings.ToLower(strings.TrimSpace(document.MimeType)); mediaType != "" {
		return isCatalogImageMIME(mediaType)
	}

	extension := strings.ToLower(filepath.Ext(document.FileName))
	if extension == "" {
		return false
	}
	return isCatalogImageMIME(mime.TypeByExtension(extension))
}

func isCatalogImageMIME(mediaType string) bool {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	return strings.HasPrefix(mediaType, "image/") && len(mediaType) > len("image/") && mediaType != "image/gif"
}

// ImageFile extracts the best downloadable image from a message. Photos take
// precedence over image documents, matching Telegram's native image semantics.
func (m Message) ImageFile() (fileID, uniqueID, mimeType string, ok bool) {
	if photo, found := LargestPhoto(m.Photo); found && photo.FileID != "" {
		return photo.FileID, photo.FileUniqueID, "image/jpeg", true
	}
	if IsImageDocument(m.Document) && m.Document.FileID != "" {
		return m.Document.FileID, m.Document.FileUniqueID, m.Document.MimeType, true
	}
	return "", "", "", false
}
