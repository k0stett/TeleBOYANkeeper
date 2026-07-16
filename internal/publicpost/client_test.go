package publicpost

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k0stett/teleboyankeeper/internal/imageproc"
	"github.com/k0stett/teleboyankeeper/internal/workerr"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestDownloadImageFromExactWidget(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	imageBytes := testJPEG(t)
	var requests []string
	client := testClient(t, func(request *http.Request) (*http.Response, error) {
		requests = append(requests, request.URL.String())
		switch request.URL.Host {
		case "t.me":
			if got, want := request.URL.String(), ref.WidgetURL(); got != want {
				t.Fatalf("widget request = %q, want %q", got, want)
			}
			return response(http.StatusOK, "text/html; charset=utf-8", exactPhotoHTML(ref, "https://cdn4.telesco.pe/file/example.jpg")), nil
		case "cdn4.telesco.pe":
			return byteResponse(http.StatusOK, "image/jpeg", imageBytes), nil
		default:
			t.Fatalf("unexpected request host %q", request.URL.Host)
			return nil, nil
		}
	})

	got, found, err := client.DownloadImage(context.Background(), ref, 1<<20)
	if err != nil || !found || !bytes.Equal(got, imageBytes) {
		t.Fatalf("DownloadImage() = %d bytes, %v, %v", len(got), found, err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %v, want widget and image", requests)
	}
}

func TestDownloadImageIgnoresPostsWithoutStaticPhoto(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	tests := []struct {
		name string
		html string
	}{
		{
			name: "text only",
			html: `<div class="tgme_widget_message js-widget_message" data-post="example_channel/12345" data-post-id="12345"><div>text</div></div>`,
		},
		{
			name: "video thumbnail",
			html: `<div class="tgme_widget_message js-widget_message" data-post="example_channel/12345" data-post-id="12345"><i class="tgme_widget_message_video_thumb" style="background-image:url('https://cdn4.telesco.pe/file/thumb.jpg')"></i></div>`,
		},
		{name: "missing post", html: `<div class="err_message">Post not found</div>`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := testClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK, "text/html", test.html), nil
			})
			image, found, err := client.DownloadImage(context.Background(), ref, 1<<20)
			if err != nil || found || image != nil {
				t.Fatalf("DownloadImage() = %v, %v, %v; want nil, false, nil", image, found, err)
			}
			if calls != 1 {
				t.Fatalf("requests = %d, want 1", calls)
			}
		})
	}
}

func TestDownloadImageRejectsMismatchedOrUnsafeMarkup(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	tests := []struct {
		name string
		html string
	}{
		{
			name: "different post",
			html: `<div class="tgme_widget_message" data-post="example_channel/12346" data-post-id="12346"></div>`,
		},
		{name: "loopback media", html: exactPhotoHTML(ref, "http://127.0.0.1/private")},
		{name: "lookalike CDN", html: exactPhotoHTML(ref, "https://cdn4.telesco.pe.evil.example/file/image.jpg")},
		{name: "wrong CDN path", html: exactPhotoHTML(ref, "https://cdn4.telesco.pe/private/image.jpg")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := testClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK, "text/html", test.html), nil
			})
			_, _, err := client.DownloadImage(context.Background(), ref, 1<<20)
			if err == nil || !workerr.IsPermanent(err) {
				t.Fatalf("error = %v, want permanent", err)
			}
			if calls != 1 {
				t.Fatalf("requests = %d, want 1", calls)
			}
		})
	}
}

func TestDownloadImageClassifiesHTTPFailuresAndLimits(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	t.Run("rate limit is retryable", func(t *testing.T) {
		client := testClient(t, func(*http.Request) (*http.Response, error) {
			return response(http.StatusTooManyRequests, "text/html", ""), nil
		})
		_, _, err := client.DownloadImage(context.Background(), ref, 1<<20)
		if err == nil || workerr.IsPermanent(err) {
			t.Fatalf("error = %v, want retryable", err)
		}
	})
	t.Run("redirect is not followed", func(t *testing.T) {
		calls := 0
		client := testClient(t, func(*http.Request) (*http.Response, error) {
			calls++
			resp := response(http.StatusFound, "text/html", "")
			resp.Header.Set("Location", "http://127.0.0.1/private")
			return resp, nil
		})
		_, _, err := client.DownloadImage(context.Background(), ref, 1<<20)
		if err == nil || !workerr.IsPermanent(err) || calls != 1 {
			t.Fatalf("error = %v, calls = %d; want permanent and one request", err, calls)
		}
	})
	t.Run("page body limit", func(t *testing.T) {
		client, err := New(Config{
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, "text/html", strings.Repeat("x", 33)), nil
			})},
			RequestTimeout: time.Second,
			MaxPageBytes:   32,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = client.DownloadImage(context.Background(), ref, 1<<20)
		if err == nil || !workerr.IsPermanent(err) {
			t.Fatalf("error = %v, want permanent size error", err)
		}
	})
}

