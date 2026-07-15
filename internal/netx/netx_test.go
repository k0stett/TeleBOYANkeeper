package netx

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseProxyURLSchemesAndDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw      string
		wantHost string
	}{
		{"http://proxy.example", "proxy.example:80"},
		{"https://proxy.example", "proxy.example:443"},
		{"socks5://proxy.example", "proxy.example:1080"},
		{"socks5h://user:p%40ss@[2001:db8::1]:9999", "[2001:db8::1]:9999"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.raw, func(t *testing.T) {
			t.Parallel()
			parsed, err := ParseProxyURL(test.raw)
			if err != nil {
				t.Fatalf("ParseProxyURL: %v", err)
			}
			if parsed.Host != test.wantHost {
				t.Fatalf("host = %q, want %q", parsed.Host, test.wantHost)
			}
		})
	}

	for _, invalid := range []string{
		"ftp://proxy.example:21",
		"http://",
		"http://proxy.example/path",
		"socks5://proxy.example:70000",
	} {
		if _, err := ParseProxyURL(invalid); err == nil {
			t.Errorf("ParseProxyURL(%q) unexpectedly succeeded", invalid)
		}
	}
}

func TestHTTPClientUsesProxyAndBasicAuth(t *testing.T) {
	t.Parallel()

	requests := make(chan *http.Request, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(context.Background())
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("alice", "s3cret")
	client, err := NewHTTPClient(Config{
		ProxyURL:       proxyURL.String(),
		RequestTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	response, err := client.Get("http://upstream.invalid/health?q=1")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	_ = response.Body.Close()

	select {
	case request := <-requests:
		if request.URL.Host != "upstream.invalid" || request.URL.Path != "/health" {
			t.Errorf("proxy request URL = %s", request.URL)
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
		if got := request.Header.Get("Proxy-Authorization"); got != wantAuth {
			t.Errorf("Proxy-Authorization = %q, want %q", got, wantAuth)
		}
	case <-time.After(time.Second):
		t.Fatal("proxy did not receive request")
	}
}

func TestHTTPConnectDialFuncWithBasicAuth(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverError := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverError <- err
			return
		}
		defer conn.Close()
		request, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			serverError <- err
			return
		}
		if request.Method != http.MethodConnect || request.Host != "149.154.167.50:443" {
			serverError <- fmt.Errorf("unexpected CONNECT request: %s %s", request.Method, request.Host)
			return
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:p@ss"))
		if request.Header.Get("Proxy-Authorization") != wantAuth {
			serverError <- fmt.Errorf("unexpected proxy authorization")
			return
		}
		_, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\nHELLO")
		serverError <- err
	}()

	dial, err := NewDialFunc(Config{
		ProxyURL:    "http://bob:p%40ss@" + listener.Addr().String(),
		DialTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDialFunc: %v", err)
	}
	conn, err := dial(context.Background(), "tcp", "149.154.167.50:443")
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()
	buffer := make([]byte, len("HELLO"))
	if _, err := io.ReadFull(conn, buffer); err != nil {
		t.Fatalf("read tunneled bytes: %v", err)
	}
	if string(buffer) != "HELLO" {
		t.Fatalf("tunneled bytes = %q", buffer)
	}
	if err := <-serverError; err != nil {
		t.Fatalf("proxy server: %v", err)
	}
}

func TestHTTPSConnectDialFunc(t *testing.T) {
	t.Parallel()

	requestSeen := make(chan struct{}, 1)
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("method = %s, want CONNECT", r.Method)
		}
		if username, password, ok := r.BasicAuth(); ok || username != "" || password != "" {
			// Proxy credentials intentionally use Proxy-Authorization, not Authorization.
			t.Errorf("credentials unexpectedly exposed as origin Authorization")
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("tls-user:tls-pass"))
		if r.Header.Get("Proxy-Authorization") != want {
			t.Errorf("Proxy-Authorization = %q, want %q", r.Header.Get("Proxy-Authorization"), want)
		}
		requestSeen <- struct{}{}
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer proxy.Close()

	proxyURL := strings.Replace(proxy.URL, "https://", "https://tls-user:tls-pass@", 1)
	tlsConfig := proxy.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	dial, err := NewDialFunc(Config{
		ProxyURL:       proxyURL,
		DialTimeout:    2 * time.Second,
		ProxyTLSConfig: tlsConfig,
	})
	if err != nil {
		t.Fatalf("NewDialFunc: %v", err)
	}
	conn, err := dial(context.Background(), "tcp", "149.154.167.51:443")
	if err != nil {
		t.Fatalf("HTTPS CONNECT: %v", err)
	}
	_ = conn.Close()
	select {
	case <-requestSeen:
	case <-time.After(time.Second):
		t.Fatal("HTTPS proxy did not receive CONNECT")
	}
}

func TestSOCKS5DialFuncWithBasicAuth(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverError := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverError <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		greeting := make([]byte, 4)
		if _, err := io.ReadFull(reader, greeting); err != nil {
			serverError <- err
			return
		}
		if string(greeting) != string([]byte{5, 2, 0, 2}) {
			serverError <- fmt.Errorf("greeting = %v", greeting)
			return
		}
		_, _ = conn.Write([]byte{5, 2})
		authHeader := make([]byte, 2)
		if _, err := io.ReadFull(reader, authHeader); err != nil {
			serverError <- err
			return
		}
		username := make([]byte, int(authHeader[1]))
		_, _ = io.ReadFull(reader, username)
		passwordLength, _ := reader.ReadByte()
		password := make([]byte, int(passwordLength))
		_, _ = io.ReadFull(reader, password)
		if authHeader[0] != 1 || string(username) != "user" || string(password) != "password" {
			serverError <- fmt.Errorf("unexpected SOCKS credentials")
			return
		}
		_, _ = conn.Write([]byte{1, 0})

		requestHeader := make([]byte, 5)
		if _, err := io.ReadFull(reader, requestHeader); err != nil {
			serverError <- err
			return
		}
		if string(requestHeader[:4]) != string([]byte{5, 1, 0, 3}) {
			serverError <- fmt.Errorf("request header = %v", requestHeader)
			return
		}
		host := make([]byte, int(requestHeader[4]))
		_, _ = io.ReadFull(reader, host)
		port := make([]byte, 2)
		_, _ = io.ReadFull(reader, port)
		if string(host) != "telegram.example" || port[0] != 1 || port[1] != 187 {
			serverError <- fmt.Errorf("target = %s port bytes %v", host, port)
			return
		}
		_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
		_, err = conn.Write([]byte("OK"))
		serverError <- err
	}()

	dial, err := NewDialFunc(Config{
		ProxyURL:    "socks5h://user:password@" + listener.Addr().String(),
		DialTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDialFunc: %v", err)
	}
	conn, err := dial(context.Background(), "tcp", "telegram.example:443")
	if err != nil {
		t.Fatalf("SOCKS5 dial: %v", err)
	}
	defer conn.Close()
	response := make([]byte, 2)
	if _, err := io.ReadFull(conn, response); err != nil {
		t.Fatalf("read tunneled data: %v", err)
	}
	if string(response) != "OK" {
		t.Fatalf("tunneled data = %q", response)
	}
	if err := <-serverError; err != nil {
		t.Fatalf("SOCKS server: %v", err)
	}
}

func TestCheckProxyTCPReachability(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
			accepted <- struct{}{}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := CheckProxy(ctx, "http://"+listener.Addr().String()); err != nil {
		t.Fatalf("CheckProxy: %v", err)
	}
	select {
	case <-accepted:
	case <-ctx.Done():
		t.Fatal("proxy did not accept TCP healthcheck")
	}
	if err := CheckProxy(ctx, ""); err != nil {
		t.Fatalf("empty proxy healthcheck: %v", err)
	}
}

func TestProxyPasswordRedactedFromDialError(t *testing.T) {
	t.Parallel()

	dial, err := NewDialFunc(Config{
		ProxyURL:    "http://user:very-secret@127.0.0.1:1",
		DialTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = dial(context.Background(), "tcp", "telegram.example:443")
	if err == nil {
		t.Fatal("expected dial error")
	}
	if strings.Contains(err.Error(), "very-secret") {
		t.Fatalf("error exposes proxy password: %v", err)
	}
}

func TestHTTPSTLSConfigIsCloned(t *testing.T) {
	// A small regression check for callers reusing a TLS config concurrently:
	// NewDialFunc must not mutate ServerName on the supplied config.
	t.Parallel()
	config := &tls.Config{MinVersion: tls.VersionTLS13}
	_, err := NewDialFunc(Config{ProxyURL: "https://proxy.example", ProxyTLSConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	if config.ServerName != "" {
		t.Fatalf("input TLS config mutated: ServerName %q", config.ServerName)
	}
}
