// Package netx centralizes direct and proxy-aware network configuration for
// both net/http and gotd's raw MTProto TCP connections.
package netx

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultDialTimeout           = 10 * time.Second
	defaultKeepAlive             = 30 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	defaultIdleConnTimeout       = 90 * time.Second
)

// DialFunc is an alias with the exact signature expected by
// github.com/gotd/td/telegram/dcs.PlainOptions.Dial.
type DialFunc = func(context.Context, string, string) (net.Conn, error)

// Config controls HTTP and raw TCP networking. ProxyURL may use http, https,
// socks5, or socks5h and may contain URL-encoded basic-auth credentials.
type Config struct {
	ProxyURL              string
	DialTimeout           time.Duration
	KeepAlive             time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	IdleConnTimeout       time.Duration
	RequestTimeout        time.Duration
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	ProxyTLSConfig        *tls.Config
}

// ParseProxyURL validates and canonicalizes a proxy URL. An empty value means
// direct networking and returns (nil, nil).
func ParseProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid proxy URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	defaultPort := ""
	switch u.Scheme {
	case "http":
		defaultPort = "80"
	case "https":
		defaultPort = "443"
	case "socks5", "socks5h":
		defaultPort = "1080"
	default:
		return nil, errors.New("proxy URL scheme must be http, https, socks5, or socks5h")
	}
	if u.Hostname() == "" {
		return nil, errors.New("proxy URL has no host")
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("proxy URL must not contain a path, query, or fragment")
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	} else {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("proxy URL has an invalid port")
		}
	}
	u.Host = net.JoinHostPort(u.Hostname(), port)
	u.Path = ""
	return u, nil
}

// NewHTTPTransport creates a proxy-aware transport with bounded connection,
// TLS, response-header, and idle timeouts.
func NewHTTPTransport(config Config) (*http.Transport, error) {
	proxyURL, err := ParseProxyURL(config.ProxyURL)
	if err != nil {
		return nil, err
	}
	if err := validateDurations(config); err != nil {
		return nil, err
	}
	setDefaults(&config)

	dialer := &net.Dialer{
		Timeout:   config.DialTimeout,
		KeepAlive: config.KeepAlive,
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	transport.TLSHandshakeTimeout = config.TLSHandshakeTimeout
	transport.ResponseHeaderTimeout = config.ResponseHeaderTimeout
	transport.IdleConnTimeout = config.IdleConnTimeout
	transport.MaxIdleConns = config.MaxIdleConns
	transport.MaxIdleConnsPerHost = config.MaxIdleConnsPerHost
	if proxyURL == nil {
		transport.Proxy = nil
	} else {
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return transport, nil
}

// NewHTTPClient creates an HTTP client backed by NewHTTPTransport.
func NewHTTPClient(config Config) (*http.Client, error) {
	transport, err := NewHTTPTransport(config)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: transport, Timeout: config.RequestTimeout}, nil
}

// CheckProxy verifies that the configured proxy's TCP endpoint is reachable.
// It does not send application traffic or authenticate. An empty proxy is
// considered healthy.
func CheckProxy(ctx context.Context, rawProxyURL string) error {
	return CheckProxyWithConfig(ctx, Config{ProxyURL: rawProxyURL})
}

// CheckProxyWithConfig is CheckProxy with a configurable dial timeout.
func CheckProxyWithConfig(ctx context.Context, config Config) error {
	proxyURL, err := ParseProxyURL(config.ProxyURL)
	if err != nil {
		return err
	}
	if proxyURL == nil {
		return nil
	}
	if config.DialTimeout < 0 {
		return errors.New("dial timeout cannot be negative")
	}
	if config.DialTimeout == 0 {
		config.DialTimeout = defaultDialTimeout
	}
	dialer := net.Dialer{Timeout: config.DialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return safeProxyError("proxy TCP check", proxyURL, err)
	}
	return conn.Close()
}

// ProxyReachable is an alias for CheckProxy.
func ProxyReachable(ctx context.Context, rawProxyURL string) error {
	return CheckProxy(ctx, rawProxyURL)
}

// NewDialFunc builds a context-aware raw TCP dial function for gotd. HTTP(S)
// proxies use CONNECT with optional Basic authentication; SOCKS proxies use
// SOCKS5 username/password authentication.
func NewDialFunc(config Config) (DialFunc, error) {
	proxyURL, err := ParseProxyURL(config.ProxyURL)
	if err != nil {
		return nil, err
	}
	if err := validateDurations(config); err != nil {
		return nil, err
	}
	setDefaults(&config)
	direct := &net.Dialer{Timeout: config.DialTimeout, KeepAlive: config.KeepAlive}
	if proxyURL == nil {
		return direct.DialContext, nil
	}

	switch proxyURL.Scheme {
	case "socks5", "socks5h":
		connector := &socksConnector{proxyURL: proxyURL, direct: direct}
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			bounded, cancel := boundedContext(ctx, config.DialTimeout)
			defer cancel()
			conn, err := connector.DialContext(bounded, network, address)
			if err != nil {
				return nil, safeProxyError("SOCKS5 CONNECT", proxyURL, err)
			}
			return conn, nil
		}, nil
	case "http", "https":
		connector := &httpConnector{
			proxyURL:  proxyURL,
			direct:    direct,
			tlsConfig: config.ProxyTLSConfig,
		}
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			bounded, cancel := boundedContext(ctx, config.DialTimeout)
			defer cancel()
			return connector.DialContext(bounded, network, address)
		}, nil
	default:
		panic("validated proxy scheme became unsupported")
	}
}

