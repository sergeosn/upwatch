package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// fakeOutbox is an in-memory Outbox with the semantics of SPEC §5.2: the pending
// row with the smallest id is passed to fn and the outcome is applied.
type fakeOutbox struct {
	mu    sync.Mutex
	rows  []domain.Notification // ordered by id
	err   []error               // errors returned by the next calls, consumed in order
	calls int
	// commitErr, when set, is returned after fn ran, without applying its
	// outcome (a failed commit).
	commitErr error
}

func (o *fakeOutbox) WithNextPending(_ context.Context, fn func(domain.Notification) (Outcome, error)) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
	if len(o.err) > 0 {
		err := o.err[0]
		o.err = o.err[1:]
		if err != nil {
			return false, err
		}
	}
	for i := range o.rows {
		n := &o.rows[i]
		if n.State != domain.NotificationPending {
			continue
		}
		out, err := fn(*n)
		if err != nil {
			return true, err
		}
		if o.commitErr != nil {
			return false, o.commitErr
		}
		if out.Attempted {
			n.Attempts++
		}
		n.State = domain.NotificationState(out.State)
		n.NextAttemptAt = out.NextAttemptAt
		le := out.LastError
		n.LastError = &le
		if n.State == domain.NotificationSent {
			at := out.NextAttemptAt
			n.SentAt = &at
		}
		return true, nil
	}
	return false, nil
}

func (o *fakeOutbox) snapshot() []domain.Notification {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.rows)
}

// fakeNotifier records every Send and answers with fn.
type fakeNotifier struct {
	mu    sync.Mutex
	fn    func(ctx context.Context, text string, call int) error
	sent  []string // texts of every call, in order
	delay time.Duration
}

func (f *fakeNotifier) Send(ctx context.Context, text string) error {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.sent = append(f.sent, text)
	call := len(f.sent)
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(ctx, text, call)
}

func (f *fakeNotifier) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

const (
	testPoll    = time.Second
	testTimeout = 10 * time.Second
)

// newPending returns a due pending notification with the given id; its message
// is "m<id>".
func newPending(id int64, now time.Time) domain.Notification {
	return domain.Notification{
		ID:            id,
		SiteID:        100 + id,
		Kind:          domain.NotificationDown,
		Message:       "m" + strconv.FormatInt(id, 10),
		State:         domain.NotificationPending,
		NextAttemptAt: now,
		CreatedAt:     now,
	}
}

func testConfig(o Outbox, n Notifier, logs *syncBuffer) DispatcherConfig {
	cfg := DispatcherConfig{
		Outbox:       o,
		Notifier:     n,
		PollInterval: testPoll,
		SendTimeout:  testTimeout,
		BackoffBase:  5 * time.Second,
		BackoffMax:   5 * time.Minute,
		MaxAttempts:  20,
		MaxAge:       24 * time.Hour,
		Clock:        clock.Real(),                  // fake time inside a synctest bubble
		Rand:         func() float64 { return 0.5 }, // J = 1
	}
	if logs != nil {
		cfg.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return cfg
}

// runFor runs d in the bubble for dur of fake time, then stops it and waits
// until Run has returned.
func runFor(t *testing.T, d *Dispatcher, dur time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()
	time.Sleep(dur)
	cancel()
	<-done
}

func mustDispatcher(t *testing.T, cfg DispatcherConfig) *Dispatcher {
	t.Helper()
	d, err := NewDispatcher(cfg)
	if err != nil {
		t.Fatalf("NewDispatcher() error = %v", err)
	}
	return d
}

func TestNewDispatcherValidation(t *testing.T) {
	t.Parallel()
	valid := testConfig(&fakeOutbox{}, &fakeNotifier{}, nil)
	tests := []struct {
		name   string
		mutate func(*DispatcherConfig)
	}{
		{"no outbox", func(c *DispatcherConfig) { c.Outbox = nil }},
		{"no notifier", func(c *DispatcherConfig) { c.Notifier = nil }},
		{"zero poll", func(c *DispatcherConfig) { c.PollInterval = 0 }},
		{"zero send timeout", func(c *DispatcherConfig) { c.SendTimeout = 0 }},
		{"zero backoff base", func(c *DispatcherConfig) { c.BackoffBase = 0 }},
		{"negative backoff max", func(c *DispatcherConfig) { c.BackoffMax = -time.Second }},
		{"zero max age", func(c *DispatcherConfig) { c.MaxAge = 0 }},
		{"zero max attempts", func(c *DispatcherConfig) { c.MaxAttempts = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := valid
			tt.mutate(&cfg)
			if _, err := NewDispatcher(cfg); err == nil {
				t.Error("NewDispatcher() error = nil, want an error")
			}
		})
	}
	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		cfg := valid
		cfg.Clock, cfg.Logger, cfg.Rand = nil, nil, nil
		d, err := NewDispatcher(cfg)
		if err != nil {
			t.Fatalf("NewDispatcher() error = %v", err)
		}
		if d.clock == nil || d.logger == nil || d.rnd == nil {
			t.Error("defaults not applied")
		}
	})
}

