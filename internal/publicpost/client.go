package publicpost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/workerr"
	xhtml "golang.org/x/net/html"
)

const (
	defaultRequestTimeout = 20 * time.Second
	defaultMaxPageBytes   = int64(512 << 10)
)

var (
	cdnHostPattern       = regexp.MustCompile(`^cdn[0-9]+\.(?:telesco\.pe|telegram-cdn\.org|cdn-telegram\.org)$`)
	backgroundURLPattern = regexp.MustCompile(`(?i)background-image\s*:\s*url\(\s*(?:'([^']+)'|"([^"]+)"|([^'"\s\)]+))\s*\)`)
)

// Config controls bounded access to Telegram's public Post Widget. HTTPClient
// should use the same configured proxy as the Bot API, but must not attach bot
// credentials or any other authorization headers.
type Config struct {
	HTTPClient     *http.Client
	RequestTimeout time.Duration
	MaxPageBytes   int64
}

// Client downloads the first static photo belonging to an exact public post.
type Client struct {
	httpClient     *http.Client
	requestTimeout time.Duration
	maxPageBytes   int64
}

// New creates a public Post Widget client. Redirects are disabled because both
// the page and ephemeral media endpoints have strict hostname allowlists.
func New(config Config) (*Client, error) {
	timeout := config.RequestTimeout
	if timeout == 0 {
		timeout = defaultRequestTimeout
	}
	pageLimit := config.MaxPageBytes
	if pageLimit == 0 {
		pageLimit = defaultMaxPageBytes
	}
	if timeout < 0 || pageLimit <= 0 || pageLimit == math.MaxInt64 {
		return nil, errors.New("public Telegram post timeout or page limit is invalid")
	}

	base := config.HTTPClient
	if base == nil {
		base = &http.Client{}
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{httpClient: &client, requestTimeout: timeout, maxPageBytes: pageLimit}, nil
}

// DownloadImage resolves ref through Telegram's public Post Widget. found is
// false for a valid post without a static photo; callers must not answer such
// requests. Transport/server failures remain retryable, while malformed or
// oversized input is marked as permanent through workerr.
func (c *Client) DownloadImage(ctx context.Context, ref Ref, maxBytes int64) ([]byte, bool, error) {
	if err := ref.Validate(); err != nil {
		return nil, false, workerr.Permanent(err)
	}
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, false, workerr.Permanentf("public Telegram image byte limit is invalid")
	}

	page, status, err := c.get(ctx, ref.WidgetURL(), "text/html", c.maxPageBytes)
	if err != nil {
		return nil, false, fmt.Errorf("fetch public Telegram post: %w", err)
	}
	if status == http.StatusNotFound || status == http.StatusGone {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, classifyStatus("public Telegram post", status)
	}

	mediaURL, found, err := photoURL(page, ref)
	if err != nil {
		return nil, false, workerr.Permanent(err)
	}
	if !found {
		return nil, false, nil
	}
	if err := validateMediaURL(mediaURL); err != nil {
		return nil, false, workerr.Permanent(err)
	}

	image, status, contentType, err := c.getMedia(ctx, mediaURL, maxBytes)
	if err != nil {
		return nil, false, fmt.Errorf("fetch public Telegram image: %w", err)
	}
	if status != http.StatusOK {
		return nil, false, classifyStatus("public Telegram image", status)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, false, workerr.Permanentf("public Telegram image has an invalid content type")
	}
	// Some CDN responses use application/octet-stream. Sniff the bounded body
	// as well so a GIF is still treated as intentionally unsupported instead
	// of becoming a noisy analyzer dead-letter job.
	detectedType, _, _ := mime.ParseMediaType(http.DetectContentType(image))
	if strings.EqualFold(mediaType, "image/gif") || strings.EqualFold(detectedType, "image/gif") {
		return nil, false, nil
	}
	if !strings.HasPrefix(strings.ToLower(mediaType), "image/") && !strings.EqualFold(mediaType, "application/octet-stream") {
		return nil, false, workerr.Permanentf("public Telegram media is not an image")
	}
	return image, true, nil
}

func (c *Client) get(ctx context.Context, endpoint, accept string, limit int64) ([]byte, int, error) {
	requestCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, errors.New("create public Telegram request")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "TeleBOYANkeeper/1")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, safeRequestError(requestCtx, "public Telegram request", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, 0, errors.New("public Telegram request returned an empty response")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, nil
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "text/html") {
		return nil, resp.StatusCode, workerr.Permanentf("public Telegram post did not return HTML")
	}
	body, err := readBounded(resp.Body, resp.ContentLength, limit)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func (c *Client) getMedia(ctx context.Context, endpoint string, limit int64) ([]byte, int, string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, "", errors.New("create public Telegram media request")
	}
	req.Header.Set("Accept", "image/*")
	req.Header.Set("User-Agent", "TeleBOYANkeeper/1")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, "", safeRequestError(requestCtx, "public Telegram media request", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, 0, "", errors.New("public Telegram media request returned an empty response")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, resp.Header.Get("Content-Type"), nil
	}
	body, err := readBounded(resp.Body, resp.ContentLength, limit)
	if err != nil {
		return nil, resp.StatusCode, resp.Header.Get("Content-Type"), err
	}
	return body, resp.StatusCode, resp.Header.Get("Content-Type"), nil
}

