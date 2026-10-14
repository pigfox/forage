package forage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pigfox/forage/browser"
	"github.com/pigfox/forage/detect"
	"github.com/pigfox/forage/extract"
	"github.com/pigfox/forage/fetch"
	"github.com/pigfox/forage/metrics"
	"github.com/pigfox/forage/pace"
	"github.com/pigfox/forage/session"
)

// article is a page every detector accepts.
var article = "<html><head><title>Kettles</title></head><body><h1 class='product-title'>Blue Kettle</h1>" +
	"<span class='price-now'>$19.99</span><p>" + strings.Repeat("A kettle boils water quickly. ", 100) + "</p></body></html>"

const captchaPage = `<html><head><title>Just a moment...</title></head><body><div class="cf-turnstile"></div></body></html>`
const blockPage = `<html><head><title>Access Denied</title></head><body>Reference #18.1</body></html>`
const jsShell = `<html><body><div id="root"></div><script src="/app.js"></script></body></html>`

// recorder captures the delays a Client asked to sleep, without sleeping.
type recorder struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (r *recorder) sleep(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.delays = append(r.delays, d)
	r.mu.Unlock()
	return ctx.Err()
}

// newClient builds a Client with no rate limit and no real sleeping.
func newClient(t *testing.T, cfg Config) (*Client, *recorder, *metrics.Memory) {
	t.Helper()
	m := metrics.NewMemory()
	if cfg.Metrics == nil {
		cfg.Metrics = m
	}
	if cfg.Limiter == nil {
		cfg.Limiter = pace.NewLimiter(1e6, 1000)
	}
	if cfg.Pool == nil {
		// One identity, as in the default, but cooling for a millisecond
		// rather than a minute so a strike does not stall the test.
		cfg.Pool, _ = session.NewPool(session.Config{Cooldown: time.Millisecond})
	}
	if cfg.Retry.Backoff.Base == 0 {
		cfg.Retry.Backoff = pace.Backoff{Base: time.Second, Jitter: -1}
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	c.sleep = r.sleep
	return c, r, m
}

// site serves pages from a script: each request to a path takes the next
// response in its list, and the last one repeats.
type site struct {
	*httptest.Server
	mu     sync.Mutex
	script map[string][]reply
	hits   map[string]int
}

type reply struct {
	status int
	body   string
	header map[string]string
}

func newSite(t *testing.T, script map[string][]reply) *site {
	t.Helper()
	s := &site{script: script, hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		replies, ok := s.script[r.URL.Path]
		n := s.hits[r.URL.Path]
		s.hits[r.URL.Path]++
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		rep := replies[min(n, len(replies)-1)]
		for k, v := range rep.header {
			w.Header().Set(k, v)
		}
		if rep.header["Content-Type"] == "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		w.WriteHeader(rep.status)
		_, _ = io.WriteString(w, rep.body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *site) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func TestGetPlainPage(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {{200, article, nil}}})
	c, _, m := newClient(t, Config{})
	res, err := c.Get(context.Background(), s.URL+"/p")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 || res.Outcome != detect.OK || res.Via != ViaHTTP || res.Attempts != 1 ||
		res.Identity == nil || !strings.Contains(string(res.Body), "Blue Kettle") || res.URL != s.URL+"/p" {
		t.Fatalf("result %+v", res)
	}
	// robots.txt goes through the limiter but not the metrics hook, so
	// only the page counts.
	if got := m.Total(); got.Requests != 1 {
		t.Fatalf("requests counted: %+v", got)
	}
	if s.count("/robots.txt") != 1 {
		t.Fatalf("robots.txt fetched %d times", s.count("/robots.txt"))
	}
}

func TestGetRetriesServerErrorHonoringRetryAfter(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {
		{503, "busy", map[string]string{"Retry-After": "7"}},
		{200, article, nil},
	}})
	c, r, m := newClient(t, Config{})
	res, err := c.Get(context.Background(), s.URL+"/p")
	if err != nil || res.Outcome != detect.OK || res.Attempts != 2 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if len(r.delays) != 1 || r.delays[0] != 7*time.Second {
		t.Fatalf("slept %v, want the server's 7s", r.delays)
	}
	host := strings.TrimPrefix(s.URL, "http://")
	if got := m.Host(host); got.Requests != 2 || got.Blocks != 0 {
		t.Fatalf("metrics %+v", got)
	}
}

