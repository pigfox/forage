package browser

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"

	"github.com/pigfox/forage/fetch"
)

// newBrowser starts Chrome for one test. The browser tests skip under
// -short and when no Chrome is installed, but they stay in the suite.
func newBrowser(t *testing.T, opts Options) *Browser {
	t.Helper()
	if testing.Short() {
		t.Skip("browser tests need Chrome; skipped under -short")
	}
	if _, err := FindChrome(); err != nil {
		t.Skip("no Chrome or Chromium installed")
	}
	b, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// app serves a page whose content only exists after its script runs, plus
// a few helper routes.
func app(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-App", "yes")
		_, _ = io.WriteString(w, `<html><body><div id="root"></div><script>
setTimeout(function () {
  var d = document.createElement('p');
  d.id = 'late';
  d.textContent = 'rendered by script';
  document.getElementById('root').appendChild(d);
}, 50);
document.getElementById('root').textContent = 'built in the browser';
</script></body></html>`)
	})
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<html><body><pre id="out"></pre><script>
document.getElementById('out').textContent = [
  navigator.userAgent, navigator.language,
  Intl.DateTimeFormat().resolvedOptions().timeZone, navigator.webdriver].join('|');
</script><p id="hdr">`+r.Header.Get("X-Extra")+`|`+r.Header.Get("Accept-Language")+`</p></body></html>`)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<p>nope</p>")
	})
	mux.HandleFunc("/hop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/missing", http.StatusFound)
	})
	mux.HandleFunc("/cookies", func(w http.ResponseWriter, r *http.Request) {
		got := "none"
		if c, err := r.Cookie("sid"); err == nil {
			got = c.Value
		}
		http.SetCookie(w, &http.Cookie{Name: "fresh", Value: "1", Path: "/", Expires: time.Now().Add(time.Hour)})
		_, _ = io.WriteString(w, "<p id='c'>"+got+"</p>")
	})
	mux.HandleFunc("/hang", func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchRendersJavaScript(t *testing.T) {
	b := newBrowser(t, Options{WaitSelector: "#late", Settle: 10 * time.Millisecond})
	srv := app(t)
	resp, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), "built in the browser") || !strings.Contains(string(resp.Body), "rendered by script") {
		t.Fatalf("script output missing from %s", resp.Body)
	}
	if resp.Status != 200 || resp.Header.Get("X-App") != "yes" || resp.URL != srv.URL+"/" || resp.Proto == "" {
		t.Fatalf("response %d %q %q %v", resp.Status, resp.URL, resp.Proto, resp.Header)
	}
}

func TestFetchReportsStatusAfterRedirect(t *testing.T) {
	b := newBrowser(t, Options{})
	srv := app(t)
	resp, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL + "/hop", Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 404 || resp.URL != srv.URL+"/missing" {
		t.Fatalf("got %d at %s", resp.Status, resp.URL)
	}
}

func TestFetchAppliesIdentity(t *testing.T) {
	b := newBrowser(t, Options{})
	srv := app(t)
	resp, err := b.Fetch(context.Background(), fetch.Request{
		URL:      srv.URL + "/whoami",
		Language: "de-DE",
		Timezone: "Asia/Tokyo",
		Header:   http.Header{"X-Extra": {"hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// forage's own User-Agent, and navigator.webdriver stays true: the
	// browser does not hide that it is automated.
	body := string(resp.Body)
	for _, want := range []string{fetch.DefaultUserAgent + "|de-DE|Asia/Tokyo|true", "hello|de-DE,de;q=0.9"} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q missing from %s", want, body)
		}
	}

	// A profile's User-Agent replaces the default.
	profile := fetch.DefaultProfile.WithUserAgent("examplebot/1.0")
	resp, err = b.Fetch(context.Background(), fetch.Request{URL: srv.URL + "/whoami", Profile: &profile})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), ">examplebot/1.0|") {
		t.Fatalf("profile User-Agent not sent: %s", resp.Body)
	}
}

func TestFetchUsesAndUpdatesTheJar(t *testing.T) {
	b := newBrowser(t, Options{})
	srv := app(t)
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(srv.URL + "/cookies")
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "abc"}})

	resp, err := b.Fetch(context.Background(), fetch.Request{URL: u.String(), Jar: jar})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), ">abc<") {
		t.Fatalf("jar cookie not sent: %s", resp.Body)
	}
	found := false
	for _, c := range jar.Cookies(u) {
		if c.Name == "fresh" {
			found = true
		}
	}
	if !found {
		t.Fatalf("cookie set by the page did not reach the jar: %v", jar.Cookies(u))
	}

	// An empty jar is fine, and a fresh context carries no cookies over.
	empty, _ := cookiejar.New(nil)
	resp, err = b.Fetch(context.Background(), fetch.Request{URL: u.String(), Jar: empty})
	if err != nil || !strings.Contains(string(resp.Body), ">none<") {
		t.Fatalf("cookies leaked between requests: %s %v", resp.Body, err)
	}
}

// proxy is a forwarding HTTP proxy that can demand Basic credentials.
type proxy struct {
	*httptest.Server
	hits     atomic.Int64
	wantAuth string
}

func newProxy(t *testing.T, user, pass string) *proxy {
	t.Helper()
	p := &proxy{}
	if user != "" {
		p.wantAuth = "Basic " + basic(user, pass)
	}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.wantAuth != "" && r.Header.Get("Proxy-Authorization") != p.wantAuth {
			w.Header().Set("Proxy-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		p.hits.Add(1)
		out, _ := http.NewRequest(r.Method, r.URL.String(), nil)
		out.Header = r.Header.Clone()
		out.Header.Del("Proxy-Authorization")
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.Header().Set("Via", "test-proxy")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(p.Close)
	return p
}

func basic(user, pass string) string {
	r, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	r.SetBasicAuth(user, pass)
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")
}

func TestFetchThroughProxy(t *testing.T) {
	b := newBrowser(t, Options{})
	srv := app(t)

	open := newProxy(t, "", "")
	pu, _ := url.Parse(open.URL)
	resp, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL + "/missing", Proxy: pu})
	if err != nil {
		t.Fatal(err)
	}
	if open.hits.Load() == 0 || resp.Header.Get("Via") != "test-proxy" {
		t.Fatalf("request bypassed the proxy: hits %d, headers %v", open.hits.Load(), resp.Header)
	}

	locked := newProxy(t, "scraper", "s3cret")
	lu, _ := url.Parse(locked.URL)
	lu.User = url.UserPassword("scraper", "s3cret")
	resp, err = b.Fetch(context.Background(), fetch.Request{URL: srv.URL + "/missing", Proxy: lu})
	if err != nil {
		t.Fatal(err)
	}
	if locked.hits.Load() == 0 || resp.Status != 404 {
		t.Fatalf("authenticated proxy: hits %d, status %d", locked.hits.Load(), resp.Status)
	}
}

func TestFetchHTTPSWithIgnoredCertErrors(t *testing.T) {
	b := newBrowser(t, Options{IgnoreCertErrors: true, NoSandbox: true})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<p>secure</p>")
	}))
	defer srv.Close()
	resp, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL})
	if err != nil || !strings.Contains(string(resp.Body), "secure") {
		t.Fatalf("got %v", err)
	}
}

func TestFetchErrors(t *testing.T) {
	b := newBrowser(t, Options{Timeout: 3 * time.Second})
	srv := app(t)
	ctx := context.Background()

	for _, req := range []fetch.Request{
		{URL: "http://[::1"},
		{URL: "ftp://example.com/"},
		{URL: srv.URL, Method: http.MethodPost},
		{URL: srv.URL, Body: []byte("x")},
	} {
		if _, err := b.Fetch(ctx, req); err == nil {
			t.Errorf("%+v accepted", req)
		}
	}
	if _, err := b.Fetch(ctx, fetch.Request{URL: "ftp://x/"}); !errors.Is(err, ErrUnsupportedRequest) {
		t.Errorf("ftp: %v", err)
	}

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	if _, err := b.Fetch(ctx, fetch.Request{URL: "http://" + addr + "/"}); err == nil || !strings.Contains(err.Error(), "ERR_CONNECTION_REFUSED") {
		t.Errorf("refused: %v", err)
	}
	if _, err := b.Fetch(ctx, fetch.Request{URL: srv.URL, Timezone: "Mars/Olympus_Mons"}); err == nil {
		t.Error("invalid timezone accepted")
	}
	if _, err := b.Fetch(ctx, fetch.Request{URL: srv.URL + "/hang"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hanging page: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	if _, err := b.Fetch(cctx, fetch.Request{URL: srv.URL + "/hang"}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled request: %v", err)
	}
}

func TestWaitSelectorThatNeverAppears(t *testing.T) {
	b := newBrowser(t, Options{WaitSelector: "#never", Timeout: time.Second})
	srv := app(t)
	if _, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestCloseIsIdempotentAndStopsFetch(t *testing.T) {
	b := newBrowser(t, Options{})
	srv := app(t)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Fetch(context.Background(), fetch.Request{URL: srv.URL}); err == nil {
		t.Fatal("fetch after Close succeeded")
	}
}

func TestFindChrome(t *testing.T) {
	orig := lookPath
	defer func() { lookPath = orig }()

	lookPath = func(name string) (string, error) {
		if name == "chromium" {
			return "/opt/chromium", nil
		}
		return "", exec.ErrNotFound
	}
	if p, err := FindChrome(); err != nil || p != "/opt/chromium" {
		t.Fatalf("got %q %v", p, err)
	}

	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if _, err := FindChrome(); !errors.Is(err, ErrNoChrome) {
		t.Fatalf("got %v", err)
	}
	if _, err := New(Options{}); !errors.Is(err, ErrNoChrome) {
		t.Fatalf("New without Chrome: %v", err)
	}
}

func TestNewWithBrokenBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a process; skipped under -short")
	}
	if _, err := New(Options{ExecPath: "/bin/false"}); err == nil || !strings.Contains(err.Error(), "/bin/false") {
		t.Fatalf("got %v", err)
	}
}

func TestToHeaderAndCookies(t *testing.T) {
	h := toHeader(network.Headers{"Set-Cookie": "a=1\nb=2", "X-N": 3})
	if got := h.Values("Set-Cookie"); len(got) != 2 || got[1] != "b=2" || h.Get("X-N") != "3" {
		t.Fatalf("headers %v", h)
	}
	cs := toHTTPCookies([]*network.Cookie{{Name: "a", Value: "1", Expires: 1e9}, {Name: "b", Expires: -1}})
	if cs[0].Expires.Unix() != 1e9 || !cs[1].Expires.IsZero() {
		t.Fatalf("cookies %+v %+v", cs[0], cs[1])
	}
}