func readBounded(reader io.Reader, contentLength, limit int64) ([]byte, error) {
	if contentLength > limit {
		return nil, workerr.Permanentf("public Telegram response exceeds %d bytes", limit)
	}
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, errors.New("read public Telegram response")
	}
	if int64(len(body)) > limit {
		return nil, workerr.Permanentf("public Telegram response exceeds %d bytes", limit)
	}
	return body, nil
}

func classifyStatus(subject string, status int) error {
	if status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500 {
		return fmt.Errorf("%s returned retryable HTTP status %d", subject, status)
	}
	return workerr.Permanentf("%s returned HTTP status %d", subject, status)
}

func safeRequestError(ctx context.Context, operation string, _ error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	// net/http includes the complete opaque CDN URL in url.Error. Do not let
	// that signed URL reach durable queue status or application logs.
	return errors.New(operation + " failed")
}

func photoURL(document []byte, ref Ref) (string, bool, error) {
	root, err := xhtml.Parse(bytes.NewReader(document))
	if err != nil {
		return "", false, fmt.Errorf("parse public Telegram widget: %w", err)
	}
	widget := findExactWidget(root, ref)
	if widget == nil {
		if hasClassInTree(root, "err_message") {
			return "", false, nil
		}
		return "", false, errors.New("public Telegram widget does not identify the requested post")
	}

	var malformed bool
	var walk func(*xhtml.Node) (string, bool)
	walk = func(node *xhtml.Node) (string, bool) {
		if node.Type == xhtml.ElementNode && node.Data == "a" && hasClass(node, "tgme_widget_message_photo_wrap") {
			href, ok := attribute(node, "href")
			if !ok {
				malformed = true
			} else if linked, parseErr := ParseURL(href); parseErr == nil && linked == ref {
				style, styleOK := attribute(node, "style")
				if !styleOK {
					malformed = true
				} else if imageURL, styleErr := backgroundImageURL(style); styleErr == nil {
					return imageURL, true
				} else {
					malformed = true
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			if imageURL, ok := walk(child); ok {
				return imageURL, true
			}
		}
		return "", false
	}
	if imageURL, ok := walk(widget); ok {
		return imageURL, true, nil
	}
	if malformed {
		return "", false, errors.New("public Telegram photo markup is malformed")
	}
	return "", false, nil
}

func findExactWidget(node *xhtml.Node, ref Ref) *xhtml.Node {
	wantPost := ref.Username + "/" + strconv.FormatInt(ref.MessageID, 10)
	wantID := strconv.FormatInt(ref.MessageID, 10)
	if node.Type == xhtml.ElementNode && node.Data == "div" && hasClass(node, "tgme_widget_message") {
		post, postOK := attribute(node, "data-post")
		postID, idOK := attribute(node, "data-post-id")
		if postOK && idOK && strings.EqualFold(post, wantPost) && postID == wantID {
			return node
		}
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findExactWidget(child, ref); found != nil {
			return found
		}
	}
	return nil
}

func hasClassInTree(node *xhtml.Node, class string) bool {
	if node.Type == xhtml.ElementNode && hasClass(node, class) {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if hasClassInTree(child, class) {
			return true
		}
	}
	return false
}

func hasClass(node *xhtml.Node, want string) bool {
	classes, ok := attribute(node, "class")
	if !ok {
		return false
	}
	for _, class := range strings.Fields(classes) {
		if class == want {
			return true
		}
	}
	return false
}

func attribute(node *xhtml.Node, key string) (string, bool) {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val, true
		}
	}
	return "", false
}

func backgroundImageURL(style string) (string, error) {
	match := backgroundURLPattern.FindStringSubmatch(style)
	if match == nil {
		return "", errors.New("background image URL is absent")
	}
	for _, candidate := range match[1:] {
		if candidate != "" {
			return stdhtml.UnescapeString(candidate), nil
		}
	}
	return "", errors.New("background image URL is empty")
}

func validateMediaURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return errors.New("public Telegram image URL is invalid")
	}
	if u.RawPath != "" || !cdnHostPattern.MatchString(strings.ToLower(u.Hostname())) {
		return errors.New("public Telegram image URL has an unsupported host or path")
	}
	if !strings.HasPrefix(u.Path, "/file/") || len(u.Path) <= len("/file/") || u.Fragment != "" {
		return errors.New("public Telegram image URL has an unsupported host or path")
	}
	return nil
}
