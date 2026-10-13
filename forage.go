// Package forage is a scraping engine: a Client that fetches a URL the way
// a careful person with a browser would, and reports what it got.
//
// Get picks an identity from the pool, checks robots.txt, waits its turn
// for the host, fetches over HTTP with a real browser's TLS fingerprint,
// classifies the page, and retries with backoff when the page is blocked,
// rate-limited or broken. When a browser is configured it is used for pages
// that need JavaScript, and optionally for pages the HTTP path could not
// get past.
//
// The parts live in subpackages and can be used on their own: fetch,
// browser, session, pace, detect, extract, queue and metrics. Site-specific
// parsing belongs in the application, not here.
package forage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pigfox/forage/detect"
	"github.com/pigfox/forage/extract"
	"github.com/pigfox/forage/fetch"
	"github.com/pigfox/forage/metrics"
	"github.com/pigfox/forage/pace"
	"github.com/pigfox/forage/session"
)

// Via names the path that produced a Result.
type Via string

// The fetch paths.
const (
	ViaHTTP    Via = "http"
	ViaBrowser Via = "browser"
)

// Result is one fetched page.
type Result struct {
	URL      string // final URL, after redirects
	Body     []byte
	Status   int
	Header   http.Header
	Identity *session.Identity
	Outcome  detect.Outcome
	Via      Via
	Attempts int
}

// ErrDisallowed is returned, wrapped in a *DisallowedError, when robots.txt
// forbids the URL.
var ErrDisallowed = errors.New("forage: disallowed by robots.txt")

// DisallowedError names the URL robots.txt forbids.
type DisallowedError struct {
	URL string
}

func (e *DisallowedError) Error() string { return "forage: robots.txt disallows " + e.URL }

// Is makes errors.Is(err, ErrDisallowed) true.
func (e *DisallowedError) Is(target error) bool { return target == ErrDisallowed }

// Config wires a Client. Every field is optional.
type Config struct {
	// HTTP is the primary fetcher. Default fetch.New(fetch.Options{}).
	HTTP fetch.Fetcher
	// Browser, when set, renders pages that need JavaScript. A
	// *browser.Browser is the usual choice. Nil means HTTP only.
	Browser fetch.Fetcher
	// BrowserOnBlock also sends a page to the Browser when the HTTP path
	// was blocked, challenged or got an empty page.
	BrowserOnBlock bool
	// NeedsJS decides whether a page needs the browser. Default
	// detect.NeedsJS.
	NeedsJS func(detect.Page) bool

	// Pool supplies identities. Default: one direct Chrome identity.
	Pool *session.Pool
	// Limiter spaces requests per host. Default one request per second
	// per host.
	Limiter *pace.Limiter
	// Retry decides retries and their backoff. Default three attempts.
	Retry pace.Policy
	// Detector classifies pages. Default detect.Default().
	Detector detect.Detector
	// Metrics receives counts. Default metrics.Nop.
	Metrics metrics.Hook

	// IgnoreRobots turns the robots.txt check off. It is on by default.
	IgnoreRobots bool
	// RobotsAgent is the product token matched against robots.txt groups.
	// Default "forage", which falls back to the "*" group.
	RobotsAgent string
	// RobotsTTL is how long a robots.txt is cached. Default 24h.
	RobotsTTL time.Duration
}

// Client fetches pages. It is safe for concurrent use.
type Client struct {
	cfg    Config
	robots *pace.Robots
	sleep  func(context.Context, time.Duration) error
	now    func() time.Time
}

// New returns a Client, filling in defaults for anything cfg leaves out.
func New(cfg Config) (*Client, error) {
	if cfg.BrowserOnBlock && cfg.Browser == nil {
		return nil, errors.New("forage: BrowserOnBlock needs a Browser")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = fetch.New(fetch.Options{})
	}
	if cfg.NeedsJS == nil {
		cfg.NeedsJS = detect.NeedsJS
	}
	if cfg.Pool == nil {
		// A pool with no proxies and a fixed size cannot fail to build.
		cfg.Pool, _ = session.NewPool(session.Config{Profiles: []fetch.Profile{fetch.Chrome}})
	}
	if cfg.Limiter == nil {
		cfg.Limiter = pace.NewLimiter(1, 1)
	}
	if cfg.Detector == nil {
		cfg.Detector = detect.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.Nop{}
	}
	if cfg.RobotsAgent == "" {
		cfg.RobotsAgent = "forage"
	}
	c := &Client{cfg: cfg, sleep: pace.Sleep, now: time.Now}
	c.robots = pace.NewRobots(limited{c}, cfg.RobotsTTL)
	return c, nil
}

// limited fetches robots.txt through the HTTP fetcher, after waiting its
// turn at the host like any other request.
type limited struct{ c *Client }

func (l limited) Fetch(ctx context.Context, req fetch.Request) (*fetch.Response, error) {
	u, _ := url.Parse(req.URL) // built by pace.Robots from an already-parsed URL
	if err := l.c.cfg.Limiter.Wait(ctx, hostKey(u)); err != nil {
		return nil, err
	}
	return l.c.cfg.HTTP.Fetch(ctx, req)
}

func hostKey(u *url.URL) string { return strings.ToLower(u.Host) }

