package clock_test

import (
	"sync"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
)

func TestRealNowIsUTCMicroseconds(t *testing.T) {
	t.Parallel()

	before := time.Now().Add(-time.Second)
	got := clock.Real().Now()
	after := time.Now().Add(time.Second)

	if got.Location() != time.UTC {
		t.Errorf("location = %v, want UTC", got.Location())
	}
	if ns := got.Nanosecond() % int(time.Microsecond); ns != 0 {
		t.Errorf("sub-microsecond part = %dns, want 0", ns)
	}
	if got.Before(before) || got.After(after) {
		t.Errorf("Now() = %v, want between %v and %v", got, before, after)
	}
}

func TestFakeSetAndAdvance(t *testing.T) {
	t.Parallel()

	zone := time.FixedZone("UTC+2", 2*60*60)
	start := time.Date(2026, 12, 6, 14, 0, 0, 123_456_789, zone)
	f := clock.NewFake(start)

	if got, want := f.Now(), time.Date(2026, 12, 6, 12, 0, 0, 123_456_000, time.UTC); !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("Now() = %v, want %v in UTC", got, want)
	}

	f.Advance(1500 * time.Millisecond)
	if got, want := f.Now(), time.Date(2026, 12, 6, 12, 0, 1, 623_456_000, time.UTC); !got.Equal(want) {
		t.Errorf("after Advance: Now() = %v, want %v", got, want)
	}

	// Sub-microsecond advances accumulate even though Now() truncates.
	for range 1000 {
		f.Advance(time.Nanosecond)
	}
	if got, want := f.Now(), time.Date(2026, 12, 6, 12, 0, 1, 623_457_000, time.UTC); !got.Equal(want) {
		t.Errorf("after 1000×1ns: Now() = %v, want %v", got, want)
	}

	set := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Set(set)
	if got := f.Now(); !got.Equal(set) {
		t.Errorf("after Set: Now() = %v, want %v", got, set)
	}
}

func TestFakeConcurrentUse(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	f := clock.NewFake(start)
	var c clock.Clock = f // Fake satisfies Clock

	const goroutines, steps = 8, 500
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range steps {
				f.Advance(time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			prev := c.Now()
			for range steps {
				now := c.Now()
				if now.Before(prev) {
					t.Errorf("time went backwards: %v after %v", now, prev)
					return
				}
				prev = now
			}
		}()
	}
	wg.Wait()

	if got, want := f.Now(), start.Add(goroutines*steps*time.Millisecond); !got.Equal(want) {
		t.Errorf("final Now() = %v, want %v", got, want)
	}
}
