// Package publicpost resolves static images from public Telegram post links.
// It never follows a user-provided URL: links are reduced to a validated
// username/message-ID pair and all network endpoints are synthesized locally.
package publicpost

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	postURLPattern  = regexp.MustCompile(`(?i)https://(?:t\.me|telegram\.me)/[^\s<>"']+`)
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{4,32}$`)
)

// Ref is the normalized identity of one message in a public Telegram channel
// or group. Private /c/ links deliberately cannot be represented.
type Ref struct {
	Username  string
	MessageID int64
}

// Validate checks the durable representation again before network access.
func (r Ref) Validate() error {
	if !usernamePattern.MatchString(r.Username) {
		return errors.New("public Telegram username is invalid")
	}
	if r.MessageID <= 0 {
		return errors.New("public Telegram message ID must be positive")
	}
	return nil
}

// ParseURL accepts an HTTPS public-post link and discards any harmless query
// or fragment. The returned Ref is safe to persist; callers must construct
// their own canonical network URL from it.
func ParseURL(raw string) (Ref, error) {
	raw = strings.TrimSpace(strings.TrimRight(raw, ".,;:!?)]}»"))
	u, err := url.Parse(raw)
	if err != nil {
		return Ref{}, errors.New("public Telegram post URL is invalid")
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return Ref{}, errors.New("public Telegram post URL must use plain HTTPS")
	}
	host := strings.ToLower(u.Hostname())
	if host != "t.me" && host != "telegram.me" {
		return Ref{}, errors.New("public Telegram post URL has an unsupported host")
	}
	// Reject encoded path separators and other ambiguous path spellings.
	if u.RawPath != "" || strings.Contains(u.EscapedPath(), "%") {
		return Ref{}, errors.New("public Telegram post URL has an encoded path")
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 3 && strings.EqualFold(parts[0], "s") {
		parts = parts[1:]
	}
	if len(parts) != 2 || !usernamePattern.MatchString(parts[0]) {
		return Ref{}, errors.New("public Telegram post URL path is invalid")
	}
	messageID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || messageID <= 0 {
		return Ref{}, errors.New("public Telegram post URL has an invalid message ID")
	}
	ref := Ref{Username: strings.ToLower(parts[0]), MessageID: messageID}
	if err := ref.Validate(); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// FindOne finds exactly one distinct supported public-post link in the given
// texts. Repeated copies of the same link are harmless; two different links
// are ambiguous and intentionally ignored.
func FindOne(texts ...string) (Ref, bool) {
	var result Ref
	found := false
	for _, text := range texts {
		for _, candidate := range postURLPattern.FindAllString(text, -1) {
			ref, err := ParseURL(candidate)
			if err != nil {
				continue
			}
			if found && ref != result {
				return Ref{}, false
			}
			result, found = ref, true
		}
	}
	return result, found
}

// URL returns the canonical user-facing link for the post.
func (r Ref) URL() string {
	return fmt.Sprintf("https://t.me/%s/%d", r.Username, r.MessageID)
}

// WidgetURL returns the single-message public Post Widget endpoint. single=1
// prevents Telegram from including neighbouring album entries.
func (r Ref) WidgetURL() string {
	return r.URL() + "?embed=1&mode=tme&single=1"
}
