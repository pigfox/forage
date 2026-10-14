package fetch

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// echo writes the protocol, User-Agent and Accept-Language it received.
func echo(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, r.Proto+"|"+r.UserAgent()+"|"+r.Header.Get("Accept-Language")+"|"+r.Header.Get("X-Extra"))
}

func mustFetch(t *testing.T, c *Client, req Request) *Response {
	t.Helper()
	resp, err := c.Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch(%s): %v", req.URL, err)
	}
	return resp
}

func TestFetchHTTP2(t *testing.T) {
	srv := newTLSServer(t, true, http.HandlerFunc(echo))
	resp := mustFetch(t, clientFor(srv, Options{}), Request{URL: srv.URL})
	want := "HTTP/2.0|" + DefaultUserAgent + "|"
	if !strings.HasPrefix(string(resp.Body), want) {
		t.Fatalf("body %q, want prefix %q", resp.Body, want)
	}
	if resp.Proto != "HTTP/2.0" || resp.Status != 200 {
		t.Fatalf("proto %q status %d", resp.Proto, resp.Status)
	}
}

func TestFetchReusesHTTP2Connection(t *testing.T) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(echo))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	c := clientFor(srv, Options{})
	for range 3 {
		mustFetch(t, c, Request{URL: srv.URL})
	}
	if n := conns.Load(); n != 1 {
		t.Fatalf("opened %d connections, want 1", n)
	}
}

func TestFetchHTTP1OverTLS(t *testing.T) {
	srv := newTLSServer(t, false, http.HandlerFunc(echo))
	c := clientFor(srv, Options{})
	for range 2 { // the second request takes the cached-protocol path
		resp := mustFetch(t, c, Request{URL: srv.URL})
		if resp.Proto != "HTTP/1.1" {
			t.Fatalf("proto %q", resp.Proto)
		}
	}
	// A fresh dial on the HTTP/1.1 path, after idle connections are gone.
	c.CloseIdleConnections()
	mustFetch(t, c, Request{URL: srv.URL})
}

func TestFetchPlainHTTPAndHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(echo))
	defer srv.Close()
	profile := Profile{Name: "custom", Headers: []Header{{"User-Agent", "examplebot/1.0"}}}
	c := New(Options{Profile: profile})
	resp := mustFetch(t, c, Request{
		URL:      srv.URL,
		Language: "de-DE",
		Header:   http.Header{"x-extra": {"yes"}},
	})
	want := "HTTP/1.1|examplebot/1.0|de-DE,de;q=0.9|yes"
	if string(resp.Body) != want {
		t.Fatalf("got %q, want %q", resp.Body, want)
	}
}

func TestFetchPostBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+":"+string(b))
	}))
	defer srv.Close()
	resp := mustFetch(t, New(Options{}), Request{URL: srv.URL, Method: http.MethodPost, Body: []byte("a=1")})
	if string(resp.Body) != "POST:a=1" {
		t.Fatalf("got %q", resp.Body)
	}
}

func TestFetchCookieJars(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/set" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc", Path: "/"})
			return
		}
		ck, err := r.Cookie("sid")
		if err != nil {
			_, _ = io.WriteString(w, "none")
			return
		}
		_, _ = io.WriteString(w, ck.Value)
	}))
	defer srv.Close()
	c := New(Options{})
	mustFetch(t, c, Request{URL: srv.URL + "/set"})
	if got := mustFetch(t, c, Request{URL: srv.URL + "/get"}).Body; string(got) != "abc" {
		t.Fatalf("default jar: got %q", got)
	}
	other, _ := cookiejar.New(nil)
	if got := mustFetch(t, c, Request{URL: srv.URL + "/get", Jar: other}).Body; string(got) != "none" {
		t.Fatalf("separate jar leaked a cookie: %q", got)
	}
}

func compress(t *testing.T, coding string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w io.WriteCloser
	switch coding {
	case "gzip":
		w = gzip.NewWriter(&buf)
	case "zlib":
		w = zlib.NewWriter(&buf)
	case "flate":
		w, _ = flate.NewWriter(&buf, flate.DefaultCompression)
	case "br":
		w = brotli.NewWriter(&buf)
	case "zstd":
		w, _ = zstd.NewWriter(&buf)
	}
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}

