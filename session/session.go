// Package session keeps a pool of identities — a proxy (or a direct
// connection) and a cookie jar each, all sending the same honest header
// profile, language and timezone — and tracks how well each one is doing.
//
// Every identity has a health score between 0 and 1. A good response raises
// it; a block or captcha lowers it, adds a strike and puts the identity on a
// cooldown that doubles with each strike; at MaxStrikes the identity is
// retired for good. A success clears the strikes, so it is blocks in a row
// that retire an identity, not blocks over its lifetime. Acquire hands out
// the healthiest identity not cooling down, preferring the least recently
// used among equals.
//
// A pool with no proxies is valid: its identities connect directly.
//
// Identities are not a way around blocks. Every identity sends the same
// honest profile, so none of them poses as a different browser, and
// forage.Client stops sending requests to a host after the first block or
// challenge from it, whichever identity received it.
package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"
	"time"

	"github.com/pigfox/forage/detect"
	"github.com/pigfox/forage/fetch"
)

// Identity is one route and cookie jar a scraper uses.
type Identity struct {
	ID       string
	Proxy    *url.URL      // nil connects directly
	Profile  fetch.Profile // the pool's profile, the same for every identity
	Jar      http.CookieJar
	Language string
	Timezone string

	pool  *Pool
	index int
}

// Apply fills in the identity's proxy, profile, cookie jar, language and
// timezone on req.
func (id *Identity) Apply(req fetch.Request) fetch.Request {
	p := id.Profile
	req.Profile = &p
	req.Proxy = id.Proxy
	req.Jar = id.Jar
	req.Language = id.Language
	req.Timezone = id.Timezone
	return req
}

// Config sizes and tunes a Pool. The zero value is a pool of one direct
// identity using fetch.DefaultProfile.
type Config struct {
	// Proxies to spread identities over. Empty means direct connections.
	Proxies []*url.URL
	// Profile is the header set every identity sends. A zero Profile means
	// fetch.DefaultProfile. Identities never get different profiles, so
	// one client never poses as several kinds of browser.
	Profile fetch.Profile
	// Language, such as "en-US". Empty means "en-US".
	Language string
	// Timezone, such as "America/New_York", used by the browser fetcher.
	// Empty means none is set.
	Timezone string
	// Size is the number of identities. Zero means one per proxy, or one
	// if there are no proxies. Identity i takes proxy i modulo the number
	// of proxies.
	Size int

	// Cooldown is the pause after a first strike, doubling with each
	// further one. Default one minute.
	Cooldown time.Duration
	// MaxCooldown caps the doubling. Default 30 minutes.
	MaxCooldown time.Duration
	// MaxStrikes is how many blocks in a row retire an identity. Default 3.
	MaxStrikes int
}

// ErrExhausted is returned by Acquire when every identity is retired.
var ErrExhausted = errors.New("session: every identity is retired")

// Health is a snapshot of one identity's standing.
type Health struct {
	ID           string
	Score        float64
	Strikes      int
	CoolingUntil time.Time // zero when not cooling
	Retired      bool
	Uses         int
}

type entry struct {
	id         *Identity
	score      float64
	strikes    int
	coolUntil  time.Time
	retired    bool
	uses       int
	acquiredAt uint64
}

// Pool hands out identities. It is safe for concurrent use.
type Pool struct {
	cfg Config

	now   func() time.Time
	after func(time.Duration) <-chan time.Time

	mu      sync.Mutex
	entries []*entry
	seq     uint64
}

