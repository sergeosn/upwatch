package retention

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// call is one store call as seen by the fake.
type call struct {
	table  string
	before time.Time
	batch  int
	at     time.Time // fake time of the call
}

// fakeStore holds a number of expired rows per table and deletes up to batch of
// them per call. errs, keyed by table, are returned by the next calls in order
// (nil entries mean "no error").
type fakeStore struct {
	mu    sync.Mutex
	rows  map[string]int64
	errs  map[string][]error
	calls []call
	// onCall, when set, runs after each call with the call's context.
	onCall func(ctx context.Context, c call)
}

func newFakeStore(checks, notifications int64) *fakeStore {
	return &fakeStore{rows: map[string]int64{
		metrics.TableChecks:        checks,
		metrics.TableNotifications: notifications,
	}, errs: map[string][]error{}}
}

func (s *fakeStore) del(ctx context.Context, table string, t time.Time, batch int) (int64, error) {
	s.mu.Lock()
	c := call{table: table, before: t, batch: batch, at: time.Now()}
	s.calls = append(s.calls, c)
	var err error
	if q := s.errs[table]; len(q) > 0 {
		err, s.errs[table] = q[0], q[1:]
	}
	var n int64
	if err == nil {
		n = min(s.rows[table], int64(batch))
		s.rows[table] -= n
	}
	hook := s.onCall
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, c)
	}
	return n, err
}

func (s *fakeStore) DeleteChecksBefore(ctx context.Context, t time.Time, batch int) (int64, error) {
	return s.del(ctx, metrics.TableChecks, t, batch)
}

func (s *fakeStore) DeleteNotificationsBefore(ctx context.Context, t time.Time, batch int) (int64, error) {
	return s.del(ctx, metrics.TableNotifications, t, batch)
}

func (s *fakeStore) snapshot() ([]call, map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make(map[string]int64, len(s.rows))
	for k, v := range s.rows {
		rows[k] = v
	}
	return append([]call(nil), s.calls...), rows
}

func (s *fakeStore) addRows(table string, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[table] += n
}

// syncBuffer is a bytes.Buffer safe for concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newDeleted() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "retention_deleted_total"}, []string{"table"})
}

func testConfig(st Store, logs *syncBuffer, deleted *prometheus.CounterVec) Config {
	cfg := Config{
		Store:     st,
		Retention: time.Hour,
		Interval:  time.Minute,
		Batch:     10,
		Clock:     clock.Real(), // fake time inside a synctest bubble
		Metrics:   Metrics{Deleted: deleted},
	}
	if logs != nil {
		cfg.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	}
	return cfg
}

func mustJob(t *testing.T, cfg Config) *Job {
	t.Helper()
	j, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return j
}

// start runs j in the bubble and returns a function that stops it and waits
// until Run has returned.
func start(ctx context.Context, t *testing.T, j *Job) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		j.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func tables(calls []call) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.table
	}
	return out
}

// FR-30: a pass deletes checks in batches until a batch is short, then
// notifications the same way, with cutoff now − retention and the configured
// batch size; the counter grows by the rows deleted per table.
func TestRunBatchingLoop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(25, 10) // checks: 10, 10, 5; notifications: 10, 0
		deleted := newDeleted()
		var logs syncBuffer
		j := mustJob(t, testConfig(st, &logs, deleted))
		t0 := time.Now()

		stop := start(t.Context(), t, j)
		synctest.Wait()
		calls, rows := st.snapshot()

		want := []string{"checks", "checks", "checks", "notifications", "notifications"}
		if got := tables(calls); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("calls = %v, want %v", got, want)
		}
		for _, c := range calls {
			if !c.before.Equal(t0.Add(-time.Hour).UTC()) || c.batch != 10 || !c.at.Equal(t0) {
				t.Errorf("call %+v: want before=%v batch=10 at start", c, t0.Add(-time.Hour))
			}
		}
		if rows[metrics.TableChecks] != 0 || rows[metrics.TableNotifications] != 0 {
			t.Errorf("rows left = %v, want none", rows)
		}
		if got := testutil.ToFloat64(deleted.WithLabelValues(metrics.TableChecks)); got != 25 {
			t.Errorf("deleted{checks} = %v, want 25", got)
		}
		if got := testutil.ToFloat64(deleted.WithLabelValues(metrics.TableNotifications)); got != 10 {
			t.Errorf("deleted{notifications} = %v, want 10", got)
		}
		if l := logs.String(); !strings.Contains(l, `"msg":"retention pass done"`) ||
			!strings.Contains(l, `"checks":25`) || !strings.Contains(l, `"notifications":10`) {
			t.Errorf("logs = %s, want a pass-done line with the counts", l)
		}

		// Nothing more happens before the next interval; then the next pass
		// picks up new rows with a cutoff moved by one interval.
		st.addRows(metrics.TableChecks, 3)
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if calls, _ := st.snapshot(); len(calls) != 5 {
			t.Fatalf("calls before the interval = %d, want 5", len(calls))
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		calls, rows = st.snapshot()
		if got := tables(calls[5:]); strings.Join(got, ",") != "checks,notifications" {
			t.Errorf("second pass calls = %v, want [checks notifications]", got)
		}
		if c := calls[5]; !c.before.Equal(t0.Add(time.Minute - time.Hour).UTC()) {
			t.Errorf("second pass cutoff = %v, want %v", c.before, t0.Add(time.Minute-time.Hour))
		}
		if rows[metrics.TableChecks] != 0 {
			t.Errorf("checks left = %d, want 0", rows[metrics.TableChecks])
		}
		if got := testutil.ToFloat64(deleted.WithLabelValues(metrics.TableChecks)); got != 28 {
			t.Errorf("deleted{checks} = %v, want 28", got)
		}
		stop()
	})
}

