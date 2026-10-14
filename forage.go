// Package forage is a scraping engine: a Client that fetches a URL politely,
// identifies itself honestly, and reports what it got.
//
// Get picks an identity from the pool, checks robots.txt, waits its turn
// for the host, fetches over plain HTTP with forage's own User-Agent,
// classifies the page, and retries with backoff after a network error or a
// server error. A block or challenge is never retried: it stops the Client
// from sending any further request to that host and is reported to the
// caller as a *BlockedError. When a browser is configured it is used for
// pages that need JavaScript.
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
	"slices"
	"strings"
	"sync"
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

// ErrHostBlocked is returned, wrapped in a *BlockedError, when a host has
// blocked or challenged this Client.
var ErrHostBlocked = errors.New("forage: host blocked this client")

// BlockedError reports the block or challenge that stopped a Client from
// sending further requests to a host.
type BlockedError struct {
	Host    string         // lowercase host, with the port if the URL had one
	URL     string         // the page that was blocked
	Status  int            // its status code
	Outcome detect.Outcome // detect.Blocked or detect.Captcha
	At      time.Time      // when the block was seen, in UTC
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("forage: %s answered %s with %s (status %d); no further requests will be sent to it",
		e.Host, e.URL, e.Outcome, e.Status)
}

// Is makes errors.Is(err, ErrHostBlocked) true.
func (e *BlockedError) Is(target error) bool { return target == ErrHostBlocked }

// Config wires a Client. Every field is optional.
type Config struct {
	// HTTP is the primary fetcher. Default fetch.New(fetch.Options{}).
	HTTP fetch.Fetcher
	// Browser, when set, renders pages that need JavaScript. A
	// *browser.Browser is the usual choice. Nil means HTTP only. A page
	// that was blocked or challenged is never sent to the Browser.
	Browser fetch.Fetcher
	// NeedsJS decides whether a page needs the browser. Default
	// detect.NeedsJS.
	NeedsJS func(detect.Page) bool

	// UserAgent, when set, replaces the User-Agent on every request.
	// Otherwise the identity's profile decides, and that is
	// fetch.DefaultUserAgent unless the pool was given another profile.
	// Name your crawler and give a contact address, such as
	// "examplebot/1.0 (+mailto:ops@example.com)".
	UserAgent string

	// Pool supplies identities. Default: one direct identity with
	// fetch.DefaultProfile.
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

	blocksMu sync.Mutex
	blocks   map[string]*BlockedError // hosts this Client no longer sends to
}

// New returns a Client, filling in defaults for anything cfg leaves out.
func New(cfg Config) (*Client, error) {
	if cfg.HTTP == nil {
		cfg.HTTP = fetch.New(fetch.Options{})
	}
	if cfg.NeedsJS == nil {
		cfg.NeedsJS = detect.NeedsJS
	}
	if cfg.Pool == nil {
		// A pool with no proxies and a fixed size cannot fail to build.
		cfg.Pool, _ = session.NewPool(session.Config{})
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
	c := &Client{cfg: cfg, sleep: pace.Sleep, now: time.Now, blocks: map[string]*BlockedError{}}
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
// response — check Outcome and Status. It returns an error when no attempt
// got a response at all, when robots.txt forbids the URL, when ctx ends, or
// when the host blocked this Client.
//
// A block or challenge is final. The first time a host answers with one,
// Get returns that page together with a *BlockedError, and from then on
// every Get to the same host returns a *BlockedError at once without
// sending anything. The request is never retried, not through another
// identity and not through the browser. The stop lasts as long as the
// Client does; BlockedHosts lists the hosts it covers.
func (c *Client) Get(ctx context.Context, rawURL string) (*Result, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("forage: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("forage: unsupported URL %q", rawURL)
	}
	host := hostKey(u)
	if b := c.blockFor(host); b != nil {
		return nil, b
	}

	// One identity serves every attempt: a retry after a network error or
	// a server error goes out exactly as the first attempt did.
	id, err := c.cfg.Pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("forage: %w", err)
	}
	req := id.Apply(fetch.Request{URL: u.String()})
	if c.cfg.UserAgent != "" {
		profile := req.Profile.WithUserAgent(c.cfg.UserAgent)
		req.Profile = &profile
	}

	if !c.cfg.IgnoreRobots {
		ok, err := c.robots.Allowed(ctx, u.String(), c.cfg.RobotsAgent, req)
		if err != nil {
			return nil, fmt.Errorf("forage: %w", err)
		}
		if !ok {
			return nil, &DisallowedError{URL: u.String()}
		}
	}

	var (
		last    *Result
		lastErr error
	)
	attempts := c.cfg.Retry.Attempts()
	for attempt := 1; attempt <= attempts; attempt++ {
		// Another request to the host may have been blocked meanwhile.
		if b := c.blockFor(host); b != nil {
			return last, b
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
		if res.Outcome == detect.Blocked || res.Outcome == detect.Captcha {
			return res, c.stopHost(host, res)
		}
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

// blockFor returns the block recorded for host, or nil.
func (c *Client) blockFor(host string) *BlockedError {
	c.blocksMu.Lock()
	defer c.blocksMu.Unlock()
	return c.blocks[host]
}

// stopHost records that host blocked res and returns the error to report.
// When two requests are blocked at once, the first one recorded is kept.
func (c *Client) stopHost(host string, res *Result) *BlockedError {
	c.blocksMu.Lock()
	defer c.blocksMu.Unlock()
	if b, ok := c.blocks[host]; ok {
		return b
	}
	b := &BlockedError{Host: host, URL: res.URL, Status: res.Status, Outcome: res.Outcome, At: c.now().UTC()}
	c.blocks[host] = b
	return b
}

// BlockedHosts returns every host this Client has stopped sending requests
// to, sorted by host.
func (c *Client) BlockedHosts() []BlockedError {
	c.blocksMu.Lock()
	defer c.blocksMu.Unlock()
	out := make([]BlockedError, 0, len(c.blocks))
	for _, b := range c.blocks {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b BlockedError) int { return strings.Compare(a.Host, b.Host) })
	return out
}

// attempt makes one HTTP fetch and, when the page needs JavaScript, one
// browser fetch, and classifies the result. A page the HTTP path saw as
// blocked or challenged never goes to the browser.
func (c *Client) attempt(ctx context.Context, host string, id *session.Identity, req fetch.Request) (*Result, error) {
	resp, err := c.fetch(ctx, c.cfg.HTTP, host, id, req)
	if err != nil {
		return nil, err
	}
	res := c.classify(resp, id, ViaHTTP)

	if c.cfg.Browser != nil && res.Outcome != detect.Blocked && res.Outcome != detect.Captcha {
		page := detect.Page{URL: resp.URL, Status: resp.Status, Header: resp.Header, Body: resp.Body}
		if c.cfg.NeedsJS(page) {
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