// FR-21 AC5: a retrying head blocks later messages; delivery order is 1, 2, 3.
func TestDispatcherStrictFIFO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now), newPending(2, now), newPending(3, now)}}
		nt := &fakeNotifier{fn: func(_ context.Context, text string, call int) error {
			if text == "m1" && call <= 2 {
				return errors.New("telegram 502: bad gateway")
			}
			return nil
		}}
		logs := &syncBuffer{}
		runFor(t, mustDispatcher(t, testConfig(ob, nt, logs)), time.Minute)

		if got, want := nt.calls(), []string{"m1", "m1", "m1", "m2", "m3"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
		rows := ob.snapshot()
		for _, n := range rows {
			if n.State != domain.NotificationSent {
				t.Errorf("notification %d state = %q, want sent", n.ID, n.State)
			}
		}
		if rows[0].Attempts != 3 {
			t.Errorf("notification 1 attempts = %d, want 3", rows[0].Attempts)
		}
		// Retries after 5 s and 10 s (FR-21 AC1, J = 1).
		if want := now.Add(15 * time.Second); !rows[0].SentAt.Equal(want) {
			t.Errorf("notification 1 sent_at = %v, want %v", rows[0].SentAt, want)
		}

		var sent, warns []map[string]any
		for _, l := range logs.lines(t) {
			switch l["level"] {
			case "INFO":
				sent = append(sent, l)
			case "WARN":
				warns = append(warns, l)
			}
		}
		if len(sent) != 3 || sent[0]["msg"] != "notification sent" ||
			sent[0]["notification_id"] != float64(1) || sent[0]["kind"] != "down" {
			t.Errorf("sent log lines = %v, want 3 starting with notification 1", sent)
		}
		if len(warns) != 2 {
			t.Fatalf("got %d WARN lines, want 2: %v", len(warns), warns)
		}
		w := warns[0]
		if w["msg"] != "notification retry scheduled" || w["notification_id"] != float64(1) ||
			w["attempts"] != float64(1) || w["error"] != "telegram 502: bad gateway" ||
			w["next_attempt_at"] != now.Add(5*time.Second).Format(time.RFC3339Nano) {
			t.Errorf("first WARN line = %v", w)
		}
	})
}

// FR-21 AC3: a permanent failure fails the message at once and the dispatcher
// continues with the next.
func TestDispatcherPermanentFailureContinues(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now), newPending(2, now)}}
		nt := &fakeNotifier{fn: func(_ context.Context, text string, _ int) error {
			if text == "m1" {
				return &PermanentError{Status: 400, Description: "Bad Request: chat not found"}
			}
			return nil
		}}
		logs := &syncBuffer{}
		runFor(t, mustDispatcher(t, testConfig(ob, nt, logs)), time.Second/2)

		if got, want := nt.calls(), []string{"m1", "m2"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
		rows := ob.snapshot()
		if rows[0].State != domain.NotificationFailed || rows[0].Attempts != 1 ||
			*rows[0].LastError != "telegram 400: Bad Request: chat not found" {
			t.Errorf("notification 1 = state %q attempts %d last_error %q", rows[0].State, rows[0].Attempts, *rows[0].LastError)
		}
		if rows[1].State != domain.NotificationSent {
			t.Errorf("notification 2 state = %q, want sent", rows[1].State)
		}
		var errLines int
		for _, l := range logs.lines(t) {
			if l["level"] == "ERROR" {
				errLines++
				if l["msg"] != "notification failed" || l["notification_id"] != float64(1) {
					t.Errorf("ERROR line = %v", l)
				}
			}
		}
		if errLines != 1 {
			t.Errorf("got %d ERROR lines, want 1", errLines)
		}
	})
}

