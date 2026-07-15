package botapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultBaseURL          = "https://api.telegram.org"
	defaultRequestTimeout   = 30 * time.Second
	defaultDownloadTimeout  = 2 * time.Minute
	defaultMaxResponseBytes = int64(4 << 20)
)

var defaultAllowedUpdates = []string{
	"channel_post",
	"edited_channel_post",
	"message",
	"edited_message",
}

// Config configures a Bot API client. HTTPClient may contain a custom
// transport (including a proxy); it is safe to share it between clients.
type Config struct {
	Token            string
	BaseURL          string
	HTTPClient       *http.Client
	RequestTimeout   time.Duration
	DownloadTimeout  time.Duration
	MaxResponseBytes int64
}

// Client is a concurrency-safe Telegram Bot API client.
type Client struct {
	token            string
	baseURL          *url.URL
	httpClient       *http.Client
	requestTimeout   time.Duration
	downloadTimeout  time.Duration
	maxResponseBytes int64
}

// APIError is an unsuccessful JSON response returned by Telegram.
type APIError struct {
	Code        int
	Description string
}

func (e *APIError) Error() string {
	if e.Code == 0 {
		return "Telegram Bot API: " + e.Description
	}
	return fmt.Sprintf("Telegram Bot API error %d: %s", e.Code, e.Description)
}

// ErrFileTooLarge is returned before or while downloading a file that exceeds
// the caller-provided byte limit.
var ErrFileTooLarge = errors.New("Telegram file exceeds download limit")

// IsPermanentFileError reports download failures that retrying the same Bot API
// file cannot fix. Server, rate-limit, timeout and transport failures remain
// retryable. Telegram uses HTTP API error 400 for invalid/expired file IDs.
func IsPermanentFileError(err error) bool {
	if errors.Is(err, ErrFileTooLarge) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest
}

// FileTooLargeError includes the observed size when it is known.
type FileTooLargeError struct {
	Limit int64
	Size  int64
}

func (e *FileTooLargeError) Error() string {
	if e.Size > 0 {
		return fmt.Sprintf("%v: size %d bytes, limit %d bytes", ErrFileTooLarge, e.Size, e.Limit)
	}
	return fmt.Sprintf("%v: limit %d bytes", ErrFileTooLarge, e.Limit)
}

func (e *FileTooLargeError) Unwrap() error { return ErrFileTooLarge }

// New creates a Bot API client.
func New(config Config) (*Client, error) {
	if config.Token == "" || strings.ContainsAny(config.Token, "/\\\r\n") {
		return nil, errors.New("bot API token is empty or malformed")
	}

	base := config.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, errors.New("bot API base URL is invalid")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("bot API base URL must use http or https")
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	httpClient := config.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	requestTimeout := config.RequestTimeout
	if requestTimeout == 0 {
		requestTimeout = defaultRequestTimeout
	}
	downloadTimeout := config.DownloadTimeout
	if downloadTimeout == 0 {
		downloadTimeout = defaultDownloadTimeout
	}
	maxResponseBytes := config.MaxResponseBytes
	if maxResponseBytes == 0 {
		maxResponseBytes = defaultMaxResponseBytes
	}
	if requestTimeout < 0 || downloadTimeout < 0 || maxResponseBytes < 1 {
		return nil, errors.New("bot API timeout or response size configuration is invalid")
	}

	return &Client{
		token:            config.Token,
		baseURL:          parsed,
		httpClient:       httpClient,
		requestTimeout:   requestTimeout,
		downloadTimeout:  downloadTimeout,
		maxResponseBytes: maxResponseBytes,
	}, nil
}

// NewClient is an explicit-name alias for New.
func NewClient(config Config) (*Client, error) { return New(config) }

// AllowedUpdates returns the update types requested by GetUpdates.
func AllowedUpdates() []string {
	return append([]string(nil), defaultAllowedUpdates...)
}

// GetMe validates the token and returns basic information about the bot.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	return call[User](c, ctx, "getMe", struct{}{}, c.requestTimeout)
}