func TestBlockStopsTheHost(t *testing.T) {
	s := newSite(t, map[string][]reply{
		"/p": {{403, blockPage, nil}, {200, article, nil}},
		"/q": {{200, article, nil}},
	})
	pool, _ := session.NewPool(session.Config{Size: 3, MaxStrikes: 5})
	c, r, m := newClient(t, Config{Pool: pool, Retry: pace.Policy{MaxAttempts: 3}})
	ctx := context.Background()
	res, err := c.Get(ctx, s.URL+"/p")
	var be *BlockedError
	if !errors.As(err, &be) || !errors.Is(err, ErrHostBlocked) {
		t.Fatalf("a block was not reported as one: %v", err)
	}
	host := strings.TrimPrefix(s.URL, "http://")
	if be.Host != host || be.URL != s.URL+"/p" || be.Status != 403 || be.Outcome != detect.Blocked ||
		be.At.Location() != time.UTC || !strings.Contains(be.Error(), "no further requests") {
		t.Fatalf("block %+v: %v", be, be)
	}
	if res == nil || res.Outcome != detect.Blocked || res.Attempts != 1 || len(r.delays) != 0 {
		t.Fatalf("the blocked page was retried or not returned: %+v, slept %v", res, r.delays)
	}
	if s.count("/p") != 1 || m.Total().Blocks != 1 {
		t.Fatalf("hits %d, blocks %d", s.count("/p"), m.Total().Blocks)
	}
	struck := 0
	for _, h := range pool.Health() {
		struck += h.Strikes
	}
	if struck != 1 {
		t.Fatalf("strikes %v", pool.Health())
	}

	// Every later request to the host stops before anything is sent,
	// whichever identity would have carried it.
	for _, path := range []string{"/p", "/q", "/robots.txt"} {
		res, err := c.Get(ctx, s.URL+path)
		if res != nil || !errors.Is(err, ErrHostBlocked) {
			t.Fatalf("%s after a block: %+v, %v", path, res, err)
		}
	}
	if s.count("/p") != 1 || s.count("/q") != 0 || s.count("/robots.txt") != 1 {
		t.Fatalf("requests reached a blocked host: %v", s.hits)
	}
	if got := c.BlockedHosts(); len(got) != 1 || got[0] != *be {
		t.Fatalf("BlockedHosts %+v", got)
	}

	// Other hosts are not affected.
	other := newSite(t, map[string][]reply{"/q": {{200, article, nil}}})
	if res, err := c.Get(ctx, other.URL+"/q"); err != nil || res.Outcome != detect.OK {
		t.Fatalf("other host: %+v, %v", res, err)
	}
}

func TestRateLimitDetectedAsABlockStopsTheHost(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {
		{429, "slow down", map[string]string{"Retry-After": "7"}},
		{200, article, nil},
	}})
	c, r, _ := newClient(t, Config{})
	res, err := c.Get(context.Background(), s.URL+"/p")
	if !errors.Is(err, ErrHostBlocked) || res == nil || res.Status != 429 || len(r.delays) != 0 || s.count("/p") != 1 {
		t.Fatalf("got %+v, %v, slept %v", res, err, r.delays)
	}
}

func TestCaptchaStopsTheHost(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {{200, captchaPage, nil}, {200, article, nil}}})
	pool, _ := session.NewPool(session.Config{Size: 2})
	c, _, m := newClient(t, Config{Pool: pool})
	res, err := c.Get(context.Background(), s.URL+"/p")
	var be *BlockedError
	if !errors.As(err, &be) || be.Outcome != detect.Captcha || res.Outcome != detect.Captcha || s.count("/p") != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	first := pool.Health()[0]
	if m.Identity(first.ID).Captchas != 1 || first.Strikes != 1 || res.Identity.ID != first.ID {
		t.Fatalf("captcha not charged to the identity that met it: %+v %+v", m.Identity(first.ID), first)
	}
	if _, err := c.Get(context.Background(), s.URL+"/p"); !errors.Is(err, ErrHostBlocked) || s.count("/p") != 1 {
		t.Fatalf("a second identity was sent to a challenged host: %v", err)
	}
}