// FR-21 AC4, attempt limit: the attempt that reaches MaxAttempts fails the message.
func TestDispatcherMaxAttempts(t *testing.T) {
	t.Parallel()
	for _, sendErr := range []error{errors.New("connection refused"), &RetryAfterError{After: time.Second}} {
		t.Run(sendErr.Error(), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC()
				ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now), newPending(2, now)}}
				nt := &fakeNotifier{fn: func(_ context.Context, text string, _ int) error {
					if text == "m1" {
						return sendErr
					}
					return nil
				}}
				cfg := testConfig(ob, nt, nil)
				cfg.MaxAttempts = 3
				runFor(t, mustDispatcher(t, cfg), time.Hour)

				if got, want := nt.calls(), []string{"m1", "m1", "m1", "m2"}; !slices.Equal(got, want) {
					t.Errorf("send calls = %v, want %v", got, want)
				}
				rows := ob.snapshot()
				if rows[0].State != domain.NotificationFailed || rows[0].Attempts != 3 || *rows[0].LastError != sendErr.Error() {
					t.Errorf("notification 1 = state %q attempts %d last_error %q", rows[0].State, rows[0].Attempts, *rows[0].LastError)
				}
				if rows[1].State != domain.NotificationSent {
					t.Errorf("notification 2 state = %q, want sent", rows[1].State)
				}
			})
		})
	}
}

// FR-21 AC4, age limit: a message older than MaxAge fails as "expired" without
// a send and without counting an attempt.
func TestDispatcherExpiresByAge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		old := newPending(1, now.Add(-24*time.Hour-time.Second))
		atLimit := newPending(2, now.Add(-24*time.Hour)) // exactly MaxAge: still sent
		ob := &fakeOutbox{rows: []domain.Notification{old, atLimit}}
		nt := &fakeNotifier{}
		runFor(t, mustDispatcher(t, testConfig(ob, nt, nil)), time.Second/2)

		if got, want := nt.calls(), []string{"m2"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
		rows := ob.snapshot()
		if rows[0].State != domain.NotificationFailed || rows[0].Attempts != 0 || *rows[0].LastError != "expired" {
			t.Errorf("notification 1 = state %q attempts %d last_error %q", rows[0].State, rows[0].Attempts, *rows[0].LastError)
		}
		if rows[1].State != domain.NotificationSent {
			t.Errorf("notification 2 state = %q, want sent", rows[1].State)
		}
	})
}

// FR-21 AC2: HTTP 429 schedules the retry retry_after later and counts an attempt.
func TestDispatcherRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now)}}
		nt := &fakeNotifier{fn: func(_ context.Context, _ string, call int) error {
			if call == 1 {
				return &RetryAfterError{After: 7 * time.Second}
			}
			return nil
		}}
		d := mustDispatcher(t, testConfig(ob, nt, nil))

		runFor(t, d, 6*time.Second)
		rows := ob.snapshot()
		if rows[0].State != domain.NotificationPending || rows[0].Attempts != 1 ||
			!rows[0].NextAttemptAt.Equal(now.Add(7*time.Second)) {
			t.Fatalf("after 429: state %q attempts %d next_attempt_at %v, want pending 1 %v",
				rows[0].State, rows[0].Attempts, rows[0].NextAttemptAt, now.Add(7*time.Second))
		}

		runFor(t, d, 2*time.Second)
		rows = ob.snapshot()
		if rows[0].State != domain.NotificationSent || rows[0].Attempts != 2 {
			t.Errorf("after retry: state %q attempts %d, want sent 2", rows[0].State, rows[0].Attempts)
		}
	})
}

// A head that is not due blocks later due messages and is left unchanged.
func TestDispatcherWaitsForHeadNotDue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		head := newPending(1, now)
		head.NextAttemptAt = now.Add(30 * time.Second)
		head.Attempts = 2
		prev := "telegram 502: bad gateway"
		head.LastError = &prev
		ob := &fakeOutbox{rows: []domain.Notification{head, newPending(2, now)}}
		nt := &fakeNotifier{}
		d := mustDispatcher(t, testConfig(ob, nt, nil))

		runFor(t, d, 29*time.Second)
		if got := nt.calls(); len(got) != 0 {
			t.Fatalf("send calls before head is due = %v, want none", got)
		}
		rows := ob.snapshot()
		if rows[0].Attempts != 2 || !rows[0].NextAttemptAt.Equal(head.NextAttemptAt) || *rows[0].LastError != prev {
			t.Errorf("not-due head changed: %+v", rows[0])
		}
		// Polled once per PollInterval, not in a busy loop.
		if ob.calls > 31 {
			t.Errorf("outbox called %d times in 29 s with 1 s poll", ob.calls)
		}

		runFor(t, d, 2*time.Second)
		if got, want := nt.calls(), []string{"m1", "m2"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
	})
}

