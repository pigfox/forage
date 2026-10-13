// Package metrics counts what a scraper does, per host and per identity.
//
// The Client reports every request, block, captcha and parse failure to a
// Hook. Nop discards them; Memory keeps counters a caller can read. Anything
// else — Prometheus, StatsD, a log line — is a Hook the caller writes.
package metrics

import (
	"sort"
	"sync"
)

// Kind is what happened.
type Kind int

// The kinds of event.
const (
	Request Kind = iota
	Block
	Captcha
	ParseFailure
)

// String returns the kind's name.
func (k Kind) String() string {
	switch k {
	case Request:
		return "request"
	case Block:
		return "block"
	case Captcha:
		return "captcha"
	case ParseFailure:
		return "parse_failure"
	default:
		return "unknown"
	}
}

// Event is one thing that happened, attributed to a host and an identity.
// Identity is "" when none applies.
type Event struct {
	Kind     Kind
	Host     string
	Identity string
}

// Hook receives events. Implementations must be safe for concurrent use and
// should return quickly; they are called on the request path.
type Hook interface {
	Record(e Event)
}

// Nop is a Hook that discards everything.
type Nop struct{}

// Record implements Hook.
func (Nop) Record(Event) {}

// Counts holds the counters for one host or identity.
type Counts struct {
	Requests      int64
	Blocks        int64
	Captchas      int64
	ParseFailures int64
}

func (c *Counts) add(k Kind) {
	switch k {
	case Request:
		c.Requests++
	case Block:
		c.Blocks++
	case Captcha:
		c.Captchas++
	case ParseFailure:
		c.ParseFailures++
	}
}

// Memory is a Hook that keeps counters in memory. The zero value is ready
// to use.
type Memory struct {
	mu         sync.Mutex
	hosts      map[string]*Counts
	identities map[string]*Counts
}

// NewMemory returns an empty Memory.
func NewMemory() *Memory { return &Memory{} }

// Record implements Hook.
func (m *Memory) Record(e Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hosts == nil {
		m.hosts = map[string]*Counts{}
		m.identities = map[string]*Counts{}
	}
	bump(m.hosts, e.Host, e.Kind)
	if e.Identity != "" {
		bump(m.identities, e.Identity, e.Kind)
	}
}

func bump(m map[string]*Counts, key string, k Kind) {
	c, ok := m[key]
	if !ok {
		c = &Counts{}
		m[key] = c
	}
	c.add(k)
}

// Host returns the counters for one host.
func (m *Memory) Host(host string) Counts {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.hosts[host]; ok {
		return *c
	}
	return Counts{}
}

// Identity returns the counters for one identity.
func (m *Memory) Identity(id string) Counts {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.identities[id]; ok {
		return *c
	}
	return Counts{}
}

// Hosts returns every host seen, sorted.
func (m *Memory) Hosts() []string { return m.keys(func() map[string]*Counts { return m.hosts }) }

// Identities returns every identity seen, sorted.
func (m *Memory) Identities() []string {
	return m.keys(func() map[string]*Counts { return m.identities })
}

func (m *Memory) keys(which func() map[string]*Counts) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := which()
	out := make([]string, 0, len(src))
	for k := range src {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Total returns the counters summed over every host.
func (m *Memory) Total() Counts {
	m.mu.Lock()
	defer m.mu.Unlock()
	var t Counts
	for _, c := range m.hosts {
		t.Requests += c.Requests
		t.Blocks += c.Blocks
		t.Captchas += c.Captchas
		t.ParseFailures += c.ParseFailures
	}
	return t
}