func TestFetchDecodesBodies(t *testing.T) {
	page := []byte(strings.Repeat("<p>hello</p>", 50))
	cases := []struct {
		header string
		body   []byte
	}{
		{"gzip", compress(t, "gzip", page)},
		{"x-gzip", compress(t, "gzip", page)},
		{"deflate", compress(t, "zlib", page)},
		{"deflate", compress(t, "flate", page)},
		{"br", compress(t, "br", page)},
		{"zstd", compress(t, "zstd", page)},
		{"identity", page},
		{"gzip, br", compress(t, "br", compress(t, "gzip", page))},
	}
	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", tc.header)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			resp := mustFetch(t, New(Options{}), Request{URL: srv.URL})
			if !bytes.Equal(resp.Body, page) {
				t.Fatalf("decoded %d bytes, want %d", len(resp.Body), len(page))
			}
		})
	}
}

func TestDecodeErrors(t *testing.T) {
	if _, err := decode([]byte("x"), "compress", 100); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unsupported coding: %v", err)
	}
	if _, err := decode([]byte("not gzip"), "gzip", 100); err == nil {
		t.Fatal("bad gzip header accepted")
	}
	broken := compress(t, "br", []byte("hello"))
	if _, err := decode(broken[:len(broken)/2], "br", 100); err == nil {
		t.Fatal("truncated brotli accepted")
	}
	big := compress(t, "gzip", bytes.Repeat([]byte("a"), 1000))
	if _, err := decode(big, "gzip", 100); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("decompression bomb: %v", err)
	}

	orig := newZstd
	defer func() { newZstd = orig }()
	newZstd = func(io.Reader) (*zstd.Decoder, error) { return nil, errors.New("boom") }
	if _, err := decode([]byte("x"), "zstd", 100); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("zstd constructor failure: %v", err)
	}
}

func TestFetchBodyLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gz" {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compress(t, "gzip", bytes.Repeat([]byte("a"), 500)))
			return
		}
		_, _ = w.Write(bytes.Repeat([]byte("a"), 500))
	}))
	defer srv.Close()
	c := New(Options{MaxBodyBytes: 100})
	if _, err := c.Fetch(context.Background(), Request{URL: srv.URL}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("raw body over limit: %v", err)
	}
	if _, err := c.Fetch(context.Background(), Request{URL: srv.URL + "/gz"}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("decoded body over limit: %v", err)
	}
}

func TestFetchRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			http.Redirect(w, r, "/b", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "landed")
		}
	}))
	defer srv.Close()

	resp := mustFetch(t, New(Options{}), Request{URL: srv.URL + "/a"})
	if resp.URL != srv.URL+"/b" || string(resp.Body) != "landed" {
		t.Fatalf("followed to %s: %q", resp.URL, resp.Body)
	}
	resp = mustFetch(t, New(Options{MaxRedirects: -1}), Request{URL: srv.URL + "/a"})
	if resp.Status != http.StatusFound {
		t.Fatalf("redirects disabled: status %d", resp.Status)
	}
	if _, err := New(Options{MaxRedirects: 2}).Fetch(context.Background(), Request{URL: srv.URL + "/loop"}); err == nil ||
		!strings.Contains(err.Error(), "stopped after 2 redirects") {
		t.Fatalf("redirect loop: %v", err)
	}
}

