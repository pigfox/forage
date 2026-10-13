package metrics

import (
	"reflect"
	"sync"
	"testing"
)

func TestKindString(t *testing.T) {
	for k, want := range map[Kind]string{Request: "request", Block: "block", Captcha: "captcha", ParseFailure: "parse_failure", Kind(9): "unknown"} {
		if k.String() != want {
			t.Errorf("%d: %q, want %q", k, k.String(), want)
		}
	}
}

func TestNop(t *testing.T) {
	var h Hook = Nop{}
	h.Record(Event{Kind: Request, Host: "a"}) // must not panic
}

func TestMemoryCountsPerHostAndIdentity(t *testing.T) {
	var m Memory // the zero value works
	events := []Event{
		{Request, "a.com", "id-1"},
		{Request, "a.com", "id-2"},
		{Block, "a.com", "id-1"},
		{Captcha, "b.com", "id-2"},
		{ParseFailure, "b.com", ""},
		{Kind(99), "c.com", ""}, // unknown kinds register the host and count nothing
	}
	for _, e := range events {
		m.Record(e)
	}
	if got, want := m.Host("a.com"), (Counts{Requests: 2, Blocks: 1}); got != want {
		t.Errorf("a.com: %+v, want %+v", got, want)
	}
	if got, want := m.Host("b.com"), (Counts{Captchas: 1, ParseFailures: 1}); got != want {
		t.Errorf("b.com: %+v, want %+v", got, want)
	}
	if got, want := m.Identity("id-1"), (Counts{Requests: 1, Blocks: 1}); got != want {
		t.Errorf("id-1: %+v, want %+v", got, want)
	}
	if got := m.Host("nowhere"); got != (Counts{}) {
		t.Errorf("unknown host: %+v", got)
	}
	if got := m.Identity("nobody"); got != (Counts{}) {
		t.Errorf("unknown identity: %+v", got)
	}
	if got, want := m.Hosts(), []string{"a.com", "b.com", "c.com"}; !reflect.DeepEqual(got, want) {
		t.Errorf("hosts %v", got)
	}
	if got, want := m.Identities(), []string{"id-1", "id-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("identities %v", got)
	}
	if got, want := m.Total(), (Counts{Requests: 2, Blocks: 1, Captchas: 1, ParseFailures: 1}); got != want {
		t.Errorf("total %+v", got)
	}
}

func TestMemoryConcurrent(t *testing.T) {
	m := NewMemory()
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 100 {
				m.Record(Event{Kind: Request, Host: "h", Identity: "i"})
			}
		})
	}
	wg.Wait()
	if got := m.Host("h").Requests; got != 5000 {
		t.Fatalf("requests %d", got)
	}
}
