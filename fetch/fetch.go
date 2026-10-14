// Package fetch is a plain HTTP client that identifies itself honestly.
//
// Requests go out through Go's standard net/http transport and TLS stack,
// with forage's own User-Agent unless the caller sets another. Nothing here
// imitates a browser. HTTP/2 is used when the server offers it, gzip,
// deflate, Brotli and zstd bodies are decoded, cookies are kept in a jar,
// and each request may name its own proxy (http, https or socks5).
//
// Fetcher is the interface the rest of forage depends on. The browser
// package implements it with headless Chrome, so a caller can swap one for
// the other without changing anything else.
package fetch

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"
	"time"
)

// Fetcher fetches one URL. Both *fetch.Client and *browser.Browser implement
// it.
type Fetcher interface {
	Fetch(ctx context.Context, req Request) (*Response, error)
}

// Request describes one fetch. Only URL is required; every other field
// falls back to the fetcher's defaults.
type Request struct {
	URL    string
	Method string // default GET
	Header http.Header
	Body   []byte

	// Profile is the header set sent with the request. Nil uses the
	// fetcher's default profile.
	Profile *Profile
	// Proxy routes this request through an http, https or socks5 proxy.
	// Nil uses the fetcher's default, which is a direct connection unless
	// set.
	Proxy *url.URL
	// Jar holds cookies for this request. Nil uses the fetcher's own jar.
	Jar http.CookieJar
	// Language, such as "de-DE", sets Accept-Language.
	Language string
	// Timezone, such as "Europe/Berlin", is applied by fetchers that run a
	// browser. The HTTP client has no use for it.
	Timezone string
}

// Response is a fetched page. Body is already decoded.
type Response struct {
	URL    string // the final URL, after redirects
	Status int
	Proto  string
	Header http.Header
	Body   []byte
}

// Options configures a Client. The zero value is usable.
type Options struct {
	// Profile is the default profile. The zero value means DefaultProfile.
	Profile Profile
	// Proxy is the default proxy, nil for a direct connection.
	Proxy *url.URL
	// Jar is the default cookie jar. Nil gives the Client a jar of its own.
	Jar http.CookieJar

	Timeout             time.Duration // whole request, default 30s
	DialTimeout         time.Duration // default 10s
	TLSHandshakeTimeout time.Duration // default 10s
	IdleConnTimeout     time.Duration // default 90s
	MaxBodyBytes        int64         // default 10 MiB, applied before and after decoding
	MaxRedirects        int           // default 10; negative disables redirects

	// RootCAs replaces the system roots, for servers with private
	// certificates.
	RootCAs *x509.CertPool
	// InsecureSkipVerify disables certificate verification. Use it only
	// against test servers.
	InsecureSkipVerify bool
}

// Client is a Fetcher over Go's standard HTTP stack. It is safe for
// concurrent use.
type Client struct {
	opts Options

	mu         sync.Mutex
	transports map[string]*http.Transport
}

// ErrUnsupportedScheme is returned for URLs that are not http or https.
var ErrUnsupportedScheme = errors.New("fetch: URL scheme must be http or https")

// ErrUnsupportedProxy is returned for a proxy whose scheme is not http,
// https, socks5 or socks5h.
var ErrUnsupportedProxy = errors.New("fetch: proxy scheme must be http, https, socks5 or socks5h")

// New returns a Client with the given options.
func New(opts Options) *Client {
	if opts.Profile.Name == "" && len(opts.Profile.Headers) == 0 {
		opts.Profile = DefaultProfile
	}
	if opts.Jar == nil {
		opts.Jar, _ = cookiejar.New(nil) // cookiejar.New never fails without options
	}
	opts.Timeout = orDefault(opts.Timeout, 30*time.Second)
	opts.DialTimeout = orDefault(opts.DialTimeout, 10*time.Second)
	opts.TLSHandshakeTimeout = orDefault(opts.TLSHandshakeTimeout, 10*time.Second)
	opts.IdleConnTimeout = orDefault(opts.IdleConnTimeout, 90*time.Second)
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 10 << 20
	}
	if opts.MaxRedirects == 0 {
		opts.MaxRedirects = 10
	}
	return &Client{opts: opts, transports: map[string]*http.Transport{}}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Fetch implements Fetcher.
func (c *Client) Fetch(ctx context.Context, req Request) (*Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedScheme, req.URL)
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	profile := c.opts.Profile
	if req.Profile != nil {
		profile = *req.Profile
	}
	proxyURL := c.opts.Proxy
	if req.Proxy != nil {
		proxyURL = req.Proxy
	}
	if proxyURL != nil {
		switch proxyURL.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedProxy, proxyURL.Redacted())
		}
	}
	jar := c.opts.Jar
	if req.Jar != nil {
		jar = req.Jar
	}

	var body io.Reader
	if req.Body != nil {
		body = bytes.NewReader(req.Body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	for _, h := range profile.Headers {
		hreq.Header.Set(h.Name, h.Value)
	}
	if req.Language != "" {
		hreq.Header.Set("Accept-Language", AcceptLanguage(req.Language))
	}
	for name, values := range req.Header {
		hreq.Header[http.CanonicalHeaderKey(name)] = values
	}

	hc := &http.Client{
		Transport:     c.transportFor(proxyURL),
		Jar:           jar,
		Timeout:       c.opts.Timeout,
		CheckRedirect: c.checkRedirect,
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := readLimited(resp.Body, c.opts.MaxBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch: reading %s: %w", req.URL, err)
	}
	decoded, err := decode(raw, resp.Header.Get("Content-Encoding"), c.opts.MaxBodyBytes)
	if err != nil {
		return nil, err
	}
	return &Response{
		URL:    resp.Request.URL.String(),
		Status: resp.StatusCode,
		Proto:  resp.Proto,
		Header: resp.Header,
		Body:   decoded,
	}, nil
}

func (c *Client) checkRedirect(_ *http.Request, via []*http.Request) error {
	if c.opts.MaxRedirects < 0 {
		return http.ErrUseLastResponse
	}
	if len(via) > c.opts.MaxRedirects {
		return fmt.Errorf("fetch: stopped after %d redirects", c.opts.MaxRedirects)
	}
	return nil
}

// transportFor returns the transport for a proxy (nil for a direct
// connection), creating it on first use so connections are pooled per
// route.
func (c *Client) transportFor(proxyURL *url.URL) *http.Transport {
	key := "direct"
	if proxyURL != nil {
		key = proxyURL.String()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.transports[key]; ok {
		return t
	}
	t := newTransport(transportConfig{
		proxy:               proxyURL,
		dialTimeout:         c.opts.DialTimeout,
		tlsHandshakeTimeout: c.opts.TLSHandshakeTimeout,
		idleConnTimeout:     c.opts.IdleConnTimeout,
		rootCAs:             c.opts.RootCAs,
		insecureSkipVerify:  c.opts.InsecureSkipVerify,
	})
	c.transports[key] = t
	return t
}

// CloseIdleConnections closes every idle connection the Client holds.
func (c *Client) CloseIdleConnections() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.transports {
		t.CloseIdleConnections()
	}
}