// DialContext is a convenience wrapper around NewDialFunc.
func DialContext(rawProxyURL string, timeout time.Duration) (DialFunc, error) {
	return NewDialFunc(Config{ProxyURL: rawProxyURL, DialTimeout: timeout})
}

type httpConnector struct {
	proxyURL  *url.URL
	direct    *net.Dialer
	tlsConfig *tls.Config
}

type socksConnector struct {
	proxyURL *url.URL
	direct   *net.Dialer
}

func (d *socksConnector) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("SOCKS5 does not support network %q", network)
	}
	targetHost, targetPort, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("SOCKS5 target must be host:port")
	}
	port, err := strconv.Atoi(targetPort)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("SOCKS5 target has an invalid port")
	}

	conn, err := d.direct.DialContext(ctx, "tcp", d.proxyURL.Host)
	if err != nil {
		return nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = conn.Close()
		}
	}()
	stopCancellation := watchContext(ctx, conn)
	defer stopCancellation()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	methods := []byte{0x05, 0x01, 0x00}
	if d.proxyURL.User != nil {
		methods = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if err := writeAll(conn, methods); err != nil {
		return nil, err
	}
	selection := make([]byte, 2)
	if _, err := io.ReadFull(conn, selection); err != nil {
		return nil, err
	}
	if selection[0] != 0x05 {
		return nil, errors.New("SOCKS5 proxy returned an invalid version")
	}
	switch selection[1] {
	case 0x00:
		// No authentication selected.
	case 0x02:
		if d.proxyURL.User == nil {
			return nil, errors.New("SOCKS5 proxy requested unavailable authentication")
		}
		username := d.proxyURL.User.Username()
		password, _ := d.proxyURL.User.Password()
		if len(username) > 255 || len(password) > 255 {
			return nil, errors.New("SOCKS5 username or password is too long")
		}
		auth := make([]byte, 0, len(username)+len(password)+3)
		auth = append(auth, 0x01, byte(len(username)))
		auth = append(auth, username...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if err := writeAll(conn, auth); err != nil {
			return nil, err
		}
		authResponse := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResponse); err != nil {
			return nil, err
		}
		if authResponse[0] != 0x01 || authResponse[1] != 0x00 {
			return nil, errors.New("SOCKS5 authentication failed")
		}
	case 0xff:
		return nil, errors.New("SOCKS5 proxy rejected all authentication methods")
	default:
		return nil, errors.New("SOCKS5 proxy selected an unsupported authentication method")
	}

	request := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(targetHost); ip != nil {
		if ipv4 := ip.To4(); ipv4 != nil {
			request = append(request, 0x01)
			request = append(request, ipv4...)
		} else {
			request = append(request, 0x04)
			request = append(request, ip.To16()...)
		}
	} else {
		if len(targetHost) == 0 || len(targetHost) > 255 {
			return nil, errors.New("SOCKS5 target hostname has an invalid length")
		}
		request = append(request, 0x03, byte(len(targetHost)))
		request = append(request, targetHost...)
	}
	request = append(request, byte(port>>8), byte(port))
	if err := writeAll(conn, request); err != nil {
		return nil, err
	}

	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return nil, err
	}
	if header[0] != 0x05 || header[2] != 0x00 {
		return nil, errors.New("SOCKS5 proxy returned an invalid response")
	}
	if header[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5 proxy rejected CONNECT with code %d", header[1])
	}
	addressLength := 0
	switch header[3] {
	case 0x01:
		addressLength = net.IPv4len
	case 0x04:
		addressLength = net.IPv6len
	case 0x03:
		length := []byte{0}
		if _, err := io.ReadFull(conn, length); err != nil {
			return nil, err
		}
		addressLength = int(length[0])
	default:
		return nil, errors.New("SOCKS5 proxy returned an invalid address type")
	}
	// Discard the proxy's bound address and port.
	bound := make([]byte, addressLength+2)
	if _, err := io.ReadFull(conn, bound); err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	succeeded = true
	return conn, nil
}

