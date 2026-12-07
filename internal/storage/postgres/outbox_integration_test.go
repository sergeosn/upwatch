//go:build integration

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/notify"
)

// outboxRow is a notification inserted directly by a test.
type outboxRow struct {
	siteID    int64
	kind      domain.NotificationKind
	message   string
	state     domain.NotificationState
	attempts  int
	next      time.Time
	lastError *string
	created   time.Time
	sentAt    *time.Time
}

// insertOutboxRow inserts r and returns its id.
func insertOutboxRow(t *testing.T, conn *pgx.Conn, r outboxRow) int64 {
	t.Helper()
	if r.kind == "" {
		r.kind = domain.NotificationDown
	}
	if r.state == "" {
		r.state = domain.NotificationPending
	}
	if r.message == "" {
		r.message = "message"
	}
	if r.next.IsZero() {
		r.next = siteTestNow
	}
	if r.created.IsZero() {
		r.created = siteTestNow
	}
	var id int64
	if err := conn.QueryRow(t.Context(),
		`INSERT INTO notifications (site_id, kind, message, state, attempts, next_attempt_at, last_error, created_at, sent_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`,
		r.siteID, string(r.kind), r.message, string(r.state), r.attempts, r.next, r.lastError, r.created, r.sentAt).
		Scan(&id); err != nil {
		t.Fatalf("insert notification: %v", err)
	}
	return id
}

// readNotification returns the notification id.
func readNotification(t *testing.T, conn *pgx.Conn, id int64) domain.Notification {
	t.Helper()
	var (
		n           domain.Notification
		kind, state string
	)
	if err := conn.QueryRow(t.Context(),
		`SELECT id, site_id, incident_id, kind, message, state, attempts, next_attempt_at, last_error, created_at, sent_at
		 FROM notifications WHERE id = $1`, id).
		Scan(&n.ID, &n.SiteID, &n.IncidentID, &kind, &n.Message, &state, &n.Attempts,
			&n.NextAttemptAt, &n.LastError, &n.CreatedAt, &n.SentAt); err != nil {
		t.Fatalf("read notification %d: %v", id, err)
	}
	n.Kind, n.State = domain.NotificationKind(kind), domain.NotificationState(state)
	return n
}

// assertUnchanged fails when the stored notification differs from before.
func assertUnchanged(t *testing.T, conn *pgx.Conn, before domain.Notification) {
	t.Helper()
	after := readNotification(t, conn, before.ID)
	if after.State != before.State || after.Attempts != before.Attempts ||
		!after.NextAttemptAt.Equal(before.NextAttemptAt) || !equalPtr(after.LastError, before.LastError) ||
		(after.SentAt == nil) != (before.SentAt == nil) {
		t.Errorf("notification %d changed: got %+v, want %+v", before.ID, after, before)
	}
}

func equalPtr[T comparable](a, b *T) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// newOutboxStore returns a store on a fresh database, a raw connection and
// one site.
func newOutboxStore(t *testing.T) (*Store, *pgx.Conn, domain.Site) {
	t.Helper()
	s := newResultStore(t, clock.NewFake(siteTestNow))
	conn := rawConn(t)
	return s, conn, mustCreateSite(t, s, newSite("https://example.com/a", true))
}

// An empty outbox (or one with only sent/failed rows) commits, does not call
// fn and returns ok=false.
func TestOutboxWithNextPendingEmpty(t *testing.T) {
	s, conn, site := newOutboxStore(t)

	call := func(n domain.Notification) (notify.Outcome, error) {
		t.Errorf("fn called with notification %d, want no call", n.ID)
		return notify.Outcome{}, nil
	}
	if ok, err := s.WithNextPending(t.Context(), call); ok || err != nil {
		t.Errorf("WithNextPending(empty) = (%v, %v), want (false, nil)", ok, err)
	}

	insertOutboxRow(t, conn, outboxRow{siteID: site.ID, state: domain.NotificationSent, sentAt: &siteTestNow})
	insertOutboxRow(t, conn, outboxRow{siteID: site.ID, state: domain.NotificationFailed, lastError: ptr("expired")})
	if ok, err := s.WithNextPending(t.Context(), call); ok || err != nil {
		t.Errorf("WithNextPending(no pending) = (%v, %v), want (false, nil)", ok, err)
	}
}

