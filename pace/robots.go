package pace

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/temoto/robotstxt"

	"github.com/pigfox/forage/fetch"
)

// Robots answers whether robots.txt allows a URL, fetching each site's file
// once and caching it.
//
// A missing robots.txt (any 4xx) allows everything; a 5xx disallows
// everything until the entry expires, following Google's reading of the
// standard. A file that cannot be parsed counts as missing. A network error
// is returned and not cached.
type Robots struct {
	fetcher fetch.Fetcher
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]robotsEntry
}

type robotsEntry struct {
	data    *robotstxt.RobotsData
	expires time.Time
}

// NewRobots returns a Robots that fetches through f and keeps each file for
// ttl (24 hours when ttl is zero or negative).
func NewRobots(f fetch.Fetcher, ttl time.Duration) *Robots {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Robots{fetcher: f, ttl: ttl, now: time.Now, cache: map[string]robotsEntry{}}
}

// Allowed reports whether agent may fetch target. The robots.txt request is
// built from base, so it goes out through the same proxy, profile and
// cookie jar as the page it guards.
func (r *Robots) Allowed(ctx context.Context, target, agent string, base fetch.Request) (bool, error) {
	u, err := url.Parse(target)
	if err != nil {
		return false, fmt.Errorf("pace: robots: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, fmt.Errorf("pace: robots: unsupported URL %q", target)
	}
	site := u.Scheme + "://" + strings.ToLower(u.Host)

	data, err := r.load(ctx, site, base)
	if err != nil {
		return false, err
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return data.TestAgent(path, agent), nil
}

func (r *Robots) load(ctx context.Context, site string, base fetch.Request) (*robotstxt.RobotsData, error) {
	r.mu.Lock()
	e, ok := r.cache[site]
	r.mu.Unlock()
	if ok && r.now().Before(e.expires) {
		return e.data, nil
	}

	req := base
	req.URL = site + "/robots.txt"
	req.Method = ""
	req.Body = nil
	resp, err := r.fetcher.Fetch(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("pace: robots: %w", err)
	}
	data, err := robotstxt.FromStatusAndBytes(resp.Status, resp.Body)
	if err != nil {
		// An unexpected status (a 3xx left over when redirects are off) or
		// a file the parser rejects outright — often an HTML page served
		// with 200 in place of a missing robots.txt — is read as no file.
		data, _ = robotstxt.FromStatusAndBytes(404, nil)
	}
	r.mu.Lock()
	r.cache[site] = robotsEntry{data: data, expires: r.now().Add(r.ttl)}
	r.mu.Unlock()
	return data, nil
}