func TestBlockFromAnotherRequestStopsRetries(t *testing.T) {
	var c *Client
	var hits sync.Map
	f := fetcherFunc(func(_ context.Context, req fetch.Request) (*fetch.Response, error) {
		n, _ := hits.LoadOrStore(req.URL, new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
		if strings.HasSuffix(req.URL, "/b") {
			return &fetch.Response{URL: req.URL, Status: 403, Body: []byte(blockPage)}, nil
		}
		return &fetch.Response{URL: req.URL, Status: 503, Body: []byte("busy")}, nil
	})
	c, _, _ = newClient(t, Config{HTTP: f, IgnoreRobots: true})
	// While /a backs off, a request to /b on the same host is blocked.
	c.sleep = func(ctx context.Context, _ time.Duration) error {
		if _, err := c.Get(ctx, "https://shop.example/b"); !errors.Is(err, ErrHostBlocked) {
			t.Errorf("/b: %v", err)
		}
		return nil
	}
	res, err := c.Get(context.Background(), "https://shop.example/a")
	if !errors.Is(err, ErrHostBlocked) || res == nil || res.Status != 503 || res.Attempts != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if n, _ := hits.Load("https://shop.example/a"); n.(*atomic.Int64).Load() != 1 {
		t.Fatalf("/a was retried after the host blocked: %d", n.(*atomic.Int64).Load())
	}
}

func TestGetStopsWhenEveryIdentityIsRetired(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {{200, captchaPage, nil}}})
	pool, _ := session.NewPool(session.Config{MaxStrikes: 1})
	c, _, _ := newClient(t, Config{Pool: pool})
	if _, err := c.Get(context.Background(), s.URL+"/p"); !errors.Is(err, ErrHostBlocked) {
		t.Fatalf("first get: %v", err)
	}
	other := newSite(t, map[string][]reply{"/p": {{200, article, nil}}})
	res, err := c.Get(context.Background(), other.URL+"/p")
	if !errors.Is(err, session.ErrExhausted) || res != nil {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestUserAgent(t *testing.T) {
	var mu sync.Mutex
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.URL.Path+" "+r.UserAgent())
		mu.Unlock()
		_, _ = io.WriteString(w, article)
	}))
	defer srv.Close()
	c, _, _ := newClient(t, Config{})
	if _, err := c.Get(context.Background(), srv.URL+"/p"); err != nil {
		t.Fatal(err)
	}
	const mine = "examplebot/1.0 (+mailto:ops@example.com)"
	c, _, _ = newClient(t, Config{UserAgent: mine})
	if _, err := c.Get(context.Background(), srv.URL+"/p"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/robots.txt " + fetch.DefaultUserAgent, "/p " + fetch.DefaultUserAgent,
		"/robots.txt " + mine, "/p " + mine,
	}
	if strings.Join(agents, "\n") != strings.Join(want, "\n") {
		t.Fatalf("User-Agents sent:\n%s\nwant:\n%s", strings.Join(agents, "\n"), strings.Join(want, "\n"))
	}
}

// TestGoModuleHasNoFingerprintLibrary keeps uTLS out of the module: forage
// identifies itself and does not imitate a browser's TLS handshake.
func TestGoModuleHasNoFingerprintLibrary(t *testing.T) {
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "refraction-networking/utls") {
			t.Fatalf("%s mentions refraction-networking/utls", name)
		}
	}
}

func TestGetRetriesServerErrorsWithBackoff(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {{503, "down", nil}, {502, "down", nil}, {200, article, nil}}})
	c, r, _ := newClient(t, Config{})
	res, err := c.Get(context.Background(), s.URL+"/p")
	if err != nil || res.Status != 200 || res.Attempts != 3 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if len(r.delays) != 2 || r.delays[0] != time.Second || r.delays[1] != 2*time.Second {
		t.Fatalf("backoff %v", r.delays)
	}
}

func TestGetNeverRetriesNotFound(t *testing.T) {
	s := newSite(t, map[string][]reply{})
	c, r, _ := newClient(t, Config{})
	res, err := c.Get(context.Background(), s.URL+"/gone")
	if err != nil || res.Status != 404 || res.Attempts != 1 || len(r.delays) != 0 {
		t.Fatalf("got %+v, %v, slept %v", res, err, r.delays)
	}
}

func TestGetCookieFlowAcrossRequests(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "s1", Path: "/"})
		default:
			ck, _ := r.Cookie("session")
			mu.Lock()
			if ck != nil {
				seen = append(seen, ck.Value)
			}
			mu.Unlock()
		}
		_, _ = io.WriteString(w, article)
	}))
	defer srv.Close()
	c, _, _ := newClient(t, Config{IgnoreRobots: true})
	ctx := context.Background()
	if _, err := c.Get(ctx, srv.URL+"/login"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, srv.URL+"/account"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != "s1" {
		t.Fatalf("identity's jar did not carry the session cookie: %v", seen)
	}
}

