package queue

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// lease is short so expiry can be tested in real time against both
// implementations; Postgres keeps time on the server's clock.
const lease = 300 * time.Millisecond

type factory func(t *testing.T, opts Options) Queue

// conformance runs the same behavior checks against any Queue.
func conformance(t *testing.T, newQueue factory) {
	ctx := context.Background()

	t.Run("enqueue dequeue complete", func(t *testing.T) {
		q := newQueue(t, Options{Lease: lease})
		id, err := q.Enqueue(ctx, Job{URL: "https://a.example/", Payload: []byte("p")})
		if err != nil {
			t.Fatal(err)
		}
		j, err := q.Dequeue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if j.ID != id || j.URL != "https://a.example/" || !bytes.Equal(j.Payload, []byte("p")) ||
			j.State != Running || j.Attempts != 1 || j.MaxAttempts != 5 || j.CreatedAt.IsZero() {
			t.Fatalf("dequeued %+v", j)
		}
		if s, _ := q.Stats(ctx); s != (Stats{Running: 1}) {
			t.Fatalf("stats while running: %+v", s)
		}
		if _, err := q.Dequeue(ctx); !errors.Is(err, ErrEmpty) {
			t.Fatalf("second dequeue: %v", err)
		}
		if err := q.Complete(ctx, j); err != nil || j.State != Done {
			t.Fatalf("complete: %v, state %s", err, j.State)
		}
		if err := q.Complete(ctx, j); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("second complete: %v", err)
		}
		if _, err := q.Fail(ctx, j, nil, 0); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("fail after complete: %v", err)
		}
		if s, _ := q.Stats(ctx); s != (Stats{Done: 1}) {
			t.Fatalf("stats after complete: %+v", s)
		}
	})

	t.Run("rejects a job without a URL", func(t *testing.T) {
		q := newQueue(t, Options{})
		if _, err := q.Enqueue(ctx, Job{}); !errors.Is(err, ErrNoURL) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("orders by run time and holds future jobs", func(t *testing.T) {
		q := newQueue(t, Options{})
		now := time.Now()
		_, _ = q.Enqueue(ctx, Job{URL: "later", RunAt: now.Add(-time.Minute)})
		_, _ = q.Enqueue(ctx, Job{URL: "first", RunAt: now.Add(-time.Hour)})
		_, _ = q.Enqueue(ctx, Job{URL: "future", RunAt: now.Add(time.Hour)})
		_, _ = q.Enqueue(ctx, Job{URL: "tie-a", RunAt: now.Add(-time.Minute)})
		var got []string
		for {
			j, err := q.Dequeue(ctx)
			if errors.Is(err, ErrEmpty) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, j.URL)
		}
		want := []string{"first", "later", "tie-a"}
		if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("order %v, want %v", got, want)
		}
		if s, _ := q.Stats(ctx); s.Pending != 1 {
			t.Fatalf("future job is not pending: %+v", s)
		}
	})

	t.Run("retries then dead-letters", func(t *testing.T) {
		q := newQueue(t, Options{})
		_, _ = q.Enqueue(ctx, Job{URL: "flaky", MaxAttempts: 2})
		j, _ := q.Dequeue(ctx)
		dead, err := q.Fail(ctx, j, errors.New("503 from origin"), time.Hour)
		if err != nil || dead || j.State != Pending || j.LastError != "503 from origin" || time.Until(j.RunAt) < 50*time.Minute {
			t.Fatalf("first failure: dead=%v err=%v job=%+v", dead, err, j)
		}
		if _, err := q.Dequeue(ctx); !errors.Is(err, ErrEmpty) {
			t.Fatalf("job ran before its delay: %v", err)
		}

		_, _ = q.Enqueue(ctx, Job{URL: "doomed", MaxAttempts: 2})
		for attempt := 1; attempt <= 2; attempt++ {
			j, err := q.Dequeue(ctx)
			if err != nil {
				t.Fatalf("attempt %d: %v", attempt, err)
			}
			if j.URL != "doomed" || j.Attempts != attempt {
				t.Fatalf("attempt %d leased %+v", attempt, j)
			}
			dead, err := q.Fail(ctx, j, nil, -time.Second) // negative delay means now
			if err != nil || dead != (attempt == 2) {
				t.Fatalf("attempt %d: dead=%v err=%v", attempt, dead, err)
			}
		}
		letters, err := q.DeadLetters(ctx, 0)
		if err != nil || len(letters) != 1 || letters[0].URL != "doomed" || letters[0].LastError != "failed" ||
			letters[0].State != Dead || letters[0].Attempts != 2 {
			t.Fatalf("dead letters %+v, %v", letters, err)
		}
		if s, _ := q.Stats(ctx); s != (Stats{Pending: 1, Dead: 1}) {
			t.Fatalf("stats %+v", s)
		}
	})

	t.Run("dead letters respect the limit", func(t *testing.T) {
		q := newQueue(t, Options{MaxAttempts: 1})
		for _, u := range []string{"a", "b", "c"} {
			_, _ = q.Enqueue(ctx, Job{URL: u})
			j, _ := q.Dequeue(ctx)
			_, _ = q.Fail(ctx, j, errors.New("x"), 0)
		}
		letters, err := q.DeadLetters(ctx, 2)
		if err != nil || len(letters) != 2 || letters[0].URL != "a" || letters[1].URL != "b" {
			t.Fatalf("got %+v, %v", letters, err)
		}
	})

	t.Run("an expired lease is handed to another worker", func(t *testing.T) {
		q := newQueue(t, Options{Lease: lease})
		_, _ = q.Enqueue(ctx, Job{URL: "slow"})
		stalled, _ := q.Dequeue(ctx)
		time.Sleep(lease + 150*time.Millisecond)
		fresh, err := q.Dequeue(ctx)
		if err != nil || fresh.ID != stalled.ID || fresh.Attempts != 2 {
			t.Fatalf("re-lease: %+v, %v", fresh, err)
		}
		if err := q.Complete(ctx, stalled); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stalled worker completed: %v", err)
		}
		if _, err := q.Fail(ctx, stalled, nil, 0); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stalled worker failed the job: %v", err)
		}
		if err := q.Complete(ctx, fresh); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a lease that expires on the last attempt is dead", func(t *testing.T) {
		q := newQueue(t, Options{Lease: lease, MaxAttempts: 1})
		_, _ = q.Enqueue(ctx, Job{URL: "crashy"})
		if _, err := q.Dequeue(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(lease + 150*time.Millisecond)
		if _, err := q.Dequeue(ctx); !errors.Is(err, ErrEmpty) {
			t.Fatalf("got %v", err)
		}
		letters, _ := q.DeadLetters(ctx, 10)
		if len(letters) != 1 || letters[0].LastError != "lease expired on the last attempt" {
			t.Fatalf("dead letters %+v", letters)
		}
	})

	t.Run("concurrent workers lease each job once", func(t *testing.T) {
		q := newQueue(t, Options{})
		const n = 60
		for range n {
			if _, err := q.Enqueue(ctx, Job{URL: "job"}); err != nil {
				t.Fatal(err)
			}
		}
		var mu sync.Mutex
		seen := map[int64]int{}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for {
					j, err := q.Dequeue(ctx)
					if errors.Is(err, ErrEmpty) {
						return
					}
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					seen[j.ID]++
					mu.Unlock()
					if err := q.Complete(ctx, j); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		if len(seen) != n {
			t.Fatalf("%d distinct jobs leased, want %d", len(seen), n)
		}
		for id, c := range seen {
			if c != 1 {
				t.Fatalf("job %d leased %d times", id, c)
			}
		}
	})
}

func TestMemoryConformance(t *testing.T) {
	conformance(t, func(_ *testing.T, opts Options) Queue { return NewMemory(opts) })
}

func TestOptionsDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	if o.MaxAttempts != 5 || o.Lease != 5*time.Minute {
		t.Fatalf("defaults %+v", o)
	}
	o = Options{MaxAttempts: 2, Lease: time.Second}.withDefaults()
	if o.MaxAttempts != 2 || o.Lease != time.Second {
		t.Fatalf("explicit %+v", o)
	}
}

func TestMemoryCopiesPayloads(t *testing.T) {
	q := NewMemory(Options{})
	ctx := context.Background()
	payload := []byte("abc")
	_, _ = q.Enqueue(ctx, Job{URL: "u", Payload: payload})
	payload[0] = 'X'
	j, _ := q.Dequeue(ctx)
	if string(j.Payload) != "abc" {
		t.Fatalf("enqueue kept the caller's slice: %q", j.Payload)
	}
}