func (d *httpConnector) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("HTTP CONNECT does not support network %q", network)
	}
	conn, err := d.direct.DialContext(ctx, "tcp", d.proxyURL.Host)
	if err != nil {
		return nil, safeProxyError("dial HTTP proxy", d.proxyURL, err)
	}
	rawConn := conn
	succeeded := false
	defer func() {
		if !succeeded {
			_ = rawConn.Close()
		}
	}()

	stopCancellation := watchContext(ctx, rawConn)
	defer stopCancellation()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if d.proxyURL.Scheme == "https" {
		config := &tls.Config{MinVersion: tls.VersionTLS12}
		if d.tlsConfig != nil {
			config = d.tlsConfig.Clone()
		}
		if config.ServerName == "" {
			config.ServerName = d.proxyURL.Hostname()
		}
		tlsConn := tls.Client(conn, config)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, safeProxyError("TLS handshake with HTTPS proxy", d.proxyURL, err)
		}
		conn = tlsConn
	}

	headers := make(http.Header)
	headers.Set("User-Agent", "TeleBOYANkeeper/1")
	if d.proxyURL.User != nil {
		password, _ := d.proxyURL.User.Password()
		credentials := d.proxyURL.User.Username() + ":" + password
		headers.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
	}
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: headers,
	}
	if err := request.Write(conn); err != nil {
		return nil, safeProxyError("write HTTP CONNECT", d.proxyURL, err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return nil, safeProxyError("read HTTP CONNECT", d.proxyURL, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		return nil, fmt.Errorf("HTTP CONNECT proxy returned status %d", response.StatusCode)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, safeProxyError("clear HTTP CONNECT deadline", d.proxyURL, err)
	}
	succeeded = true
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func boundedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func watchContext(ctx context.Context, conn net.Conn) func() {
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopped:
		}
	}()
	return func() { close(stopped) }
}

func writeAll(writer io.Writer, contents []byte) error {
	for len(contents) > 0 {
		written, err := writer.Write(contents)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		contents = contents[written:]
	}
	return nil
}

func validateDurations(config Config) error {
	if config.DialTimeout < 0 || config.KeepAlive < 0 || config.TLSHandshakeTimeout < 0 ||
		config.ResponseHeaderTimeout < 0 || config.IdleConnTimeout < 0 || config.RequestTimeout < 0 {
		return errors.New("network timeouts cannot be negative")
	}
	if config.MaxIdleConns < 0 || config.MaxIdleConnsPerHost < 0 {
		return errors.New("idle connection limits cannot be negative")
	}
	return nil
}

func setDefaults(config *Config) {
	if config.DialTimeout == 0 {
		config.DialTimeout = defaultDialTimeout
	}
	if config.KeepAlive == 0 {
		config.KeepAlive = defaultKeepAlive
	}
	if config.TLSHandshakeTimeout == 0 {
		config.TLSHandshakeTimeout = defaultTLSHandshakeTimeout
	}
	if config.ResponseHeaderTimeout == 0 {
		config.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	}
	if config.IdleConnTimeout == 0 {
		config.IdleConnTimeout = defaultIdleConnTimeout
	}
	if config.MaxIdleConns == 0 {
		config.MaxIdleConns = 32
	}
	if config.MaxIdleConnsPerHost == 0 {
		config.MaxIdleConnsPerHost = 8
	}
}

func safeProxyError(operation string, proxyURL *url.URL, err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if proxyURL != nil && proxyURL.User != nil {
		password, hasPassword := proxyURL.User.Password()
		if hasPassword && password != "" {
			message = strings.ReplaceAll(message, password, "[REDACTED]")
		}
		message = strings.ReplaceAll(message, proxyURL.User.String(), "[REDACTED]")
	}
	return errors.New(operation + " via proxy " + proxyURL.Host + ": " + message)
}
