package queue

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// testPool connects to the throwaway Postgres that scripts/test.sh starts.
// Without FORAGE_TEST_PG_DSN, or under -short, the Postgres tests skip.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("Postgres tests need Docker; skipped under -short")
	}
	dsn := os.Getenv("FORAGE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("FORAGE_TEST_PG_DSN is not set; scripts/test.sh starts a Postgres and sets it")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// uniqueTable names a table no other run, or other test, will use: the
// nonce is wall-clock nanoseconds, not a process counter, so two runs
// against one database cannot collide.
func uniqueTable(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("forage_test_%d", time.Now().UnixNano())
}

func newPostgresQueue(t *testing.T, pool *pgxpool.Pool, opts Options) *Postgres {
	t.Helper()
	table := uniqueTable(t)
	q, err := NewPostgres(pool, PostgresOptions{Options: opts, Table: table})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := q.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(ctx); err != nil {
		t.Fatalf("Migrate is not idempotent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+q.table)
	})
	return q
}

func TestPostgresConformance(t *testing.T) {
	pool := testPool(t)
	conformance(t, func(t *testing.T, opts Options) Queue { return newPostgresQueue(t, pool, opts) })
}

func TestNewPostgresTableNames(t *testing.T) {
	q, err := NewPostgres(nil, PostgresOptions{})
	if err != nil || q.table != `"forage_jobs"` || q.index != `"forage_jobs_ready"` {
		t.Fatalf("default table: %v %v", q, err)
	}
	for _, bad := range []string{"Jobs", "1jobs", "jobs; drop table x", `"jobs"`, strings.Repeat("a", 60)} {
		if _, err := NewPostgres(nil, PostgresOptions{Table: bad}); err == nil {
			t.Errorf("table name %q accepted", bad)
		}
	}
}

func TestPostgresErrorsAreWrapped(t *testing.T) {
	pool := testPool(t)
	q := newPostgresQueue(t, pool, Options{})
	ctx := context.Background()
	_, _ = q.Enqueue(ctx, Job{URL: "u"})
	j, _ := q.Dequeue(ctx)

	closed, err := pgxpool.New(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	bad, _ := NewPostgres(closed, PostgresOptions{Table: strings.Trim(q.table, `"`)})

	checks := map[string]error{
		"migrate":  bad.Migrate(ctx),
		"complete": bad.Complete(ctx, j),
	}
	_, checks["enqueue"] = bad.Enqueue(ctx, Job{URL: "u"})
	_, checks["dequeue"] = bad.Dequeue(ctx)
	_, checks["fail"] = bad.Fail(ctx, j, nil, 0)
	_, checks["dead letters"] = bad.DeadLetters(ctx, 1)
	_, checks["stats"] = bad.Stats(ctx)
	for name, err := range checks {
		if err == nil || !strings.HasPrefix(err.Error(), "queue: ") {
			t.Errorf("%s on a closed pool: %v", name, err)
		}
	}
}
