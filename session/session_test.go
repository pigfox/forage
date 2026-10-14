package session

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pigfox/forage/detect"
	"github.com/pigfox/forage/fetch"
)

// clock is a fake time source. after fires at once and moves the clock to
// the wake-up time, so waits in Acquire take no real time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	t := c.now
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- t
	return ch
}

func newTestPool(t *testing.T, cfg Config) (*Pool, *clock) {
	t.Helper()
	p, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{now: time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)}
	p.now, p.after = c.Now, c.After
	return p, c
}

func TestZeroConfigIsOneDirectIdentity(t *testing.T) {
	p, _ := newTestPool(t, Config{})
	if p.Len() != 1 {
		t.Fatalf("size %d", p.Len())
	}
	id, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id.Proxy != nil || id.Profile.UserAgent() != fetch.DefaultUserAgent || id.Language != "en-US" || id.Timezone != "" || id.Jar == nil {
		t.Fatalf("identity %+v", id)
	}
	if id.ID != "0-forage-direct" {
		t.Fatalf("id %q", id.ID)
	}
}

func TestIdentitiesSpreadOverProxiesWithOneProfile(t *testing.T) {
	p1, _ := url.Parse("http://user:secret@p1.example:8080")
	p2, _ := url.Parse("socks5://p2.example:1080")
	p, _ := newTestPool(t, Config{
		Proxies:  []*url.URL{p1, p2},
		Profile:  fetch.Profile{Name: "examplebot", Headers: []fetch.Header{{Name: "User-Agent", Value: "examplebot/1.0"}}},
		Language: "de-DE",
		Timezone: "Europe/Berlin",
		Size:     4,
	})
	h := p.Health()
	if len(h) != 4 {
		t.Fatalf("size %d", len(h))
	}
	want := []string{"0-examplebot-p1.example:8080", "1-examplebot-p2.example:1080", "2-examplebot-p1.example:8080", "3-examplebot-p2.example:1080"}
	for i, hh := range h {
		if hh.ID != want[i] {
			t.Errorf("id %d = %q, want %q", i, hh.ID, want[i])
		}
		if strings.Contains(hh.ID, "secret") {
			t.Fatal("identity ID leaks proxy credentials")
		}
	}
	e := p.entries[2].id
	if e.Proxy != p1 || e.Language != "de-DE" || e.Profile.UserAgent() != "examplebot/1.0" || e.Timezone != "Europe/Berlin" {
		t.Fatalf("identity 2: %+v", e)
	}
	if p.entries[0].id.Jar == p.entries[1].id.Jar {
		t.Fatal("identities share a cookie jar")
	}
}

func TestSizeDefaultsToProxyCount(t *testing.T) {
	a, _ := url.Parse("http://a:1")
	b, _ := url.Parse("http://b:1")
	p, _ := newTestPool(t, Config{Proxies: []*url.URL{a, b}})
	if p.Len() != 2 {
		t.Fatalf("size %d", p.Len())
	}
}

func TestNewPoolRejectsBadConfig(t *testing.T) {
	if _, err := NewPool(Config{Size: -1}); err == nil {
		t.Fatal("negative size accepted")
	}
	if _, err := NewPool(Config{Proxies: []*url.URL{nil}}); err == nil {
		t.Fatal("nil proxy accepted")
	}
}

func TestApply(t *testing.T) {
	p, _ := newTestPool(t, Config{Timezone: "Asia/Tokyo", Language: "ja-JP"})
	id, _ := p.Acquire(context.Background())
	req := id.Apply(fetch.Request{URL: "https://example.com/"})
	if req.URL != "https://example.com/" || req.Profile.Name != id.Profile.Name || req.Jar != id.Jar ||
		req.Language != "ja-JP" || req.Timezone != "Asia/Tokyo" || req.Proxy != nil {
		t.Fatalf("applied request %+v", req)
	}
	req.Profile.Name = "changed"
	if id.Profile.Name == "changed" {
		t.Fatal("Apply exposed the identity's profile for mutation")
	}
}

func TestAcquireRotatesAmongEquals(t *testing.T) {
	p, _ := newTestPool(t, Config{Size: 3})
	seen := map[string]int{}
	for range 6 {
		id, _ := p.Acquire(context.Background())
		seen[id.ID]++
	}
	for id, n := range seen {
		if n != 2 {
			t.Fatalf("%s used %d times; least-recently-used rotation broken: %v", id, n, seen)
		}
	}
}

func TestAcquirePrefersHealthier(t *testing.T) {
	p, _ := newTestPool(t, Config{Size: 2})
	ctx := context.Background()
	a, _ := p.Acquire(ctx)
	p.Report(a, detect.Empty) // a drops below b
	for range 3 {
		if id, _ := p.Acquire(ctx); id == a {
			t.Fatal("the weaker identity was preferred")
		}
	}
}