// Get fetches rawURL. It returns a Result whenever some attempt got a
// response, even a blocked one — check Outcome and Status. It returns an
// error only when no attempt got a response at all, when robots.txt
// forbids the URL, or when ctx ends.
func (c *Client) Get(ctx context.Context, rawURL string) (*Result, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("forage: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("forage: unsupported URL %q", rawURL)
	}
	host := hostKey(u)

	var (
		last    *Result
		lastErr error
	)
	attempts := c.cfg.Retry.Attempts()
	for attempt := 1; attempt <= attempts; attempt++ {
		id, err := c.cfg.Pool.Acquire(ctx)
		if err != nil {
			return last, fmt.Errorf("forage: %w", err)
		}
		req := id.Apply(fetch.Request{URL: u.String()})

		if attempt == 1 && !c.cfg.IgnoreRobots {
			ok, err := c.robots.Allowed(ctx, u.String(), c.cfg.RobotsAgent, req)
			if err != nil {
				return nil, fmt.Errorf("forage: %w", err)
			}
			if !ok {
				return nil, &DisallowedError{URL: u.String()}
			}
		}

		res, err := c.attempt(ctx, host, id, req)
		if err != nil {
			c.cfg.Pool.ReportError(id)
			lastErr = err
			if ctx.Err() != nil {
				return last, fmt.Errorf("forage: %w", ctx.Err())
			}
			if attempt < attempts && c.cfg.Retry.ShouldRetry(0, detect.OK, err) {
				if err := c.sleep(ctx, c.cfg.Retry.Wait(attempt-1, nil, c.now())); err != nil {
					return last, fmt.Errorf("forage: %w", err)
				}
				continue
			}
			break
		}
		res.Attempts = attempt
		last = res
		c.cfg.Pool.Report(id, res.Outcome)
		if attempt == attempts || !c.cfg.Retry.ShouldRetry(res.Status, res.Outcome, nil) {
			return res, nil
		}
		if err := c.sleep(ctx, c.cfg.Retry.Wait(attempt-1, res.Header, c.now())); err != nil {
			return last, fmt.Errorf("forage: %w", err)
		}
	}
	if last != nil {
		return last, nil
	}
	return nil, fmt.Errorf("forage: %s: %w", rawURL, lastErr)
}

// attempt makes one HTTP fetch and, when the page calls for it, one
// browser fetch, and classifies the result.
func (c *Client) attempt(ctx context.Context, host string, id *session.Identity, req fetch.Request) (*Result, error) {
	resp, err := c.fetch(ctx, c.cfg.HTTP, host, id, req)
	if err != nil {
		return nil, err
	}
	res := c.classify(resp, id, ViaHTTP)

	if c.cfg.Browser != nil {
		page := detect.Page{URL: resp.URL, Status: resp.Status, Header: resp.Header, Body: resp.Body}
		if c.cfg.NeedsJS(page) || (c.cfg.BrowserOnBlock && res.Outcome != detect.OK) {
			bresp, err := c.fetch(ctx, c.cfg.Browser, host, id, req)
			if err != nil {
				return nil, err
			}
			res = c.classify(bresp, id, ViaBrowser)
		}
	}
	switch res.Outcome {
	case detect.Blocked:
		c.cfg.Metrics.Record(metrics.Event{Kind: metrics.Block, Host: host, Identity: id.ID})
	case detect.Captcha:
		c.cfg.Metrics.Record(metrics.Event{Kind: metrics.Captcha, Host: host, Identity: id.ID})
	}
	return res, nil
}

func (c *Client) fetch(ctx context.Context, f fetch.Fetcher, host string, id *session.Identity, req fetch.Request) (*fetch.Response, error) {
	if err := c.cfg.Limiter.Wait(ctx, host); err != nil {
		return nil, err
	}
	c.cfg.Metrics.Record(metrics.Event{Kind: metrics.Request, Host: host, Identity: id.ID})
	return f.Fetch(ctx, req)
}

func (c *Client) classify(resp *fetch.Response, id *session.Identity, via Via) *Result {
	page := detect.Page{URL: resp.URL, Status: resp.Status, Header: resp.Header, Body: resp.Body}
	return &Result{
		URL:      resp.URL,
		Body:     resp.Body,
		Status:   resp.Status,
		Header:   resp.Header,
		Identity: id,
		Outcome:  c.cfg.Detector.Detect(page),
		Via:      via,
	}
}

// Extract runs a selector set over a Result's body and counts a parse
// failure against the host and identity when a required field is missing.
func (c *Client) Extract(res *Result, set extract.Set) (extract.Record, error) {
	rec, err := set.ExtractHTML(bytes.NewReader(res.Body))
	if err != nil {
		c.recordParseFailure(res)
	}
	return rec, err
}

// ExtractAll is Extract for a list of items, such as search results.
func (c *Client) ExtractAll(res *Result, set extract.Set, itemCSS string) ([]extract.Record, error) {
	recs, err := set.ExtractAllHTML(bytes.NewReader(res.Body), itemCSS)
	if err != nil {
		c.recordParseFailure(res)
	}
	return recs, err
}

func (c *Client) recordParseFailure(res *Result) {
	e := metrics.Event{Kind: metrics.ParseFailure}
	if u, err := url.Parse(res.URL); err == nil {
		e.Host = hostKey(u)
	}
	if res.Identity != nil {
		e.Identity = res.Identity.ID
	}
	c.cfg.Metrics.Record(e)
}
