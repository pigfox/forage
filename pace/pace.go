// Package pace decides when the next request may go: a token bucket per
// host, jittered exponential backoff between attempts, a retry policy, and
// a robots.txt check.
package pace

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/pigfox/forage/detect"
)

// Limiter is a token bucket per host. Hosts without their own setting share
// the default rate, each with a bucket of its own. It is safe for
// concurrent use.
type Limiter struct {
	mu        sync.Mutex
	rate      rate.Limit
	burst     int
	overrides map[string]hostRate
	buckets   map[string]*rate.Limiter
}

type hostRate struct {
	rate  rate.Limit
	burst int
}

// NewLimiter returns a Limiter allowing perSecond requests per second to
// each host, with bursts of up to burst. A burst below 1 is raised to 1.
func NewLimiter(perSecond float64, burst int) *Limiter {
	return &Limiter{
		rate:      rate.Limit(perSecond),
		burst:     max(burst, 1),
		overrides: map[string]hostRate{},
		buckets:   map[string]*rate.Limiter{},
	}
}

// SetHost gives one host its own rate. It takes effect at once, replacing
// the host's bucket.
func (l *Limiter) SetHost(host string, perSecond float64, burst int) {
	host = strings.ToLower(host)
	l.mu.Lock()
	defer l.mu.Unlock()
	hr := hostRate{rate: rate.Limit(perSecond), burst: max(burst, 1)}
	l.overrides[host] = hr
	l.buckets[host] = rate.NewLimiter(hr.rate, hr.burst)
}

// Wait blocks until host may be sent another request, or ctx is done.
func (l *Limiter) Wait(ctx context.Context, host string) error {
	return l.bucket(host).Wait(ctx)
}

func (l *Limiter) bucket(host string) *rate.Limiter {
	host = strings.ToLower(host)
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[host]; ok {
		return b
	}
	b := rate.NewLimiter(l.rate, l.burst)
	l.buckets[host] = b
	return b
}

// Backoff computes the delay before a retry. The delay grows as
// Base * Factor^attempt, is capped at Max, and is then spread by Jitter:
// with Jitter 0.5 the delay lands anywhere from half to one and a half times
// the computed value (still capped at Max), so retries from many workers do
// not arrive together.
type Backoff struct {
	Base   time.Duration // default 500ms
	Max    time.Duration // default 30s
	Factor float64       // default 2
	Jitter float64       // 0 to 1, default 0.5; negative disables jitter
	// Rand returns a number in [0, 1). Nil uses math/rand/v2.
	Rand func() float64
}

// Delay returns the delay before retry number attempt, counting from 0.
func (b Backoff) Delay(attempt int) time.Duration {
	base := b.Base
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	maxDelay := b.Max
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}
	factor := b.Factor
	if factor < 1 {
		factor = 2
	}
	jitter := b.Jitter
	switch {
	case jitter == 0:
		jitter = 0.5
	case jitter < 0:
		jitter = 0
	case jitter > 1:
		jitter = 1
	}
	random := b.Rand
	if random == nil {
		random = rand.Float64
	}

	d := float64(base) * math.Pow(factor, float64(max(attempt, 0)))
	d = math.Min(d, float64(maxDelay))
	d *= 1 - jitter + 2*jitter*random()
	return time.Duration(math.Min(d, float64(maxDelay)))
}

// RetryAfter reads a Retry-After header, in seconds or as an HTTP date.
func RetryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	if d := t.Sub(now); d > 0 {
		return d, true
	}
	return 0, true
}

// Policy decides whether an attempt is retried and how long to wait first.
type Policy struct {
	// MaxAttempts is the total number of attempts, including the first.
	// Default 3.
	MaxAttempts int
	Backoff     Backoff
	// MaxRetryAfter caps how long a server's Retry-After is honored.
	// Default 60s.
	MaxRetryAfter time.Duration
}

// Attempts returns MaxAttempts, or its default.
func (p Policy) Attempts() int {
	if p.MaxAttempts <= 0 {
		return 3
	}
	return p.MaxAttempts
}

// ShouldRetry reports whether an attempt that ended this way is worth
// repeating: on a network error (but not a canceled context), or a 429 or
// 5xx that was not detected as a block. A block or captcha is never
// retried: the site has said no, and asking again is not the answer. A 404
// is never retried either.
func (p Policy) ShouldRetry(status int, outcome detect.Outcome, err error) bool {
	if err != nil {
		return !errors.Is(err, context.Canceled)
	}
	switch {
	case outcome == detect.Blocked, outcome == detect.Captcha:
		return false
	case status == http.StatusNotFound:
		return false
	case status == http.StatusTooManyRequests, status >= 500:
		return true
	}
	return false
}

// Wait returns how long to wait before retry number attempt (from 0): the
// backoff delay, or the server's Retry-After when that is longer, capped at
// MaxRetryAfter.
func (p Policy) Wait(attempt int, h http.Header, now time.Time) time.Duration {
	d := p.Backoff.Delay(attempt)
	ra, ok := RetryAfter(h, now)
	if !ok || ra <= d {
		return d
	}
	limit := p.MaxRetryAfter
	if limit <= 0 {
		limit = 60 * time.Second
	}
	return min(ra, limit)
}

// Sleep waits for d or until ctx is done, whichever is first.
func Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
