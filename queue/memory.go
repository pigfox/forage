package queue

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Memory is an in-process Queue. Jobs are lost when the process exits.
type Memory struct {
	opts Options
	now  func() time.Time

	mu     sync.Mutex
	jobs   map[int64]*memJob
	nextID int64
}

type memJob struct {
	Job
	lockedUntil time.Time
}

// NewMemory returns an empty in-memory queue.
func NewMemory(opts Options) *Memory {
	return &Memory{opts: opts.withDefaults(), now: time.Now, jobs: map[int64]*memJob{}}
}

// Enqueue implements Queue.
func (m *Memory) Enqueue(_ context.Context, j Job) (int64, error) {
	if j.URL == "" {
		return 0, ErrNoURL
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.nextID++
	job := Job{
		ID:          m.nextID,
		URL:         j.URL,
		Payload:     append([]byte(nil), j.Payload...),
		State:       Pending,
		MaxAttempts: j.MaxAttempts,
		RunAt:       j.RunAt,
		CreatedAt:   now,
	}
	if job.MaxAttempts <= 0 {
		job.MaxAttempts = m.opts.MaxAttempts
	}
	if job.RunAt.IsZero() {
		job.RunAt = now
	}
	m.jobs[job.ID] = &memJob{Job: job}
	return job.ID, nil
}

// Dequeue implements Queue. It leases the ready job with the earliest
// RunAt, then the lowest ID.
func (m *Memory) Dequeue(_ context.Context) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var best *memJob
	for _, j := range m.jobs {
		if j.State == Running && !now.Before(j.lockedUntil) && j.Attempts >= j.MaxAttempts {
			j.State = Dead
			j.LastError = "lease expired on the last attempt"
			continue
		}
		ready := (j.State == Pending && !now.Before(j.RunAt)) ||
			(j.State == Running && !now.Before(j.lockedUntil))
		if !ready {
			continue
		}
		if best == nil || j.RunAt.Before(best.RunAt) || (j.RunAt.Equal(best.RunAt) && j.ID < best.ID) {
			best = j
		}
	}
	if best == nil {
		return nil, ErrEmpty
	}
	best.State = Running
	best.Attempts++
	best.lockedUntil = now.Add(m.opts.Lease)
	out := best.Job
	out.Payload = append([]byte(nil), best.Payload...)
	return &out, nil
}

// leased returns the stored job if j still holds its lease.
func (m *Memory) leased(j *Job) (*memJob, error) {
	stored, ok := m.jobs[j.ID]
	if !ok || stored.State != Running || stored.Attempts != j.Attempts {
		return nil, ErrLeaseLost
	}
	return stored, nil
}

// Complete implements Queue.
func (m *Memory) Complete(_ context.Context, j *Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, err := m.leased(j)
	if err != nil {
		return err
	}
	stored.State = Done
	j.State = Done
	return nil
}

// Fail implements Queue.
func (m *Memory) Fail(_ context.Context, j *Job, cause error, delay time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, err := m.leased(j)
	if err != nil {
		return false, err
	}
	now := m.now()
	stored.LastError = errorText(cause)
	if stored.Attempts >= stored.MaxAttempts {
		stored.State = Dead
	} else {
		stored.State = Pending
		stored.RunAt = now.Add(max(delay, 0))
	}
	j.State, j.LastError, j.RunAt = stored.State, stored.LastError, stored.RunAt
	return stored.State == Dead, nil
}

// DeadLetters implements Queue.
func (m *Memory) DeadLetters(_ context.Context, limit int) ([]Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var dead []*memJob
	for _, j := range m.jobs {
		if j.State == Dead {
			dead = append(dead, j)
		}
	}
	sort.Slice(dead, func(a, b int) bool { return dead[a].ID < dead[b].ID })
	if limit > 0 && len(dead) > limit {
		dead = dead[:limit]
	}
	out := make([]Job, len(dead))
	for i, j := range dead {
		out[i] = j.Job
	}
	return out, nil
}

// Stats implements Queue.
func (m *Memory) Stats(_ context.Context) (Stats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var s Stats
	for _, j := range m.jobs {
		switch j.State {
		case Pending:
			s.Pending++
		case Running:
			s.Running++
		case Done:
			s.Done++
		case Dead:
			s.Dead++
		}
	}
	return s, nil
}