func TestDownloadImageSkipsGIFAndRedactsOpaqueMediaURL(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	const opaqueURL = "https://cdn4.telesco.pe/file/private-signed-value.gif?token=secret"
	t.Run("GIF", func(t *testing.T) {
		client := testClient(t, func(request *http.Request) (*http.Response, error) {
			if request.URL.Host == "t.me" {
				return response(http.StatusOK, "text/html", exactPhotoHTML(ref, opaqueURL)), nil
			}
			return byteResponse(http.StatusOK, "image/gif", []byte("GIF89a")), nil
		})
		image, found, err := client.DownloadImage(context.Background(), ref, 1<<20)
		if err != nil || found || image != nil {
			t.Fatalf("DownloadImage() = %v, %v, %v; want GIF skipped", image, found, err)
		}
	})
	t.Run("GIF served as octet stream", func(t *testing.T) {
		client := testClient(t, func(request *http.Request) (*http.Response, error) {
			if request.URL.Host == "t.me" {
				return response(http.StatusOK, "text/html", exactPhotoHTML(ref, opaqueURL)), nil
			}
			return byteResponse(http.StatusOK, "application/octet-stream", []byte("GIF89a")), nil
		})
		image, found, err := client.DownloadImage(context.Background(), ref, 1<<20)
		if err != nil || found || image != nil {
			t.Fatalf("DownloadImage() = %v, %v, %v; want octet-stream GIF skipped", image, found, err)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		client := testClient(t, func(request *http.Request) (*http.Response, error) {
			if request.URL.Host == "t.me" {
				return response(http.StatusOK, "text/html", exactPhotoHTML(ref, opaqueURL)), nil
			}
			return nil, errors.New("failure mentioning " + request.URL.String())
		})
		_, _, err := client.DownloadImage(context.Background(), ref, 1<<20)
		if err == nil || strings.Contains(err.Error(), "private-signed-value") || strings.Contains(err.Error(), "token=secret") {
			t.Fatalf("unsafe error = %q", err)
		}
	})
}

func TestDownloadImageLive(t *testing.T) {
	raw := os.Getenv("TELEBOYANKEEPER_LIVE_PUBLIC_POST")
	if raw == "" {
		t.Skip("set TELEBOYANKEEPER_LIVE_PUBLIC_POST for an opt-in public Telegram integration check")
	}
	ref, err := ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{RequestTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	data, found, err := client.DownloadImage(context.Background(), ref, 20<<20)
	if err != nil || !found {
		t.Fatalf("live DownloadImage() = %d bytes, %v, %v", len(data), found, err)
	}
	if _, err := imageproc.ProcessBytes(data, imageproc.Limits{MaxBytes: 20 << 20, MaxPixels: 8_000_000}); err != nil {
		t.Fatalf("live image does not pass production processing: %v", err)
	}
}

func TestDownloadImageLiveNonImage(t *testing.T) {
	raw := os.Getenv("TELEBOYANKEEPER_LIVE_NON_IMAGE_POST")
	if raw == "" {
		t.Skip("set TELEBOYANKEEPER_LIVE_NON_IMAGE_POST for an opt-in non-image integration check")
	}
	ref, err := ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{RequestTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	data, found, err := client.DownloadImage(context.Background(), ref, 20<<20)
	if err != nil || found || data != nil {
		t.Fatalf("live non-image DownloadImage() = %d bytes, %v, %v", len(data), found, err)
	}
}

func testClient(t *testing.T, roundTrip roundTripFunc) *Client {
	t.Helper()
	client, err := New(Config{
		HTTPClient:     &http.Client{Transport: roundTrip},
		RequestTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func exactPhotoHTML(ref Ref, imageURL string) string {
	return `<html><body><div class="tgme_widget_message js-widget_message" data-post="` + ref.Username + `/` +
		strings.TrimPrefix(ref.URL(), "https://t.me/"+ref.Username+"/") + `" data-post-id="` +
		strings.TrimPrefix(ref.URL(), "https://t.me/"+ref.Username+"/") + `">` +
		`<img src="https://cdn4.telesco.pe/file/avatar.jpg">` +
		`<a class="other tgme_widget_message_photo_wrap" href="` + ref.URL() + `" style="width:726px;background-image:url('` + imageURL + `')"></a>` +
		`</div></body></html>`
}

func response(status int, contentType, body string) *http.Response {
	return byteResponse(status, contentType, []byte(body))
}

func byteResponse(status int, contentType string, body []byte) *http.Response {
	header := make(http.Header)
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x * 50), G: uint8(y * 50), B: 100, A: 255})
		}
	}
	var output bytes.Buffer
	if err := jpeg.Encode(&output, img, nil); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
