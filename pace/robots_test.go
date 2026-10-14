package pace

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pigfox/forage/fetch"
)

// robotsSite serves the given robots.txt status and body and counts how
// often it is asked.
func robotsSite(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const rules = `User-agent: *
Disallow: /private
Allow: /private/ok

User-agent: forage
Disallow: /no-forage
`

func TestRobotsRules(t *testing.T) {
	srv, hits := robotsSite(t, 200, rules)
	r := NewRobots(fetch.New(fetch.Options{}), 0)
	ctx := context.Background()
	cases := []struct {
		path, agent string
		want        bool
	}{
		{"/", "forage", true},
		{"", "otherbot", true},
		{"/private/x", "otherbot", false},
		{"/private/ok", "otherbot", true},
		{"/no-forage?a=1", "forage", false},
		{"/private/x", "forage", true}, // forage has its own group
	}
	for _, tc := range cases {
		got, err := r.Allowed(ctx, srv.URL+tc.path, tc.agent, fetch.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s as %s: %v, want %v", tc.path, tc.agent, got, tc.want)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("robots.txt fetched %d times, want 1 (cached)", hits.Load())
	}
}

func TestRobotsCacheExpires(t *testing.T) {
	srv, hits := robotsSite(t, 200, rules)
	r := NewRobots(fetch.New(fetch.Options{}), time.Minute)
	now := time.Now()
	r.now = func() time.Time { return now }
	ctx := context.Background()
	_, _ = r.Allowed(ctx, srv.URL+"/", "x", fetch.Request{})
	now = now.Add(2 * time.Minute)
	_, _ = r.Allowed(ctx, srv.URL+"/", "x", fetch.Request{})
	if hits.Load() != 2 {
		t.Fatalf("fetched %d times, want 2 after expiry", hits.Load())
	}
}

func TestRobotsStatusHandling(t *testing.T) {
	ctx := context.Background()
	f := fetch.New(fetch.Options{MaxRedirects: -1})
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"missing file allows", 404, "", true},
		{"forbidden file allows", 403, "", true},
		{"server error disallows", 503, "", false},
		{"unexpected status allows", 302, "", true},
		{"unparseable file allows", 200, "User-agent: *\nCrawl-delay: soon\nDisallow: /", true},
	}
	for _, tc := range cases {
		srv, _ := robotsSite(t, tc.status, tc.body)
		got, err := NewRobots(f, 0).Allowed(ctx, srv.URL+"/page", "forage", fetch.Request{})
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestRobotsUsesTheBaseRequest(t *testing.T) {
	var ua atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua.Store(r.UserAgent() + "|" + r.Method)
		_, _ = w.Write([]byte(rules))
	}))
	defer srv.Close()
	r := NewRobots(fetch.New(fetch.Options{}), 0)
	profile := fetch.DefaultProfile.WithUserAgent("examplebot/1.0")
	base := fetch.Request{Profile: &profile, Method: http.MethodPost, Body: []byte("x")}
	if _, err := r.Allowed(context.Background(), srv.URL+"/", "x", base); err != nil {
		t.Fatal(err)
	}
	if got := ua.Load().(string); got != "examplebot/1.0|GET" {
		t.Fatalf("robots request went out as %q", got)
	}
}

type failingFetcher struct{}

func (failingFetcher) Fetch(context.Context, fetch.Request) (*fetch.Response, error) {
	return nil, errors.New("network down")
}

func TestRobotsErrors(t *testing.T) {
	r := NewRobots(failingFetcher{}, 0)
	ctx := context.Background()
	if _, err := r.Allowed(ctx, "https://example.com/", "x", fetch.Request{}); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("fetch error: %v", err)
	}
	if len(r.cache) != 0 {
		t.Fatal("a failed fetch was cached")
	}
	if _, err := r.Allowed(ctx, "http://[::1", "x", fetch.Request{}); err == nil {
		t.Fatal("bad URL accepted")
	}
	if _, err := r.Allowed(ctx, "mailto:a@b.c", "x", fetch.Request{}); err == nil {
		t.Fatal("non-http URL accepted")
	}
}
