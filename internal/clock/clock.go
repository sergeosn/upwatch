// Package clock provides the time source used by every component (PLAN §1.3).
//
// All times are UTC and truncated to microseconds, the resolution of PostgreSQL
// timestamptz, so values survive a database round trip unchanged.
package clock

import (
	"sync"
	"time"
)

// Clock returns the current time, always in UTC with microsecond precision.
type Clock interface {
	Now() time.Time
}

// Real returns a Clock backed by the system clock.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time { return normalize(time.Now()) }

// Fake is a manually driven Clock for tests. It is safe for concurrent use.
type Fake struct {
	mu  sync.Mutex
	now time.Time
}

// NewFake returns a Fake set to t.
func NewFake(t time.Time) *Fake { return &Fake{now: t} }

// Now returns the fake's current time, in UTC truncated to microseconds.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return normalize(f.now)
}

// Set moves the fake to t.
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = t
}

// Advance moves the fake forward by d (backward if d is negative).
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// normalize converts t to UTC and drops precision below one microsecond
// (and the monotonic reading).
func normalize(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