func TestGetNetworkErrorsAreRetried(t *testing.T) {
	var calls atomic.Int64
	flaky := fetcherFunc(func(ctx context.Context, req fetch.Request) (*fetch.Response, error) {
		if calls.Add(1) < 3 {
			return nil, errors.New("connection reset by peer")
		}
		return &fetch.Response{URL: req.URL, Status: 200, Body: []byte(article)}, nil
	})
	c, r, _ := newClient(t, Config{HTTP: flaky, IgnoreRobots: true})
	res, err := c.Get(context.Background(), "https://shop.example/p")
	if err != nil || res.Attempts != 3 || len(r.delays) != 2 {
		t.Fatalf("got %+v, %v, slept %v", res, err, r.delays)
	}
}

func TestGetNetworkErrorsExhausted(t *testing.T) {
	down := fetcherFunc(func(context.Context, fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("no route to host")
	})
	c, _, _ := newClient(t, Config{HTTP: down, IgnoreRobots: true})
	res, err := c.Get(context.Background(), "https://shop.example/p")
	if res != nil || err == nil || !strings.Contains(err.Error(), "no route to host") {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestGetKeepsTheLastPageWhenALaterAttemptErrors(t *testing.T) {
	var calls atomic.Int64
	f := fetcherFunc(func(_ context.Context, req fetch.Request) (*fetch.Response, error) {
		if calls.Add(1) == 1 {
			return &fetch.Response{URL: req.URL, Status: 503, Body: []byte("busy")}, nil
		}
		return nil, errors.New("connection refused")
	})
	c, _, _ := newClient(t, Config{HTTP: f, IgnoreRobots: true, Retry: pace.Policy{MaxAttempts: 2}})
	res, err := c.Get(context.Background(), "https://shop.example/p")
	if err != nil || res == nil || res.Status != 503 {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestGetCanceledWhileBackingOff(t *testing.T) {
	s := newSite(t, map[string][]reply{"/p": {{503, "down", nil}}})
	c, _, _ := newClient(t, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	c.sleep = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	res, err := c.Get(ctx, s.URL+"/p")
	if !errors.Is(err, context.Canceled) || res == nil || res.Status != 503 {
		t.Fatalf("got %+v, %v", res, err)
	}

	down := fetcherFunc(func(context.Context, fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("reset")
	})
	c, _, _ = newClient(t, Config{HTTP: down, IgnoreRobots: true})
	c.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	if _, err := c.Get(context.Background(), "https://x.example/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during error backoff: %v", err)
	}
}

func TestGetContextEndsDuringFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := fetcherFunc(func(context.Context, fetch.Request) (*fetch.Response, error) {
		cancel()
		return nil, context.Canceled
	})
	c, _, _ := newClient(t, Config{HTTP: f, IgnoreRobots: true})
	if _, err := c.Get(ctx, "https://x.example/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	// A canceled context also stops the rate limiter and the pool.
	if _, err := c.Get(ctx, "https://x.example/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestGetCanceledInTheLimiter(t *testing.T) {
	f := fetcherFunc(func(_ context.Context, req fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{URL: req.URL, Status: 200, Body: []byte(article)}, nil
	})
	lim := pace.NewLimiter(0.0001, 1)
	c, _, _ := newClient(t, Config{HTTP: f, IgnoreRobots: true, Limiter: lim})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Get(ctx, "https://x.example/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "https://x.example/b"); err == nil {
		t.Fatal("rate-limited request went through")
	}
}

func TestRobots(t *testing.T) {
	s := newSite(t, map[string][]reply{
		"/robots.txt": {{200, "User-agent: *\nDisallow: /private\n", map[string]string{"Content-Type": "text/plain"}}},
		"/private/x":  {{200, article, nil}},
	})
	c, _, _ := newClient(t, Config{})
	_, err := c.Get(context.Background(), s.URL+"/private/x")
	var de *DisallowedError
	if !errors.As(err, &de) || !errors.Is(err, ErrDisallowed) || de.URL != s.URL+"/private/x" ||
		!strings.Contains(err.Error(), "disallows") {
		t.Fatalf("got %v", err)
	}
	if s.count("/private/x") != 0 {
		t.Fatal("a disallowed page was fetched")
	}

	c, _, _ = newClient(t, Config{IgnoreRobots: true})
	if res, err := c.Get(context.Background(), s.URL+"/private/x"); err != nil || res.Status != 200 {
		t.Fatalf("robots off: %+v %v", res, err)
	}
}

func TestRobotsFetchError(t *testing.T) {
	down := fetcherFunc(func(context.Context, fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("dns failure")
	})
	c, _, _ := newClient(t, Config{HTTP: down})
	if _, err := c.Get(context.Background(), "https://x.example/"); err == nil || !strings.Contains(err.Error(), "robots") {
		t.Fatalf("got %v", err)
	}
	// The limiter wait for robots.txt honors the context too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Get(ctx, "https://y.example/"); err == nil {
		t.Fatal("canceled context went through")
	}
}

func TestBrowserFallbackForJavaScriptPages(t *testing.T) {
	s := newSite(t, map[string][]reply{"/app": {{200, jsShell, nil}}})
	var browserCalls atomic.Int64
	fake := fetcherFunc(func(_ context.Context, req fetch.Request) (*fetch.Response, error) {
		browserCalls.Add(1)
		if req.Profile == nil || req.Jar == nil {
			t.Error("identity was not applied to the browser request")
		}
		return &fetch.Response{URL: req.URL, Status: 200, Body: []byte(article)}, nil
	})
	c, _, m := newClient(t, Config{Browser: fake})
	res, err := c.Get(context.Background(), s.URL+"/app")
	if err != nil || res.Via != ViaBrowser || res.Outcome != detect.OK || browserCalls.Load() != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	host := strings.TrimPrefix(s.URL, "http://")
	if m.Host(host).Requests != 2 {
		t.Fatalf("both paths should count as requests: %+v", m.Host(host))
	}

	// A normal page never touches the browser.
	s2 := newSite(t, map[string][]reply{"/p": {{200, article, nil}}})
	if res, _ := c.Get(context.Background(), s2.URL+"/p"); res.Via != ViaHTTP || browserCalls.Load() != 1 {
		t.Fatalf("browser used for a static page: %+v", res)
	}
}

func TestBlockedPageNeverGoesToTheBrowser(t *testing.T) {
	// A challenge page is mostly script, so it would look like it needs
	// JavaScript; it still must not be handed to the browser.
	s := newSite(t, map[string][]reply{
		"/p": {{403, blockPage, nil}},
		"/c": {{200, captchaPage, nil}},
	})
	var browserCalls atomic.Int64
	fake := fetcherFunc(func(_ context.Context, req fetch.Request) (*fetch.Response, error) {
		browserCalls.Add(1)
		return &fetch.Response{URL: req.URL, Status: 200, Body: []byte(article)}, nil
	})
	for _, path := range []string{"/p", "/c"} {
		c, _, _ := newClient(t, Config{Browser: fake, NeedsJS: func(detect.Page) bool { return true }})
		res, err := c.Get(context.Background(), s.URL+path)
		if !errors.Is(err, ErrHostBlocked) || res.Via != ViaHTTP || res.Outcome == detect.OK {
			t.Fatalf("%s: got %+v, %v", path, res, err)
		}
	}
	if browserCalls.Load() != 0 {
		t.Fatalf("browser called %d times for blocked pages", browserCalls.Load())
	}
}

func TestBrowserErrorIsAnAttemptError(t *testing.T) {
	s := newSite(t, map[string][]reply{"/app": {{200, jsShell, nil}}})
	broken := fetcherFunc(func(context.Context, fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("chrome crashed")
	})
	c, _, _ := newClient(t, Config{Browser: broken, Retry: pace.Policy{MaxAttempts: 1}})
	if _, err := c.Get(context.Background(), s.URL+"/app"); err == nil || !strings.Contains(err.Error(), "chrome crashed") {
		t.Fatalf("got %v", err)
	}
}

func TestMarkupChangeIsAParseFailure(t *testing.T) {
	product := extract.Set{Fields: []extract.Field{
		{Name: "title", Required: true, Selectors: []extract.Selector{extract.Text("h1.product-title")}},
		{Name: "price", Required: true, Selectors: []extract.Selector{extract.Text(".price-now")}},
	}}
	s := newSite(t, map[string][]reply{
		"/old": {{200, article, nil}},
		"/new": {{200, strings.Replace(article, "price-now", "price-v2", 1), nil}},
	})
	c, _, m := newClient(t, Config{})
	ctx := context.Background()

	res, _ := c.Get(ctx, s.URL+"/old")
	rec, err := c.Extract(res, product)
	if err != nil || rec["price"] != "$19.99" {
		t.Fatalf("old markup: %v %v", rec, err)
	}
	res, _ = c.Get(ctx, s.URL+"/new")
	if _, err := c.Extract(res, product); !errors.Is(err, extract.ErrMissingField) {
		t.Fatalf("new markup: %v", err)
	}
	host := strings.TrimPrefix(s.URL, "http://")
	if got := m.Host(host).ParseFailures; got != 1 {
		t.Fatalf("parse failures %d", got)
	}
	if got := m.Identity(res.Identity.ID).ParseFailures; got != 1 {
		t.Fatalf("parse failures for identity %d", got)
	}

	recs, err := c.ExtractAll(res, product, "body")
	if !errors.Is(err, extract.ErrMissingField) || len(recs) != 1 {
		t.Fatalf("ExtractAll: %v %v", recs, err)
	}
	if _, err := c.ExtractAll(&Result{URL: "::bad", Body: []byte(article)}, product, "body"); err != nil {
		t.Fatalf("ExtractAll on a good page: %v", err)
	}
	if _, err := c.ExtractAll(&Result{URL: "::bad"}, product, "li"); !errors.Is(err, extract.ErrNoItems) {
		t.Fatalf("ExtractAll with no items: %v", err)
	}
	if got := m.Host("").ParseFailures; got != 1 {
		t.Fatalf("a result with no parseable URL is counted under no host: %d", got)
	}
}

func TestGetRejectsBadURLs(t *testing.T) {
	c, _, _ := newClient(t, Config{})
	for _, u := range []string{"http://[::1", "ftp://x.example/", "mailto:a@b.c"} {
		if _, err := c.Get(context.Background(), u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
}

func TestNewDefaultsAndValidation(t *testing.T) {
	c, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if c.cfg.Pool.Len() != 1 || c.cfg.RobotsAgent != "forage" || c.cfg.HTTP == nil || c.cfg.Detector == nil {
		t.Fatalf("defaults %+v", c.cfg)
	}
	if _, ok := c.cfg.Metrics.(metrics.Nop); !ok {
		t.Fatal("default metrics hook is not Nop")
	}
}

// TestEndToEndOverTLS uses the real HTTP client, so the request leaves with
// Go's own TLS stack and HTTP/2.
func TestEndToEndOverTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, strings.Replace(article, "Kettles", r.Proto, 1))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	c, _, _ := newClient(t, Config{HTTP: fetch.New(fetch.Options{RootCAs: pool})})
	res, err := c.Get(context.Background(), srv.URL+"/p")
	if err != nil || !strings.Contains(string(res.Body), "<title>HTTP/2.0</title>") {
		t.Fatalf("got %v %v", res, err)
	}
}

// TestEndToEndBrowserFallback renders an application shell in real Chrome.
func TestEndToEndBrowserFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Chrome; skipped under -short")
	}
	if _, err := browser.FindChrome(); err != nil {
		t.Skip("no Chrome or Chromium installed")
	}
	b, err := browser.New(browser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	s := newSite(t, map[string][]reply{"/app": {{200, `<html><body><div id="root"></div><script>
document.getElementById('root').innerHTML = '<h1 class="product-title">Rendered Kettle</h1>' +
  '<p>' + 'Content that only exists after the script runs. '.repeat(30) + '</p>';
</script></body></html>`, nil}}})
	c, _, _ := newClient(t, Config{Browser: b})
	res, err := c.Get(context.Background(), s.URL+"/app")
	if err != nil || res.Via != ViaBrowser || res.Outcome != detect.OK || !strings.Contains(string(res.Body), "Rendered Kettle") {
		t.Fatalf("got %+v, %v", res, err)
	}
}

type fetcherFunc func(context.Context, fetch.Request) (*fetch.Response, error)

func (f fetcherFunc) Fetch(ctx context.Context, req fetch.Request) (*fetch.Response, error) {
	return f(ctx, req)
}

func TestBlockedHostsKeepsTheFirstBlockAndSorts(t *testing.T) {
	c, _, _ := newClient(t, Config{})
	first := c.stopHost("b.example", &Result{URL: "https://b.example/1", Status: 403, Outcome: detect.Blocked})
	// Two requests blocked at once: the second report returns the first.
	if again := c.stopHost("b.example", &Result{URL: "https://b.example/2", Status: 200, Outcome: detect.Captcha}); again != first {
		t.Fatalf("second block replaced the first: %+v", again)
	}
	_ = c.stopHost("a.example", &Result{URL: "https://a.example/", Status: 999, Outcome: detect.Blocked})
	got := c.BlockedHosts()
	if len(got) != 2 || got[0].Host != "a.example" || got[1].URL != "https://b.example/1" {
		t.Fatalf("BlockedHosts %+v", got)
	}
}