// An outbox error is logged at ERROR and the loop continues after PollInterval.
func TestDispatcherOutboxErrorIsLoggedAndRetried(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{
			rows: []domain.Notification{newPending(1, now)},
			err:  []error{errors.New("connection reset")},
		}
		var sentAt time.Time
		nt := &fakeNotifier{fn: func(context.Context, string, int) error {
			sentAt = time.Now()
			return nil
		}}
		logs := &syncBuffer{}
		runFor(t, mustDispatcher(t, testConfig(ob, nt, logs)), testPoll+testPoll/2)

		if got, want := nt.calls(), []string{"m1"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
		if want := now.Add(testPoll); !sentAt.Equal(want) {
			t.Errorf("sent at %v, want %v (one poll interval after the error)", sentAt, want)
		}
		lines := logs.lines(t)
		if len(lines) == 0 || lines[0]["level"] != "ERROR" || lines[0]["error"] != "connection reset" {
			t.Errorf("first log line = %v, want ERROR with the outbox error", lines)
		}
	})
}

// Send gets the notification metadata (S-2) and a TELEGRAM_TIMEOUT deadline.
func TestDispatcherSendContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		n := newPending(1, now)
		n.Kind = domain.NotificationFlappingStart
		ob := &fakeOutbox{rows: []domain.Notification{n}}
		var gotMeta meta
		var gotDeadline time.Time
		nt := &fakeNotifier{fn: func(ctx context.Context, _ string, _ int) error {
			gotMeta, _ = metaFrom(ctx)
			gotDeadline, _ = ctx.Deadline()
			return nil
		}}
		runFor(t, mustDispatcher(t, testConfig(ob, nt, nil)), time.Second/2)

		if gotMeta.kind != domain.NotificationFlappingStart || gotMeta.siteID != n.SiteID {
			t.Errorf("Send meta = %+v, want kind flapping_start site %d", gotMeta, n.SiteID)
		}
		if want := now.Add(testTimeout); !gotDeadline.Equal(want) {
			t.Errorf("Send deadline = %v, want %v", gotDeadline, want)
		}
	})
}

// A slow send hits TELEGRAM_TIMEOUT and is retried as a retryable failure.
func TestDispatcherSendTimeoutIsRetryable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now)}}
		nt := &fakeNotifier{fn: func(ctx context.Context, _ string, call int) error {
			if call == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}}
		d := mustDispatcher(t, testConfig(ob, nt, nil))
		runFor(t, d, testTimeout+time.Second)
		rows := ob.snapshot()
		if rows[0].State != domain.NotificationPending || rows[0].Attempts != 1 ||
			*rows[0].LastError != context.DeadlineExceeded.Error() {
			t.Errorf("after timeout: %+v", rows[0])
		}
	})
}

// Shutdown waits for the send in progress and commits its outcome (SPEC §12.2
// step 6); nothing further is sent.
func TestDispatcherStopsAfterCurrentSend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now), newPending(2, now)}}
		var sendCtxErr error
		nt := &fakeNotifier{delay: 3 * time.Second, fn: func(ctx context.Context, _ string, _ int) error {
			sendCtxErr = ctx.Err()
			return nil
		}}
		d := mustDispatcher(t, testConfig(ob, nt, nil))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.Run(ctx)
		}()
		time.Sleep(time.Second) // first send in progress
		cancel()
		<-done

		if sendCtxErr != nil {
			t.Errorf("send context was cancelled by shutdown: %v", sendCtxErr)
		}
		if got, want := nt.calls(), []string{"m1"}; !slices.Equal(got, want) {
			t.Errorf("send calls = %v, want %v", got, want)
		}
		rows := ob.snapshot()
		if rows[0].State != domain.NotificationSent || rows[1].State != domain.NotificationPending {
			t.Errorf("states = %q, %q, want sent, pending", rows[0].State, rows[1].State)
		}
	})
}

