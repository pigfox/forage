package queue

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is the part of pgx the Postgres queue uses. *pgxpool.Pool, *pgx.Conn
// and pgx.Tx all satisfy it.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// PostgresOptions tune a Postgres queue.
type PostgresOptions struct {
	Options
	// Table holds the jobs. Default "forage_jobs". Several queues can
	// share a database by using different tables.
	Table string
}

// Postgres is a Queue stored in a Postgres table. Time is the database's
// clock, so workers on machines with skewed clocks still agree on leases.
type Postgres struct {
	db    DB
	opts  Options
	table string // sanitized, ready to splice into SQL
	index string
}

var tableName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,50}$`)

// NewPostgres returns a queue over db. It does not touch the database; call
// Migrate once to create the table.
func NewPostgres(db DB, opts PostgresOptions) (*Postgres, error) {
	if opts.Table == "" {
		opts.Table = "forage_jobs"
	}
	if !tableName.MatchString(opts.Table) {
		return nil, fmt.Errorf("queue: table name %q must be lowercase letters, digits and underscores", opts.Table)
	}
	return &Postgres{
		db:    db,
		opts:  opts.withDefaults(),
		table: pgx.Identifier{opts.Table}.Sanitize(),
		index: pgx.Identifier{opts.Table + "_ready"}.Sanitize(),
	}, nil
}

// Migrate creates the table and its index if they do not exist.
func (q *Postgres) Migrate(ctx context.Context) error {
	ddl := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %[1]s (
	id           bigserial PRIMARY KEY,
	url          text        NOT NULL,
	payload      bytea,
	state        text        NOT NULL DEFAULT 'pending'
	             CHECK (state IN ('pending', 'running', 'done', 'dead')),
	attempts     integer     NOT NULL DEFAULT 0,
	max_attempts integer     NOT NULL CHECK (max_attempts > 0),
	last_error   text,
	run_at       timestamptz NOT NULL DEFAULT now(),
	locked_until timestamptz,
	created_at   timestamptz NOT NULL DEFAULT now(),
	updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS %[2]s ON %[1]s (run_at, id) WHERE state IN ('pending', 'running');`,
		q.table, q.index)
	if _, err := q.db.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("queue: migrate: %w", err)
	}
	return nil
}

const jobColumns = `id, url, payload, state, attempts, max_attempts, coalesce(last_error, ''), run_at, created_at`

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var state string
	err := row.Scan(&j.ID, &j.URL, &j.Payload, &state, &j.Attempts, &j.MaxAttempts, &j.LastError, &j.RunAt, &j.CreatedAt)
	j.State = State(state)
	return j, err
}

// Enqueue implements Queue.
func (q *Postgres) Enqueue(ctx context.Context, j Job) (int64, error) {
	if j.URL == "" {
		return 0, ErrNoURL
	}
	maxAttempts := j.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = q.opts.MaxAttempts
	}
	var runAt any
	if !j.RunAt.IsZero() {
		runAt = j.RunAt
	}
	var id int64
	err := q.db.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (url, payload, max_attempts, run_at)
		 VALUES ($1, $2, $3, coalesce($4::timestamptz, now())) RETURNING id`, q.table),
		j.URL, j.Payload, maxAttempts, runAt).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("queue: enqueue: %w", err)
	}
	return id, nil
}

// Dequeue implements Queue. A job whose lease expired on its last attempt
// is moved to dead on the way.
func (q *Postgres) Dequeue(ctx context.Context) (*Job, error) {
	j, err := scanJob(q.db.QueryRow(ctx, fmt.Sprintf(`
WITH expired AS (
	UPDATE %[1]s SET state = 'dead', last_error = 'lease expired on the last attempt',
	       locked_until = NULL, updated_at = now()
	WHERE state = 'running' AND locked_until <= now() AND attempts >= max_attempts
)
UPDATE %[1]s SET state = 'running', attempts = attempts + 1,
       locked_until = now() + make_interval(secs => $1), updated_at = now()
WHERE id = (
	SELECT id FROM %[1]s
	WHERE (state = 'pending' AND run_at <= now())
	   OR (state = 'running' AND locked_until <= now() AND attempts < max_attempts)
	ORDER BY run_at, id
	FOR UPDATE SKIP LOCKED
	LIMIT 1
)
RETURNING `+jobColumns, q.table), q.opts.Lease.Seconds()))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrEmpty
	}
	if err != nil {
		return nil, fmt.Errorf("queue: dequeue: %w", err)
	}
	return &j, nil
}

// Complete implements Queue.
func (q *Postgres) Complete(ctx context.Context, j *Job) error {
	tag, err := q.db.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET state = 'done', locked_until = NULL, updated_at = now()
		 WHERE id = $1 AND state = 'running' AND attempts = $2`, q.table),
		j.ID, j.Attempts)
	if err != nil {
		return fmt.Errorf("queue: complete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	j.State = Done
	return nil
}

// Fail implements Queue.
func (q *Postgres) Fail(ctx context.Context, j *Job, cause error, delay time.Duration) (bool, error) {
	var state string
	var runAt time.Time
	msg := errorText(cause)
	err := q.db.QueryRow(ctx, fmt.Sprintf(`
UPDATE %s SET last_error = $3, locked_until = NULL, updated_at = now(),
       state  = CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'pending' END,
       run_at = CASE WHEN attempts >= max_attempts THEN run_at
                     ELSE now() + make_interval(secs => $4) END
WHERE id = $1 AND state = 'running' AND attempts = $2
RETURNING state, run_at`, q.table),
		j.ID, j.Attempts, msg, max(delay, 0).Seconds()).Scan(&state, &runAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLeaseLost
	}
	if err != nil {
		return false, fmt.Errorf("queue: fail: %w", err)
	}
	j.State, j.LastError, j.RunAt = State(state), msg, runAt
	return j.State == Dead, nil
}

// DeadLetters implements Queue.
func (q *Postgres) DeadLetters(ctx context.Context, limit int) ([]Job, error) {
	var lim any
	if limit > 0 {
		lim = limit
	}
	rows, err := q.db.Query(ctx, fmt.Sprintf(
		`SELECT %s FROM %s WHERE state = 'dead' ORDER BY id LIMIT $1`, jobColumns, q.table), lim)
	var jobs []Job
	if err == nil {
		jobs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) { return scanJob(r) })
	}
	if err != nil {
		return nil, fmt.Errorf("queue: dead letters: %w", err)
	}
	return jobs, nil
}

// Stats implements Queue.
func (q *Postgres) Stats(ctx context.Context) (Stats, error) {
	type stateCount struct {
		State string
		N     int
	}
	rows, err := q.db.Query(ctx, fmt.Sprintf(`SELECT state, count(*)::int FROM %s GROUP BY state`, q.table))
	var counts []stateCount
	if err == nil {
		counts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[stateCount])
	}
	if err != nil {
		return Stats{}, fmt.Errorf("queue: stats: %w", err)
	}
	var s Stats
	for _, c := range counts {
		switch State(c.State) {
		case Pending:
			s.Pending = c.N
		case Running:
			s.Running = c.N
		case Done:
			s.Done = c.N
		case Dead:
			s.Dead = c.N
		}
	}
	return s, nil
}
