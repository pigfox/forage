// Package queue holds scrape jobs: a URL and an optional payload, leased to
// one worker at a time, retried on failure, and moved to a dead-letter
// state after too many attempts.
//
// Memory keeps jobs in the process; Postgres keeps them in a table and lets
// many workers on many machines share it, using FOR UPDATE SKIP LOCKED so
// no two workers lease the same job. Both implement Queue and behave the
// same way.
//
// A lease is identified by the job's attempt count. If a worker stalls past
// its lease, the job is handed to another worker with a higher attempt
// count, and the stalled worker's Complete or Fail is refused with
// ErrLeaseLost instead of overwriting the new worker's result.
package queue

import (
	"context"
	"errors"
	"time"
)

// State is where a job is in its life.
type State string

// The states.
const (
	Pending State = "pending"
	Running State = "running"
	Done    State = "done"
	Dead    State = "dead"
)

// Job is one unit of work.
type Job struct {
	ID          int64
	URL         string
	Payload     []byte
	State       State
	Attempts    int // leases so far, including the current one
	MaxAttempts int
	LastError   string
	RunAt       time.Time // not leased before this time
	CreatedAt   time.Time
}

// Stats counts jobs by state.
type Stats struct {
	Pending, Running, Done, Dead int
}

// Queue is a job queue. Implementations are safe for concurrent use.
type Queue interface {
	// Enqueue adds a job and returns its ID. Only URL is read from the
	// job, plus MaxAttempts (zero for the queue's default) and RunAt (zero
	// for now) and Payload.
	Enqueue(ctx context.Context, j Job) (int64, error)
	// Dequeue leases the next ready job, or returns ErrEmpty.
	Dequeue(ctx context.Context) (*Job, error)
	// Complete marks a leased job done.
	Complete(ctx context.Context, j *Job) error
	// Fail records a failed attempt. The job runs again after delay unless
	// it has used all its attempts, in which case it is dead and Fail
	// reports dead = true.
	Fail(ctx context.Context, j *Job, cause error, delay time.Duration) (dead bool, err error)
	// DeadLetters returns up to limit dead jobs, oldest first.
	DeadLetters(ctx context.Context, limit int) ([]Job, error)
	// Stats counts jobs by state.
	Stats(ctx context.Context) (Stats, error)
}

// Errors returned by both implementations.
var (
	ErrEmpty     = errors.New("queue: no job is ready")
	ErrLeaseLost = errors.New("queue: job is not leased to this caller")
	ErrNoURL     = errors.New("queue: job has no URL")
)

// Options tune a queue. The zero value is usable.
type Options struct {
	// MaxAttempts is the default for jobs that set none. Default 5.
	MaxAttempts int
	// Lease is how long a dequeued job stays leased before another worker
	// may take it. Default 5 minutes.
	Lease time.Duration
}

func (o Options) withDefaults() Options {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 5
	}
	if o.Lease <= 0 {
		o.Lease = 5 * time.Minute
	}
	return o
}

func errorText(cause error) string {
	if cause == nil {
		return "failed"
	}
	return cause.Error()
}