// NewPool builds the identities described by cfg.
func NewPool(cfg Config) (*Pool, error) {
	if cfg.Size < 0 {
		return nil, fmt.Errorf("session: negative size %d", cfg.Size)
	}
	for i, p := range cfg.Proxies {
		if p == nil {
			return nil, fmt.Errorf("session: proxy %d is nil", i)
		}
	}
	if cfg.Profile.Name == "" && len(cfg.Profile.Headers) == 0 {
		cfg.Profile = fetch.DefaultProfile
	}
	if cfg.Language == "" {
		cfg.Language = "en-US"
	}
	if cfg.Size == 0 {
		cfg.Size = max(len(cfg.Proxies), 1)
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = time.Minute
	}
	if cfg.MaxCooldown <= 0 {
		cfg.MaxCooldown = 30 * time.Minute
	}
	if cfg.MaxStrikes <= 0 {
		cfg.MaxStrikes = 3
	}

	p := &Pool{cfg: cfg, now: time.Now, after: time.After}
	for i := range cfg.Size {
		jar, _ := cookiejar.New(nil) // never fails without options
		id := &Identity{
			Profile:  cfg.Profile,
			Jar:      jar,
			Language: cfg.Language,
			Timezone: cfg.Timezone,
			pool:     p,
			index:    i,
		}
		via := "direct"
		if len(cfg.Proxies) > 0 {
			id.Proxy = cfg.Proxies[i%len(cfg.Proxies)]
			via = id.Proxy.Host // never the credentials
		}
		id.ID = fmt.Sprintf("%d-%s-%s", i, id.Profile.Name, via)
		p.entries = append(p.entries, &entry{id: id, score: 1})
	}
	return p, nil
}

// Acquire returns the healthiest identity that is not cooling down. If all
// of them are cooling it waits for the first to come back, or for ctx. If
// all of them are retired it returns ErrExhausted.
func (p *Pool) Acquire(ctx context.Context) (*Identity, error) {
	for {
		p.mu.Lock()
		now := p.now()
		var best *entry
		var wake time.Time
		live := 0
		for _, e := range p.entries {
			if e.retired {
				continue
			}
			live++
			if now.Before(e.coolUntil) {
				if wake.IsZero() || e.coolUntil.Before(wake) {
					wake = e.coolUntil
				}
				continue
			}
			if best == nil || e.score > best.score ||
				(e.score == best.score && e.acquiredAt < best.acquiredAt) {
				best = e
			}
		}
		if best != nil {
			p.seq++
			best.acquiredAt = p.seq
			best.uses++
			p.mu.Unlock()
			return best.id, nil
		}
		p.mu.Unlock()
		if live == 0 {
			return nil, ErrExhausted
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.after(wake.Sub(now)):
		}
	}
}

// Report records how a request made with id turned out.
//
// OK raises the score and clears strikes. Empty lowers the score a little
// without a strike. Blocked and Captcha lower it a lot, add a strike, and
// start a cooldown — or retire the identity at MaxStrikes. Identities from
// another pool are ignored.
func (p *Pool) Report(id *Identity, o detect.Outcome) {
	e := p.entryFor(id)
	if e == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch o {
	case detect.OK:
		e.score = min(1, e.score+0.1)
		e.strikes = 0
	case detect.Empty:
		e.score = max(0, e.score-0.1)
	case detect.Blocked, detect.Captcha:
		e.score = max(0, e.score-0.34)
		e.strikes++
		if e.strikes >= p.cfg.MaxStrikes {
			e.retired = true
			return
		}
		cool := p.cfg.Cooldown << (e.strikes - 1)
		if cool <= 0 || cool > p.cfg.MaxCooldown {
			cool = p.cfg.MaxCooldown
		}
		e.coolUntil = p.now().Add(cool)
	}
}

// ReportError records a transport failure: the score drops a little, with
// no strike, since a dead connection says more about the network than about
// the identity.
func (p *Pool) ReportError(id *Identity) {
	e := p.entryFor(id)
	if e == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e.score = max(0, e.score-0.05)
}

func (p *Pool) entryFor(id *Identity) *entry {
	if id == nil || id.pool != p {
		return nil
	}
	return p.entries[id.index]
}

// Health returns every identity's standing, in creation order.
func (p *Pool) Health() []Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	out := make([]Health, len(p.entries))
	for i, e := range p.entries {
		h := Health{ID: e.id.ID, Score: e.score, Strikes: e.strikes, Retired: e.retired, Uses: e.uses}
		if now.Before(e.coolUntil) {
			h.CoolingUntil = e.coolUntil
		}
		out[i] = h
	}
	return out
}

// Len returns the number of identities, retired ones included.
func (p *Pool) Len() int { return len(p.entries) }
