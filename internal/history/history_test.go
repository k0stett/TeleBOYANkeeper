package history

import (
	"testing"

	querymessages "github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/tg"
)

func TestBoundedBuffer(t *testing.T) {
	t.Parallel()
	w := &boundedBuffer{limit: 3}
	if _, err := w.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("d")); err == nil {
		t.Fatal("expected size limit error")
	}
	if !w.exceeded {
		t.Fatal("expected exceeded flag")
	}
}

func TestIsStickerDocument(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		attributes []tg.DocumentAttributeClass
		want       bool
	}{
		{
			name:       "ordinary webp image",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{}},
		},
		{
			name:       "static sticker",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}},
			want:       true,
		},
		{
			name:       "custom emoji",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeCustomEmoji{}},
			want:       true,
		},
		{
			name:       "image with attached stickers",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeHasStickers{}},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			elem := querymessages.Elem{Msg: &tg.Message{
				Media: &tg.MessageMediaDocument{Document: &tg.Document{
					MimeType:   "image/webp",
					Attributes: test.attributes,
				}},
			}}
			if got := isStickerDocument(elem); got != test.want {
				t.Fatalf("isStickerDocument() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestIsCatalogImageMIME(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mimeType string
		want     bool
	}{
		{mimeType: "image/jpeg", want: true},
		{mimeType: "image/png", want: true},
		{mimeType: "image/webp", want: true},
		{mimeType: " IMAGE/PNG ", want: true},
		{mimeType: "image/gif"},
		{mimeType: "image/gif; charset=binary"},
		{mimeType: "image/"},
		{mimeType: "video/mp4"},
		{mimeType: ""},
	}

	for _, test := range tests {
		test := test
		t.Run(test.mimeType, func(t *testing.T) {
			t.Parallel()
			if got := isCatalogImageMIME(test.mimeType); got != test.want {
				t.Fatalf("isCatalogImageMIME(%q) = %v, want %v", test.mimeType, got, test.want)
			}
		})
	}
}