// SPEC §5.2, §9.2: fn gets the pending row with the smallest id, every column
// mapped; sent/failed rows before it are skipped. A sent outcome is persisted
// with attempts + 1, sent_at and a NULL last_error.
func TestOutboxWithNextPendingPassesOldestAndPersistsSent(t *testing.T) {
	s, conn, site := newOutboxStore(t)

	insertOutboxRow(t, conn, outboxRow{siteID: site.ID, state: domain.NotificationSent, sentAt: &siteTestNow})
	insertOutboxRow(t, conn, outboxRow{siteID: site.ID, state: domain.NotificationFailed, lastError: ptr("telegram 400")})
	created := siteTestNow.Add(-time.Minute)
	next := siteTestNow.Add(-30 * time.Second)
	oldest := insertOutboxRow(t, conn, outboxRow{
		siteID: site.ID, kind: domain.NotificationUp, message: "🟢 <b>UP</b>", attempts: 2,
		next: next, created: created, lastError: ptr("telegram 502: bad gateway"),
	})
	newer := insertOutboxRow(t, conn, outboxRow{siteID: site.ID})

	var got []domain.Notification
	sentAt := siteTestNow.Add(time.Second)
	ok, err := s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
		got = append(got, n)
		return notify.Outcome{Attempted: true, State: "sent", NextAttemptAt: sentAt}, nil
	})
	if !ok || err != nil {
		t.Fatalf("WithNextPending = (%v, %v), want (true, nil)", ok, err)
	}
	if len(got) != 1 {
		t.Fatalf("fn called %d times, want 1", len(got))
	}
	n := got[0]
	if n.ID != oldest || n.SiteID != site.ID || n.IncidentID != nil || n.Kind != domain.NotificationUp ||
		n.Message != "🟢 <b>UP</b>" || n.State != domain.NotificationPending || n.Attempts != 2 ||
		!n.NextAttemptAt.Equal(next) || n.NextAttemptAt.Location() != time.UTC ||
		!n.CreatedAt.Equal(created) || n.CreatedAt.Location() != time.UTC ||
		n.LastError == nil || *n.LastError != "telegram 502: bad gateway" || n.SentAt != nil {
		t.Errorf("fn got %+v, want the oldest pending notification %d", n, oldest)
	}

	stored := readNotification(t, conn, oldest)
	if stored.State != domain.NotificationSent || stored.Attempts != 3 || stored.LastError != nil ||
		stored.SentAt == nil || !stored.SentAt.Equal(sentAt) || !stored.NextAttemptAt.Equal(sentAt) {
		t.Errorf("stored after sent = %+v, want state=sent attempts=3 last_error=NULL sent_at=%s", stored, sentAt)
	}

	// The next call takes the next pending row.
	ok, err = s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
		if n.ID != newer {
			t.Errorf("second call got notification %d, want %d", n.ID, newer)
		}
		return notify.Outcome{State: "pending", NextAttemptAt: n.NextAttemptAt}, nil
	})
	if !ok || err != nil {
		t.Fatalf("second WithNextPending = (%v, %v), want (true, nil)", ok, err)
	}
}