func TestFetchThroughHTTPProxy(t *testing.T) {
	target := newTLSServer(t, true, http.HandlerFunc(echo))
	p := newConnectProxy(t)
	c := clientFor(target, Options{Proxy: p.URL()})
	// A deadline on the caller's context bounds the CONNECT exchange too.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Fetch(ctx, Request{URL: target.URL})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Proto != "HTTP/2.0" || p.hits.Load() != 1 {
		t.Fatalf("proto %q, proxy hits %d", resp.Proto, p.hits.Load())
	}

	// A per-request proxy overrides the default; plain http is forwarded.
	plain := httptest.NewServer(http.HandlerFunc(echo))
	defer plain.Close()
	p2 := newConnectProxy(t)
	resp = mustFetch(t, New(Options{}), Request{URL: plain.URL, Proxy: p2.URL()})
	if resp.Header.Get("Via") != "test-proxy" {
		t.Fatalf("plain request did not go through the proxy: %v", resp.Header)
	}
}

func TestFetchProxyCredentials(t *testing.T) {
	target := newTLSServer(t, true, http.HandlerFunc(echo))
	p := newConnectProxy(t)
	p.wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
	u := p.URL()
	u.User = url.UserPassword("user", "secret")
	mustFetch(t, clientFor(target, Options{}), Request{URL: target.URL, Proxy: u})

	u.User = url.UserPassword("user", "wrong")
	_, err := clientFor(target, Options{}).Fetch(context.Background(), Request{URL: target.URL, Proxy: u})
	if err == nil || !strings.Contains(err.Error(), "Proxy Authentication Required") {
		t.Fatalf("wrong credentials: %v", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Fatalf("error leaks the proxy password: %v", err)
	}
}

func TestFetchProxyFailures(t *testing.T) {
	target := newTLSServer(t, true, http.HandlerFunc(echo))
	ctx := context.Background()

	dead := &url.URL{Scheme: "http", Host: closedAddr(t)}
	if _, err := clientFor(target, Options{}).Fetch(ctx, Request{URL: target.URL, Proxy: dead}); err == nil {
		t.Fatal("unreachable proxy accepted")
	}

	// A listener that answers CONNECT with something that is not HTTP.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 512)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("nonsense\r\n\r\n"))
		_ = c.Close()
	}()
	bad := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	if _, err := clientFor(target, Options{}).Fetch(ctx, Request{URL: target.URL, Proxy: bad}); err == nil {
		t.Fatal("malformed CONNECT response accepted")
	}

	ftp := &url.URL{Scheme: "ftp", Host: "127.0.0.1:21"}
	if _, err := clientFor(target, Options{}).Fetch(ctx, Request{URL: target.URL, Proxy: ftp}); err == nil ||
		!strings.Contains(err.Error(), "proxy") {
		t.Fatalf("unsupported proxy scheme: %v", err)
	}
}

func TestFetchThroughSOCKS5(t *testing.T) {
	target := newTLSServer(t, true, http.HandlerFunc(echo))
	s := newSOCKS5Server(t)
	resp := mustFetch(t, clientFor(target, Options{}), Request{URL: target.URL, Proxy: s.URL()})
	if resp.Proto != "HTTP/2.0" || s.hits.Load() != 1 {
		t.Fatalf("proto %q, socks hits %d", resp.Proto, s.hits.Load())
	}
	dead := &url.URL{Scheme: "socks5", Host: closedAddr(t)}
	if _, err := clientFor(target, Options{}).Fetch(context.Background(), Request{URL: target.URL, Proxy: dead}); err == nil {
		t.Fatal("unreachable socks proxy accepted")
	}
}

// closedAddr returns an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestFetchRequestErrors(t *testing.T) {
	c := New(Options{Timeout: 2 * time.Second})
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{"unparseable", Request{URL: "http://[::1"}, "missing ']'"},
		{"scheme", Request{URL: "ftp://example.com/"}, "scheme must be http or https"},
		{"method", Request{URL: "http://example.com/", Method: "BAD METHOD"}, "invalid method"},
		{"refused", Request{URL: "http://" + closedAddr(t) + "/"}, "refused"},
		{"tls refused", Request{URL: "https://" + closedAddr(t) + "/"}, "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Fetch(ctx, tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestFetchUntrustedCertificate(t *testing.T) {
	srv := newTLSServer(t, true, http.HandlerFunc(echo))
	_, err := New(Options{}).Fetch(context.Background(), Request{URL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("untrusted certificate: %v", err)
	}
	if _, err := New(Options{InsecureSkipVerify: true}).Fetch(context.Background(), Request{URL: srv.URL}); err != nil {
		t.Fatalf("InsecureSkipVerify: %v", err)
	}
}

func TestFetchTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	_, err := New(Options{Timeout: 200 * time.Millisecond}).Fetch(context.Background(), Request{URL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "reading") {
		t.Fatalf("body read timeout: %v", err)
	}
}

func TestCloseIdleConnections(t *testing.T) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(echo))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	c := clientFor(srv, Options{})
	mustFetch(t, c, Request{URL: srv.URL})
	c.CloseIdleConnections()
	mustFetch(t, c, Request{URL: srv.URL})
	if n := conns.Load(); n != 2 {
		t.Fatalf("opened %d connections, want a fresh one after CloseIdleConnections", n)
	}
}

func TestAcceptLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"en":              "en",
		" fr-FR ":         "fr-FR,fr;q=0.9",
		"de-DE,de;q=0.8":  "de-DE,de;q=0.8",
		"pt-BR":           "pt-BR,pt;q=0.9",
		"zh-Hant-TW":      "zh-Hant-TW,zh;q=0.9",
		"en-US,en;q=0.5 ": "en-US,en;q=0.5",
	} {
		if got := AcceptLanguage(in); got != want {
			t.Errorf("AcceptLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultProfileIsHonest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name := range r.Header {
			if strings.HasPrefix(strings.ToLower(name), "sec-") {
				t.Errorf("browser-only header %s sent", name)
			}
		}
		_, _ = io.WriteString(w, r.UserAgent())
	}))
	defer srv.Close()
	if got := string(mustFetch(t, New(Options{}), Request{URL: srv.URL}).Body); got != DefaultUserAgent {
		t.Fatalf("default User-Agent %q, want %q", got, DefaultUserAgent)
	}
	if DefaultUserAgent != "forage/0.2 (+https://github.com/pigfox/forage)" {
		t.Fatalf("DefaultUserAgent changed: %q", DefaultUserAgent)
	}
	for _, h := range DefaultProfile.Headers {
		if strings.Contains(h.Value, "Mozilla") || strings.Contains(h.Value, "Chrome") {
			t.Fatalf("default profile imitates a browser: %s: %s", h.Name, h.Value)
		}
	}
	if (Profile{}).UserAgent() != "" {
		t.Fatal("empty profile has a User-Agent")
	}
}

func TestUserAgentOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(echo))
	defer srv.Close()
	const mine = "examplebot/1.0 (+mailto:ops@example.com)"
	custom := DefaultProfile.WithUserAgent(mine)
	if custom.UserAgent() != mine || DefaultProfile.UserAgent() != DefaultUserAgent {
		t.Fatalf("WithUserAgent: %q, default now %q", custom.UserAgent(), DefaultProfile.UserAgent())
	}
	if len(custom.Headers) != len(DefaultProfile.Headers) {
		t.Fatalf("WithUserAgent duplicated the header: %v", custom.Headers)
	}
	if got := string(mustFetch(t, New(Options{Profile: custom}), Request{URL: srv.URL}).Body); !strings.HasPrefix(got, "HTTP/1.1|"+mine+"|") {
		t.Fatalf("client default profile: %q", got)
	}
	if got := string(mustFetch(t, New(Options{}), Request{URL: srv.URL, Profile: &custom}).Body); !strings.HasPrefix(got, "HTTP/1.1|"+mine+"|") {
		t.Fatalf("per-request profile: %q", got)
	}
	got := string(mustFetch(t, New(Options{}), Request{URL: srv.URL, Header: http.Header{"User-Agent": {mine}}}).Body)
	if !strings.HasPrefix(got, "HTTP/1.1|"+mine+"|") {
		t.Fatalf("per-request header: %q", got)
	}
	if p := (Profile{}).WithUserAgent(mine); len(p.Headers) != 1 || p.UserAgent() != mine {
		t.Fatalf("WithUserAgent on an empty profile: %+v", p)
	}
}