// GetUpdates performs a long-poll request. timeout is Telegram's server-side
// long-poll timeout in seconds.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout int) ([]Update, error) {
	if timeout < 0 {
		return nil, errors.New("getUpdates timeout cannot be negative")
	}
	payload := struct {
		Offset         int64    `json:"offset,omitempty"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{
		Offset:         offset,
		Timeout:        timeout,
		AllowedUpdates: AllowedUpdates(),
	}

	// The local deadline includes the time Telegram is allowed to hold the
	// request plus a separately configurable network/JSON-processing margin.
	requestTimeout := c.requestTimeout + time.Duration(timeout)*time.Second
	return call[[]Update](c, ctx, "getUpdates", payload, requestTimeout)
}

// GetChat returns current information about a chat.
func (c *Client) GetChat(ctx context.Context, chatID int64) (ChatFullInfo, error) {
	payload := struct {
		ChatID int64 `json:"chat_id"`
	}{ChatID: chatID}
	return call[ChatFullInfo](c, ctx, "getChat", payload, c.requestTimeout)
}

// GetChatMember returns the bot's or another user's membership in a chat.
func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (ChatMember, error) {
	if chatID == 0 || userID == 0 {
		return ChatMember{}, errors.New("getChatMember chat_id and user_id must be non-zero")
	}
	payload := struct {
		ChatID int64 `json:"chat_id"`
		UserID int64 `json:"user_id"`
	}{ChatID: chatID, UserID: userID}
	return call[ChatMember](c, ctx, "getChatMember", payload, c.requestTimeout)
}

// CheckChannelDirectMessages verifies the token, target channel membership and
// the exact administrator right required to receive and answer channel DMs.
func (c *Client) CheckChannelDirectMessages(ctx context.Context, channelID int64) error {
	me, err := c.GetMe(ctx)
	if err != nil {
		return err
	}
	member, err := c.GetChatMember(ctx, channelID, me.ID)
	if err != nil {
		return err
	}
	switch member.Status {
	case "creator":
		return nil
	case "administrator":
		if member.CanManageDirectMessages {
			return nil
		}
	}
	return fmt.Errorf("bot lacks can_manage_direct_messages in target channel (status %q)", member.Status)
}

// GetFile resolves a Telegram file identifier into a temporary download path.
func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	if fileID == "" {
		return File{}, errors.New("file_id is empty")
	}
	payload := struct {
		FileID string `json:"file_id"`
	}{FileID: fileID}
	return call[File](c, ctx, "getFile", payload, c.requestTimeout)
}

// SendMessage sends text to a chat or channel direct-messages topic.
func (c *Client) SendMessage(ctx context.Context, request SendMessageRequest) (Message, error) {
	if request.ChatID == 0 {
		return Message{}, errors.New("sendMessage chat_id is zero")
	}
	if request.Text == "" {
		return Message{}, errors.New("sendMessage text is empty")
	}
	return call[Message](c, ctx, "sendMessage", request, c.requestTimeout)
}

// DeleteWebhook disables the webhook without dropping queued updates.
func (c *Client) DeleteWebhook(ctx context.Context) error {
	payload := struct {
		DropPendingUpdates bool `json:"drop_pending_updates"`
	}{DropPendingUpdates: false}
	ok, err := call[bool](c, ctx, "deleteWebhook", payload, c.requestTimeout)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("deleteWebhook returned false")
	}
	return nil
}

// DownloadFile resolves fileID and downloads it into memory, refusing files
// larger than maxBytes. On failure it returns no partial contents.
func (c *Client) DownloadFile(ctx context.Context, fileID string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, errors.New("download byte limit must be between 1 and MaxInt64-1")
	}
	file, err := c.GetFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if file.FileSize > maxBytes {
		return nil, &FileTooLargeError{Limit: maxBytes, Size: file.FileSize}
	}
	if file.FilePath == "" {
		return nil, errors.New("getFile returned an empty file_path")
	}

	endpoint, err := c.fileEndpoint(file.FilePath)
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := withTimeout(ctx, c.downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, c.safeError("create file download request", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.safeError("download Telegram file", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("download Telegram file: empty HTTP response")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download Telegram file: HTTP status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, &FileTooLargeError{Limit: maxBytes, Size: resp.ContentLength}
	}

	contents, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, c.safeError("read Telegram file", err)
	}
	if int64(len(contents)) > maxBytes {
		return nil, &FileTooLargeError{Limit: maxBytes, Size: int64(len(contents))}
	}
	return contents, nil
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code,omitempty"`
	Description string          `json:"description,omitempty"`
}

func call[T any](c *Client, ctx context.Context, method string, payload any, timeout time.Duration) (T, error) {
	var zero T
	body, err := json.Marshal(payload)
	if err != nil {
		return zero, c.safeError("encode "+method+" request", err)
	}
	endpoint := c.methodEndpoint(method)
	requestCtx, cancel := withTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return zero, c.safeError("create "+method+" request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return zero, c.safeError(method, err)
	}
	if resp == nil || resp.Body == nil {
		return zero, errors.New(method + ": empty HTTP response")
	}
	defer resp.Body.Close()

	encoded, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return zero, c.safeError("read "+method+" response", err)
	}
	if int64(len(encoded)) > c.maxResponseBytes {
		return zero, fmt.Errorf("%s response exceeds %d bytes", method, c.maxResponseBytes)
	}

	var envelope apiResponse
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return zero, fmt.Errorf("%s: HTTP status %d with invalid JSON", method, resp.StatusCode)
		}
		return zero, fmt.Errorf("%s: invalid Bot API JSON response", method)
	}
	if !envelope.OK {
		description := c.redact(envelope.Description)
		if description == "" {
			description = "request failed"
		}
		return zero, &APIError{Code: envelope.ErrorCode, Description: description}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, fmt.Errorf("%s: HTTP status %d", method, resp.StatusCode)
	}
	if len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null")) {
		return zero, errors.New(method + ": Bot API response has no result")
	}
	if err := json.Unmarshal(envelope.Result, &zero); err != nil {
		return zero, fmt.Errorf("%s: invalid Bot API result", method)
	}
	return zero, nil
}

func (c *Client) methodEndpoint(method string) string {
	u := *c.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + "/bot" + c.token + "/" + method
	u.RawPath = ""
	return u.String()
}

func (c *Client) fileEndpoint(filePath string) (string, error) {
	trimmed := strings.TrimLeft(filePath, "/")
	if trimmed == "" {
		return "", errors.New("Telegram file path is empty")
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." || part == "." || part == "" {
			return "", errors.New("Telegram file path is invalid")
		}
	}
	u := *c.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + "/file/bot" + c.token + "/" + trimmed
	u.RawPath = ""
	return u.String(), nil
}

func (c *Client) safeError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return errors.New(operation + ": " + c.redact(err.Error()))
}

func (c *Client) redact(value string) string {
	if value == "" {
		return value
	}
	replacements := []string{c.token, url.PathEscape(c.token), url.QueryEscape(c.token)}
	for _, secret := range replacements {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	return value
}

func withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}
