package pace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/pigfox/forage/detect"
)

func TestLimiterPerHost(t *testing.T) {
	l := NewLimiter(1000, 0) // burst raised to 1
	ctx := context.Background()
	start := time.Now()
	for range 5 {
		if err := l.Wait(ctx, "Fast.example"); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) > time.Second {
		t.Fatal("a fast host was throttled")
	}

	l.SetHost("SLOW.example", 0.001, 1)
	if err := l.Wait(ctx, "slow.example"); err != nil {
		t.Fatalf("first token: %v", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := l.Wait(short, "slow.example"); err == nil {
		t.Fatal("second request to a throttled host was not held back")
	}
	// Other hosts are unaffected by a slow one.
	if err := l.Wait(ctx, "other.example"); err != nil {
		t.Fatal(err)
	}
}

func TestBackoffDelay(t *testing.T) {
	half := func() float64 { return 0.5 } // the midpoint: no jitter effect
	b := Backoff{Base: 100 * time.Millisecond, Max: time.Second, Factor: 2, Jitter: 0.5, Rand: half}
	for attempt, want := range map[int]time.Duration{
		-1: 100 * time.Millisecond, 0: 100 * time.Millisecond, 1: 200 * time.Millisecond,
		3: 800 * time.Millisecond, 4: time.Second, 20: time.Second,
	} {
		if got := b.Delay(attempt); got != want {
			t.Errorf("Delay(%d) = %v, want %v", attempt, got, want)
		}
	}

	low := Backoff{Base: 100 * time.Millisecond, Jitter: 0.5, Rand: func() float64 { return 0 }}
	if got := low.Delay(0); got != 50*time.Millisecond {
		t.Errorf("low jitter: %v", got)
	}
	high := Backoff{Base: 100 * time.Millisecond, Max: 120 * time.Millisecond, Jitter: 2, Rand: func() float64 { return 0.99 }}
	if got := high.Delay(0); got != 120*time.Millisecond {
		t.Errorf("jitter above the cap: %v", got)
	}
	none := Backoff{Base: 100 * time.Millisecond, Jitter: -1, Rand: func() float64 { return 0.99 }}
	if got := none.Delay(1); got != 200*time.Millisecond {
		t.Errorf("jitter disabled: %v", got)
	}
	var zero Backoff
	for range 100 {
		if d := zero.Delay(0); d < 250*time.Millisecond || d > 750*time.Millisecond {
			t.Fatalf("default backoff out of range: %v", d)
		}
	}
	if d := (Backoff{Factor: 0.5, Rand: half}).Delay(2); d != 2*time.Second {
		t.Errorf("factor below 1 should fall back to 2: %v", d)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"", 0, false},
		{"120", 2 * time.Minute, true},
		{"-5", 0, false},
		{"soon", 0, false},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second, true},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.value != "" {
			h.Set("Retry-After", tc.value)
		}
		got, ok := RetryAfter(h, now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%q: %v %v, want %v %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPolicyShouldRetry(t *testing.T) {
	var p Policy
	cases := []struct {
		name    string
		status  int
		outcome detect.Outcome
		err     error
		want    bool
	}{
		{"network error", 0, detect.OK, errors.New("connection reset"), true},
		{"canceled", 0, detect.OK, fmt.Errorf("wrapped: %w", context.Canceled), false},
		{"deadline of one attempt", 0, detect.OK, context.DeadlineExceeded, true},
		{"429 detected as a block", 429, detect.Blocked, nil, false},
		{"429 a custom detector let through", 429, detect.OK, nil, true},
		{"500 detected as a block", 500, detect.Blocked, nil, false},
		{"500", 500, detect.OK, nil, true},
		{"503", 503, detect.OK, nil, true},
		{"404", 404, detect.OK, nil, false},
		{"404 even if it looks blocked", 404, detect.Blocked, nil, false},
		{"blocked 200", 200, detect.Blocked, nil, false},
		{"captcha", 200, detect.Captcha, nil, false},
		{"403", 403, detect.Blocked, nil, false},
		{"ok", 200, detect.OK, nil, false},
		{"empty", 200, detect.Empty, nil, false},
		{"400", 400, detect.OK, nil, false},
	}
	for _, tc := range cases {
		if got := p.ShouldRetry(tc.status, tc.outcome, tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPolicyAttemptsAndWait(t *testing.T) {
	if (Policy{}).Attempts() != 3 || (Policy{MaxAttempts: 7}).Attempts() != 7 {
		t.Fatal("attempts")
	}
	now := time.Now()
	p := Policy{Backoff: Backoff{Base: time.Second, Jitter: -1}}
	h := http.Header{}
	if got := p.Wait(0, h, now); got != time.Second {
		t.Errorf("no Retry-After: %v", got)
	}
	h.Set("Retry-After", "0")
	if got := p.Wait(0, h, now); got != time.Second {
		t.Errorf("shorter Retry-After: %v", got)
	}
	h.Set("Retry-After", "10")
	if got := p.Wait(0, h, now); got != 10*time.Second {
		t.Errorf("longer Retry-After: %v", got)
	}
	h.Set("Retry-After", "3600")
	if got := p.Wait(0, h, now); got != time.Minute {
		t.Errorf("Retry-After over the default cap: %v", got)
	}
	p.MaxRetryAfter = 5 * time.Second
	if got := p.Wait(0, h, now); got != 5*time.Second {
		t.Errorf("Retry-After over a set cap: %v", got)
	}
}

func TestSleep(t *testing.T) {
	ctx := context.Background()
	if err := Sleep(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := Sleep(ctx, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if err := Sleep(done, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sleep: %v", err)
	}
	if err := Sleep(done, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("zero sleep on a canceled context: %v", err)
	}
}