// FR-21 AC1, AC3, AC4: retry and failure outcomes are persisted; attempts
// grows only when Attempted; last_error is cut to 512 bytes without splitting
// a UTF-8 character; sent_at stays NULL.
func TestOutboxWithNextPendingPersistsOutcomes(t *testing.T) {
	long := strings.Repeat("a", 511) + "é" + strings.Repeat("b", 100) // "é" spans bytes 512–513

	tests := []struct {
		name         string
		out          notify.Outcome
		wantState    domain.NotificationState
		wantAttempts int
		wantError    *string
	}{
		{
			name:         "retry",
			out:          notify.Outcome{Attempted: true, State: "pending", LastError: "telegram 500"},
			wantState:    domain.NotificationPending,
			wantAttempts: 2,
			wantError:    ptr("telegram 500"),
		},
		{
			name:         "retry with long error",
			out:          notify.Outcome{Attempted: true, State: "pending", LastError: long},
			wantState:    domain.NotificationPending,
			wantAttempts: 2,
			wantError:    ptr(strings.Repeat("a", 511)),
		},
		{
			name:         "permanent failure",
			out:          notify.Outcome{Attempted: true, State: "failed", LastError: "telegram 400: chat not found"},
			wantState:    domain.NotificationFailed,
			wantAttempts: 2,
			wantError:    ptr("telegram 400: chat not found"),
		},
		{
			name:         "expired",
			out:          notify.Outcome{State: "failed", LastError: "expired"},
			wantState:    domain.NotificationFailed,
			wantAttempts: 1,
			wantError:    ptr("expired"),
		},
		{
			name:         "not due",
			out:          notify.Outcome{State: "pending", LastError: "previous"},
			wantState:    domain.NotificationPending,
			wantAttempts: 1,
			wantError:    ptr("previous"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, conn, site := newOutboxStore(t)
			id := insertOutboxRow(t, conn, outboxRow{siteID: site.ID, attempts: 1, lastError: ptr("previous")})
			next := siteTestNow.Add(42 * time.Second)
			out := tt.out
			out.NextAttemptAt = next

			ok, err := s.WithNextPending(t.Context(), func(domain.Notification) (notify.Outcome, error) {
				return out, nil
			})
			if !ok || err != nil {
				t.Fatalf("WithNextPending = (%v, %v), want (true, nil)", ok, err)
			}
			got := readNotification(t, conn, id)
			if got.State != tt.wantState || got.Attempts != tt.wantAttempts ||
				!got.NextAttemptAt.Equal(next) || !equalPtr(got.LastError, tt.wantError) || got.SentAt != nil {
				t.Errorf("stored = {state=%s attempts=%d next=%s last_error=%v sent_at=%v}, want {%s %d %s %v nil}",
					got.State, got.Attempts, got.NextAttemptAt, deref(got.LastError), got.SentAt,
					tt.wantState, tt.wantAttempts, next, deref(tt.wantError))
			}
			if got.LastError != nil && (len(*got.LastError) > maxLastErrorBytes || !utf8.ValidString(*got.LastError)) {
				t.Errorf("last_error has %d bytes (valid UTF-8: %v), want ≤ %d valid bytes",
					len(*got.LastError), utf8.ValidString(*got.LastError), maxLastErrorBytes)
			}
		})
	}
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// An error from fn, an invalid outcome state or a database error rolls back:
// the row is unchanged and the error is returned.
func TestOutboxWithNextPendingRollsBack(t *testing.T) {
	s, conn, site := newOutboxStore(t)
	id := insertOutboxRow(t, conn, outboxRow{siteID: site.ID, attempts: 1, lastError: ptr("previous")})
	before := readNotification(t, conn, id)

	errFn := errors.New("handler failed")
	ok, err := s.WithNextPending(t.Context(), func(domain.Notification) (notify.Outcome, error) {
		return notify.Outcome{Attempted: true, State: "sent", NextAttemptAt: siteTestNow}, errFn
	})
	if ok || !errors.Is(err, errFn) {
		t.Errorf("WithNextPending(fn error) = (%v, %v), want (false, %v)", ok, err, errFn)
	}
	assertUnchanged(t, conn, before)

	ok, err = s.WithNextPending(t.Context(), func(domain.Notification) (notify.Outcome, error) {
		return notify.Outcome{Attempted: true, State: "delivered", NextAttemptAt: siteTestNow}, nil
	})
	if ok || err == nil || !strings.Contains(err.Error(), `invalid outcome state "delivered"`) {
		t.Errorf("WithNextPending(invalid state) = (%v, %v), want an invalid state error", ok, err)
	}
	assertUnchanged(t, conn, before)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := s.WithNextPending(ctx, func(domain.Notification) (notify.Outcome, error) {
		t.Error("fn called with a canceled context")
		return notify.Outcome{}, nil
	}); ok || err == nil {
		t.Errorf("WithNextPending(canceled ctx) = (%v, %v), want a database error", ok, err)
	}

	// A commit failure inside fn's window: cancel the context while fn runs.
	ctx, cancel = context.WithCancel(t.Context())
	ok, err = s.WithNextPending(ctx, func(domain.Notification) (notify.Outcome, error) {
		cancel()
		return notify.Outcome{Attempted: true, State: "sent", NextAttemptAt: siteTestNow}, nil
	})
	if ok || err == nil {
		t.Errorf("WithNextPending(canceled during fn) = (%v, %v), want an error", ok, err)
	}
	assertUnchanged(t, conn, before)

	// The row is still pending and can be handled.
	if ok, err := s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
		if n.ID != id {
			t.Errorf("got notification %d, want %d", n.ID, id)
		}
		return notify.Outcome{State: "pending", NextAttemptAt: n.NextAttemptAt}, nil
	}); !ok || err != nil {
		t.Errorf("WithNextPending after rollbacks = (%v, %v), want (true, nil)", ok, err)
	}
}

// SPEC §9.2: while one caller holds the oldest pending row, a second caller
// skips it (SKIP LOCKED) and gets the next one, or ok=false when there is no
// other pending row; it does not wait for the lock.
func TestOutboxWithNextPendingSkipsLockedRow(t *testing.T) {
	s, conn, site := newOutboxStore(t)
	first := insertOutboxRow(t, conn, outboxRow{siteID: site.ID})

	held := make(chan domain.Notification)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		ok, err := s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
			held <- n
			<-release
			return notify.Outcome{Attempted: true, State: "sent", NextAttemptAt: siteTestNow}, nil
		})
		if err == nil && !ok {
			err = errors.New("first caller found no row")
		}
		done <- err
	}()
	if n := <-held; n.ID != first {
		t.Fatalf("first caller got notification %d, want %d", n.ID, first)
	}

	// Only the locked row is pending: the second caller sees nothing.
	if ok, err := s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
		t.Errorf("second caller got locked notification %d", n.ID)
		return notify.Outcome{}, nil
	}); ok || err != nil {
		t.Errorf("second WithNextPending = (%v, %v), want (false, nil)", ok, err)
	}

	// A newer pending row is handed to the second caller.
	second := insertOutboxRow(t, conn, outboxRow{siteID: site.ID})
	ok, err := s.WithNextPending(t.Context(), func(n domain.Notification) (notify.Outcome, error) {
		if n.ID != second {
			t.Errorf("second caller got notification %d, want %d", n.ID, second)
		}
		return notify.Outcome{Attempted: true, State: "sent", NextAttemptAt: siteTestNow}, nil
	})
	if !ok || err != nil {
		t.Errorf("second WithNextPending = (%v, %v), want (true, nil)", ok, err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first WithNextPending: %v", err)
	}
	for _, id := range []int64{first, second} {
		if n := readNotification(t, conn, id); n.State != domain.NotificationSent || n.Attempts != 1 {
			t.Errorf("notification %d = {state=%s attempts=%d}, want {sent 1}", id, n.State, n.Attempts)
		}
	}
}
