package notify

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"
)

const (
	defaultBase = 5 * time.Second
	defaultMax  = 5 * time.Minute
)

// fixedJ returns an rnd that yields jitter factor j (J = 0.8 + 0.4×rnd).
func fixedJ(j float64) func() float64 {
	return func() float64 { return (j - minJitter) / (maxJitter - minJitter) }
}

func TestBackoffNominalSequence(t *testing.T) {
	t.Parallel()
	want := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 300 * time.Second, 300 * time.Second,
	}
	for i, w := range want {
		n := i + 1
		if got := Backoff(n, defaultBase, defaultMax, fixedJ(1)); got != w {
			t.Errorf("Backoff(%d) = %s, want %s", n, got, w)
		}
		if got := Backoff(n, defaultBase, defaultMax, nil); got != w {
			t.Errorf("Backoff(%d, nil rnd) = %s, want %s", n, got, w)
		}
	}
}

func TestBackoffJitterBounds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		n      int
		j      float64
		want   time.Duration
		reason string
	}{
		{1, 0.8, 4 * time.Second, "low jitter"},
		{1, 1.2, 6 * time.Second, "high jitter"},
		{4, 0.8, 32 * time.Second, "low jitter"},
		{4, 1.2, 48 * time.Second, "high jitter"},
		{6, 1.2, 192 * time.Second, "below cap"},
		{7, 0.8, 256 * time.Second, "jitter before cap lowers the delay"},
		{7, 1.2, defaultMax, "jitter before cap never exceeds max"},
		{9, 0.8, defaultMax, "capped"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("n=%d/J=%.1f", tt.n, tt.j), func(t *testing.T) {
			t.Parallel()
			if got := Backoff(tt.n, defaultBase, defaultMax, fixedJ(tt.j)); got != tt.want {
				t.Errorf("%s: got %s, want %s", tt.reason, got, tt.want)
			}
		})
	}
}

func TestBackoffRangeAndCap(t *testing.T) {
	t.Parallel()
	rnds := map[string]func() float64{
		"zero":        func() float64 { return 0 },
		"almost one":  func() float64 { return math.Nextafter(1, 0) },
		"one":         func() float64 { return 1 },
		"below range": func() float64 { return -5 },
		"above range": func() float64 { return 7 },
		"half":        func() float64 { return 0.5 },
	}
	for name, rnd := range rnds {
		for n := 1; n <= 100; n++ {
			got := Backoff(n, defaultBase, defaultMax, rnd)
			nominal := math.Ldexp(float64(defaultBase), n-1)
			lo := time.Duration(math.Min(nominal*minJitter, float64(defaultMax)))
			hi := time.Duration(math.Min(nominal*maxJitter, float64(defaultMax)))
			if got < lo || got > hi {
				t.Errorf("rnd=%s n=%d: %s outside [%s, %s]", name, n, got, lo, hi)
			}
			if got > defaultMax {
				t.Errorf("rnd=%s n=%d: %s exceeds max %s", name, n, got, defaultMax)
			}
		}
	}
}

func TestBackoffNoOverflow(t *testing.T) {
	t.Parallel()
	for _, n := range []int{63, 64, 100, 1000, 2000, math.MaxInt} {
		if got := Backoff(n, defaultBase, defaultMax, fixedJ(0.8)); got != defaultMax {
			t.Errorf("Backoff(%d) = %s, want max %s", n, got, defaultMax)
		}
	}
	if got := Backoff(100, time.Duration(math.MaxInt64), time.Duration(math.MaxInt64), fixedJ(1.2)); got != time.Duration(math.MaxInt64) {
		t.Errorf("huge base: got %s, want max", got)
	}
}

func TestBackoffEdgeInputs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		n         int
		base, max time.Duration
		want      time.Duration
	}{
		{"n=0 treated as 1", 0, defaultBase, defaultMax, defaultBase},
		{"negative n treated as 1", -3, defaultBase, defaultMax, defaultBase},
		{"zero base", 3, 0, defaultMax, 0},
		{"zero max", 3, defaultBase, 0, 0},
		{"max below base caps", 1, defaultBase, time.Second, time.Second},
		{"sub-second base", 3, 100 * time.Millisecond, defaultMax, 400 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Backoff(tt.n, tt.base, tt.max, nil); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestNotifierErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"permanent", &PermanentError{Status: 400, Description: "Bad Request: chat not found"}, "telegram 400: Bad Request: chat not found"},
		{"permanent 403", &PermanentError{Status: 403, Description: "Forbidden: bot was blocked by the user"}, "telegram 403: Forbidden: bot was blocked by the user"},
		{"retry after", &RetryAfterError{After: 30 * time.Second}, "telegram 429: retry after 30s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}

	// The dispatcher classifies wrapped errors with errors.As.
	var perm *PermanentError
	if err := fmt.Errorf("send: %w", &PermanentError{Status: 404}); !errors.As(err, &perm) || perm.Status != 404 {
		t.Errorf("errors.As(PermanentError) failed: %v", err)
	}
	var ra *RetryAfterError
	if err := fmt.Errorf("send: %w", &RetryAfterError{After: time.Minute}); !errors.As(err, &ra) || ra.After != time.Minute {
		t.Errorf("errors.As(RetryAfterError) failed: %v", err)
	}
}