func TestBlocksCoolDownThenRetire(t *testing.T) {
	p, c := newTestPool(t, Config{Cooldown: time.Minute, MaxStrikes: 3})
	ctx := context.Background()
	id, _ := p.Acquire(ctx)
	start := c.Now()

	p.Report(id, detect.Blocked)
	h := p.Health()[0]
	if h.Strikes != 1 || !h.CoolingUntil.Equal(start.Add(time.Minute)) || h.Score > 0.67 {
		t.Fatalf("after one block: %+v", h)
	}
	// The only identity is cooling, so Acquire waits out the cooldown.
	got, err := p.Acquire(ctx)
	if err != nil || got != id {
		t.Fatalf("acquire after cooldown: %v %v", got, err)
	}
	if !c.Now().Equal(start.Add(time.Minute)) {
		t.Fatalf("waited until %v", c.Now())
	}

	p.Report(id, detect.Captcha)
	if h := p.Health()[0]; h.Strikes != 2 || !h.CoolingUntil.Equal(c.Now().Add(2*time.Minute)) {
		t.Fatalf("second strike should double the cooldown: %+v", h)
	}
	p.Report(id, detect.Blocked)
	if h := p.Health()[0]; !h.Retired {
		t.Fatalf("third strike did not retire: %+v", h)
	}
	if _, err := p.Acquire(ctx); !errors.Is(err, ErrExhausted) {
		t.Fatalf("acquire from a retired pool: %v", err)
	}
}

func TestSuccessClearsStrikes(t *testing.T) {
	p, _ := newTestPool(t, Config{MaxStrikes: 2})
	id, _ := p.Acquire(context.Background())
	p.Report(id, detect.Blocked)
	p.Report(id, detect.OK)
	p.Report(id, detect.Blocked)
	if h := p.Health()[0]; h.Retired || h.Strikes != 1 {
		t.Fatalf("a success between blocks should reset the count: %+v", h)
	}
}

func TestCooldownIsCapped(t *testing.T) {
	p, c := newTestPool(t, Config{Cooldown: time.Hour, MaxCooldown: 90 * time.Minute, MaxStrikes: 100})
	id, _ := p.Acquire(context.Background())
	for range 2 {
		p.Report(id, detect.Blocked)
	}
	if h := p.Health()[0]; !h.CoolingUntil.Equal(c.Now().Add(90 * time.Minute)) {
		t.Fatalf("cooldown not capped: %v", h.CoolingUntil.Sub(c.Now()))
	}
	for range 70 { // the shift overflows; the cap still holds
		p.Report(id, detect.Blocked)
	}
	if h := p.Health()[0]; !h.CoolingUntil.Equal(c.Now().Add(90 * time.Minute)) {
		t.Fatalf("overflowed cooldown: %v", h.CoolingUntil.Sub(c.Now()))
	}
}

func TestScoreBounds(t *testing.T) {
	p, _ := newTestPool(t, Config{MaxStrikes: 1000})
	id, _ := p.Acquire(context.Background())
	for range 5 {
		p.Report(id, detect.OK)
	}
	if s := p.Health()[0].Score; s != 1 {
		t.Fatalf("score above 1: %v", s)
	}
	for range 30 {
		p.Report(id, detect.Empty)
		p.Report(id, detect.Captcha)
		p.ReportError(id)
	}
	if s := p.Health()[0].Score; s != 0 {
		t.Fatalf("score below 0: %v", s)
	}
	p.Report(id, detect.Outcome(77)) // unknown outcomes change nothing
	if s := p.Health()[0].Score; s != 0 {
		t.Fatalf("unknown outcome moved the score: %v", s)
	}
}

func TestReportErrorHasNoStrike(t *testing.T) {
	p, _ := newTestPool(t, Config{})
	id, _ := p.Acquire(context.Background())
	p.ReportError(id)
	if h := p.Health()[0]; h.Strikes != 0 || h.Score != 0.95 || !h.CoolingUntil.IsZero() || h.Uses != 1 {
		t.Fatalf("after an error: %+v", h)
	}
}

func TestForeignIdentitiesAreIgnored(t *testing.T) {
	p, _ := newTestPool(t, Config{})
	other, _ := newTestPool(t, Config{})
	stranger, _ := other.Acquire(context.Background())
	p.Report(stranger, detect.Blocked)
	p.ReportError(stranger)
	p.Report(nil, detect.Blocked)
	if h := p.Health()[0]; h.Strikes != 0 || h.Score != 1 {
		t.Fatalf("foreign report changed this pool: %+v", h)
	}
}

func TestAcquireHonorsContextWhileCooling(t *testing.T) {
	p, err := NewPool(Config{Cooldown: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := p.Acquire(context.Background())
	p.Report(id, detect.Blocked)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestAcquireWaitsForTheEarliestCooldown(t *testing.T) {
	p, c := newTestPool(t, Config{Size: 2, Cooldown: time.Minute, MaxStrikes: 10})
	ctx := context.Background()
	a, _ := p.Acquire(ctx)
	b, _ := p.Acquire(ctx)
	p.Report(a, detect.Blocked)
	p.Report(a, detect.Blocked) // a cools for 2m
	p.Report(b, detect.Blocked) // b cools for 1m
	start := c.Now()
	got, _ := p.Acquire(ctx)
	if got != b || !c.Now().Equal(start.Add(time.Minute)) {
		t.Fatalf("got %s at +%v", got.ID, c.Now().Sub(start))
	}
}

func TestConcurrentUse(t *testing.T) {
	p, err := NewPool(Config{Size: 4, MaxStrikes: 1000, Cooldown: time.Nanosecond, MaxCooldown: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for range 50 {
				id, err := p.Acquire(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				p.Report(id, detect.Outcome(i%4))
				p.ReportError(id)
				_ = p.Health()
			}
		})
	}
	wg.Wait()
}