// A cancelled context before the send starts leaves the head unchanged.
func TestDispatcherCancelledBeforeSendLeavesRow(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now)}}
	nt := &fakeNotifier{}
	d := mustDispatcher(t, testConfig(ob, nt, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if d.step(ctx) {
		t.Error("step() = true with a cancelled context, want false")
	}
	if got := nt.calls(); len(got) != 0 {
		t.Errorf("send calls = %v, want none", got)
	}
	if rows := ob.snapshot(); rows[0].State != domain.NotificationPending || rows[0].Attempts != 0 {
		t.Errorf("row changed: %+v", rows[0])
	}
}

// NFR-5: with the notifier down for 10 minutes, every message is delivered at
// most 6 minutes after it recovers.
func TestDispatcherDeliversAfterOutage(t *testing.T) {
	t.Parallel()
	for _, jitter := range []float64{0, 0.5, 0.999} {
		t.Run(fmt.Sprintf("jitter=%v", jitter), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now().UTC()
				recovery := start.Add(10 * time.Minute)
				ob := &fakeOutbox{}
				var delivered []time.Time
				var mu sync.Mutex
				nt := &fakeNotifier{fn: func(context.Context, string, int) error {
					if time.Now().Before(recovery) {
						return errors.New("telegram 503: service unavailable")
					}
					mu.Lock()
					delivered = append(delivered, time.Now())
					mu.Unlock()
					return nil
				}}
				cfg := testConfig(ob, nt, nil)
				cfg.Rand = func() float64 { return jitter }
				d := mustDispatcher(t, cfg)

				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					d.Run(ctx)
				}()
				// Notifications keep arriving during the outage, one per minute.
				for i := range int64(10) {
					ob.mu.Lock()
					ob.rows = append(ob.rows, newPending(i+1, time.Now().UTC()))
					ob.mu.Unlock()
					time.Sleep(time.Minute)
				}
				time.Sleep(7 * time.Minute)
				cancel()
				<-done

				for _, n := range ob.snapshot() {
					if n.State != domain.NotificationSent {
						t.Errorf("notification %d state = %q, want sent", n.ID, n.State)
					}
				}
				if len(delivered) != 10 {
					t.Fatalf("delivered %d, want 10", len(delivered))
				}
				for i, at := range delivered {
					if late := at.Sub(recovery); late > 6*time.Minute {
						t.Errorf("notification %d delivered %v after recovery, want ≤ 6m", i+1, late)
					}
				}
			})
		})
	}
}

// sendsTotal sums every series of a send counter vector.
func sendsTotal(t *testing.T, v *prometheus.CounterVec) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(v)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var sum float64
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			sum += m.GetCounter().GetValue()
		}
	}
	return sum
}

func newSendsVec() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "notifications_send_total"}, []string{"kind", "outcome"})
}

// notifications_send_total counts committed delivery attempts by kind and
// outcome; an expired notification is not a delivery attempt.
func TestDispatcherSendMetrics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		retried := newPending(1, now) // down: transient error, then sent
		permanent := newPending(2, now)
		permanent.Kind = domain.NotificationUp
		expired := newPending(3, now.Add(-25*time.Hour))
		expired.Kind = domain.NotificationFlappingStart
		ob := &fakeOutbox{rows: []domain.Notification{retried, permanent, expired}}
		nt := &fakeNotifier{fn: func(_ context.Context, text string, call int) error {
			switch {
			case text == "m1" && call == 1:
				return errors.New("connection refused")
			case text == "m2":
				return &PermanentError{Status: 400, Description: "Bad Request"}
			}
			return nil
		}}
		sends := newSendsVec()
		cfg := testConfig(ob, nt, nil)
		cfg.Metrics = DispatcherMetrics{Sends: sends}
		runFor(t, mustDispatcher(t, cfg), time.Minute)

		want := map[[2]string]float64{
			{"down", "retry"}: 1,
			{"down", "sent"}:  1,
			{"up", "failed"}:  1,
		}
		for k, v := range want {
			if got := testutil.ToFloat64(sends.WithLabelValues(k[0], k[1])); got != v {
				t.Errorf("notifications_send_total{kind=%s,outcome=%s} = %v, want %v", k[0], k[1], got, v)
			}
		}
		if got := sendsTotal(t, sends); got != 3 {
			t.Errorf("notifications_send_total (all) = %v, want 3", got)
		}
		if got := ob.snapshot()[2].State; got != domain.NotificationFailed {
			t.Errorf("expired notification state = %q, want failed", got)
		}
	})
}

// A send whose outcome is not committed is not counted.
func TestDispatcherSendMetricsFailedCommit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		ob := &fakeOutbox{rows: []domain.Notification{newPending(1, now)}, commitErr: errors.New("commit failed")}
		nt := &fakeNotifier{}
		sends := newSendsVec()
		cfg := testConfig(ob, nt, nil)
		cfg.Metrics = DispatcherMetrics{Sends: sends}
		runFor(t, mustDispatcher(t, cfg), time.Second/2)

		if len(nt.calls()) == 0 {
			t.Fatal("notifier was not called")
		}
		if got := sendsTotal(t, sends); got != 0 {
			t.Errorf("notifications_send_total = %v, want 0 for an uncommitted outcome", got)
		}
	})
}

func TestDispatcherMetricsZeroValueIsSafe(t *testing.T) {
	t.Parallel()
	DispatcherMetrics{}.withDefaults().Sends.WithLabelValues("down", "sent").Inc()
}