// SPEC §12.2 step 5: cancellation is checked between batches. The batch in
// progress completes with a context that is not cancelled; no further batch
// or table follows, and Run returns.
func TestRunStopsBetweenBatches(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(100, 100)
		ctx, cancel := context.WithCancel(t.Context())
		var batchCtxErr error
		st.onCall = func(bctx context.Context, _ call) {
			cancel() // the stop arrives during the first batch
			batchCtxErr = bctx.Err()
		}
		var logs syncBuffer
		j := mustJob(t, testConfig(st, &logs, newDeleted()))

		done := make(chan struct{})
		go func() {
			defer close(done)
			j.Run(ctx)
		}()
		<-done

		calls, rows := st.snapshot()
		if len(calls) != 1 || calls[0].table != metrics.TableChecks {
			t.Fatalf("calls = %+v, want exactly one checks batch", calls)
		}
		if batchCtxErr != nil {
			t.Errorf("batch context error = %v, want nil (batch not interrupted)", batchCtxErr)
		}
		if rows[metrics.TableChecks] != 90 || rows[metrics.TableNotifications] != 100 {
			t.Errorf("rows left = %v, want checks=90 notifications=100", rows)
		}
		if l := logs.String(); strings.Contains(l, "retention pass") {
			t.Errorf("logs = %s, want no pass line when stopped", l)
		}
	})
}

// SPEC §12.3: a store error is logged at ERROR, ends the pass (notifications
// are not attempted after a checks error), keeps the rows deleted before it
// counted, and the pass is retried at the next interval.
func TestRunErrorIsLoggedAndRetried(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(15, 5)
		st.errs[metrics.TableChecks] = []error{nil, errors.New("connection refused")}
		deleted := newDeleted()
		var logs syncBuffer
		j := mustJob(t, testConfig(st, &logs, deleted))

		stop := start(t.Context(), t, j)
		synctest.Wait()
		calls, rows := st.snapshot()
		if got := tables(calls); strings.Join(got, ",") != "checks,checks" {
			t.Fatalf("first pass calls = %v, want [checks checks]", got)
		}
		if rows[metrics.TableChecks] != 5 || rows[metrics.TableNotifications] != 5 {
			t.Errorf("rows left = %v, want checks=5 notifications=5", rows)
		}
		if got := testutil.ToFloat64(deleted.WithLabelValues(metrics.TableChecks)); got != 10 {
			t.Errorf("deleted{checks} = %v, want 10", got)
		}
		l := logs.String()
		if !strings.Contains(l, `"level":"ERROR"`) || !strings.Contains(l, `"msg":"retention pass failed"`) ||
			!strings.Contains(l, "connection refused") || !strings.Contains(l, `"table":"checks"`) {
			t.Errorf("logs = %s, want an ERROR line with the table and the error", l)
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		calls, rows = st.snapshot()
		if got := tables(calls[2:]); strings.Join(got, ",") != "checks,notifications" {
			t.Errorf("retry calls = %v, want [checks notifications]", got)
		}
		if rows[metrics.TableChecks] != 0 || rows[metrics.TableNotifications] != 0 {
			t.Errorf("rows left after retry = %v, want none", rows)
		}
		stop()
	})
}

// An error from the notifications table is logged with that table.
func TestRunNotificationsError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(0, 5)
		st.errs[metrics.TableNotifications] = []error{errors.New("boom")}
		var logs syncBuffer
		j := mustJob(t, testConfig(st, &logs, newDeleted()))

		stop := start(t.Context(), t, j)
		synctest.Wait()
		stop()
		if l := logs.String(); !strings.Contains(l, `"table":"notifications"`) || !strings.Contains(l, "boom") {
			t.Errorf("logs = %s, want an error line for notifications", l)
		}
	})
}

// FR-30 AC2: RETENTION = 0 disables the job; Run returns at once without
// touching the store, even with an uncancelled context.
func TestRunDisabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(10, 10)
		cfg := testConfig(st, nil, newDeleted())
		cfg.Retention, cfg.Interval, cfg.Batch = 0, 0, 0 // other keys are irrelevant when disabled
		j := mustJob(t, cfg)

		done := make(chan struct{})
		go func() {
			defer close(done)
			j.Run(t.Context())
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Run did not return with retention 0")
		}
		if calls, _ := st.snapshot(); len(calls) != 0 {
			t.Errorf("store calls = %d, want 0", len(calls))
		}
	})
}

// A cancelled context before the first pass means no store call.
func TestRunCancelledBeforeStart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore(10, 10)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		mustJob(t, testConfig(st, nil, nil)).Run(ctx)
		if calls, _ := st.snapshot(); len(calls) != 0 {
			t.Errorf("store calls = %d, want 0", len(calls))
		}
	})
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	st := newFakeStore(0, 0)
	tests := []struct {
		name string
		set  func(*Config)
	}{
		{"no store", func(c *Config) { c.Store = nil }},
		{"negative retention", func(c *Config) { c.Retention = -time.Hour }},
		{"zero interval", func(c *Config) { c.Interval = 0 }},
		{"zero batch", func(c *Config) { c.Batch = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig(st, nil, nil)
			tt.set(&cfg)
			if _, err := New(cfg); err == nil {
				t.Error("New succeeded, want an error")
			}
		})
	}

	// Defaults for clock, logger and metrics.
	if _, err := New(Config{Store: st, Retention: time.Hour, Interval: time.Minute, Batch: 1}); err != nil {
		t.Errorf("New with defaults: %v", err)
	}
}
