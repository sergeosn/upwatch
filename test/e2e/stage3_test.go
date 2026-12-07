//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sergeosn/upwatch/internal/config"
)

// storedNotification is one row of the notifications table.
type storedNotification struct {
	Kind     string
	State    string
	Attempts int
	Message  string
}

// siteNotifications returns every stored notification of a site in outbox
// (id) order.
func siteNotifications(t *testing.T, db *pgxpool.Pool, siteID int64) []storedNotification {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	rows, err := db.Query(ctx,
		`SELECT kind, state, attempts, message FROM notifications WHERE site_id = $1 ORDER BY id`, siteID)
	if err != nil {
		t.Fatalf("query notifications: %v", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (storedNotification, error) {
		var n storedNotification
		err := r.Scan(&n.Kind, &n.State, &n.Attempts, &n.Message)
		return n, err
	})
	if err != nil {
		t.Fatalf("read notifications: %v", err)
	}
	return out
}

// waitAllSent waits until the site has exactly n notifications, all sent,
// and returns them.
func waitAllSent(t *testing.T, db *pgxpool.Pool, siteID int64, n int, timeout time.Duration) []storedNotification {
	t.Helper()
	var rows []storedNotification
	waitFor(t, timeout, func() bool {
		rows = siteNotifications(t, db, siteID)
		if len(rows) != n {
			return false
		}
		for _, r := range rows {
			if r.State != "sent" {
				return false
			}
		}
		return true
	})
	return rows
}

// assertDelivered checks that the fake received exactly the stored messages,
// in outbox order, and that their kinds are want.
func assertDelivered(t *testing.T, got []telegramMessage, stored []storedNotification, want []string) {
	t.Helper()
	if kinds := messageKinds(got); !slices.Equal(kinds, want) {
		t.Fatalf("Telegram messages = %v, want %v", kinds, want)
	}
	if len(stored) != len(got) {
		t.Fatalf("stored notifications = %d, delivered = %d", len(stored), len(got))
	}
	for i := range stored {
		if stored[i].Kind != want[i] || stored[i].Message != got[i].Text {
			t.Errorf("notification %d: stored kind %q message %q; delivered %q",
				i, stored[i].Kind, stored[i].Message, got[i].Text)
		}
	}
}

// waitStatus waits up to 20 s until the API shows the site with status.
func waitStatus(t *testing.T, svc *service, id int64, status string) {
	t.Helper()
	waitFor(t, 20*time.Second, func() bool { return svc.api.GetSite(id).Status == status })
}

// siteFlapping reads sites.flapping and sites.status_changed_at.
func siteFlapping(t *testing.T, db *pgxpool.Pool, siteID int64) (bool, time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	var flapping bool
	var changed time.Time
	err := db.QueryRow(ctx, `SELECT flapping, status_changed_at FROM sites WHERE id = $1`, siteID).
		Scan(&flapping, &changed)
	if err != nil {
		t.Fatalf("query flapping: %v", err)
	}
	return flapping, changed
}

// E2E-2 Stage 3 part (SPEC §13.3), FR-19, FR-20, NFR-18: unknown → up sends
// nothing; the down message reaches Telegram ≤ 6 s after the target starts
// failing (interval 1 s, timeout 1 s, CHECK_RETRIES 0); recovery sends up.
func TestE2E2Stage3Notifications(t *testing.T) {
	const maxDetection = 6 * time.Second // NFR-18 bound asserted by SPEC
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitStatus(t, svc, s.ID, "up")
	if n := siteNotifications(t, db, s.ID); len(n) != 0 {
		t.Fatalf("notifications after unknown → up = %+v, want none (SPEC §9.1)", n)
	}

	switched := time.Now()
	tg.SetStatus(http.StatusInternalServerError)
	msgs := svc.telegram.waitMessages(t, maxDetection, 1)
	if latency := msgs[0].At.Sub(switched); latency > maxDetection {
		t.Errorf("down message received %v after the switch, want ≤ %v", latency, maxDetection)
	}
	if kind := messageKind(msgs[0].Text); kind != "down" {
		t.Fatalf("first message kind = %q, want down: %q", kind, msgs[0].Text)
	}
	lines := strings.Split(msgs[0].Text, "\n")
	if len(lines) != 5 || lines[1] != tg.URL() ||
		!strings.HasPrefix(lines[3], "Reason: http_status: ") || lines[4] != "Failed checks: 3" {
		t.Errorf("down message = %q, want SPEC §9.3 layout for %s with 3 failed checks", msgs[0].Text, tg.URL())
	}

	tg.SetStatus(http.StatusOK)
	stored := waitAllSent(t, db, s.ID, 2, 20*time.Second)
	got := svc.telegram.Messages()
	assertDelivered(t, got, stored, []string{"down", "up"})
	if lines := strings.Split(got[1].Text, "\n"); len(lines) != 4 || lines[1] != tg.URL() ||
		!strings.HasPrefix(lines[2], "Recovered: ") || !strings.HasPrefix(lines[3], "Downtime: ") {
		t.Errorf("up message = %q, want SPEC §9.3 layout for %s", got[1].Text, tg.URL())
	}
	for i, n := range stored {
		if n.Attempts != 1 {
			t.Errorf("notification %d (%s): attempts = %d, want 1 with a healthy Telegram", i, n.Kind, n.Attempts)
		}
	}
}

// E2E-3 (SPEC §13.3), FR-21 AC1, AC5, NFR-5: Telegram answers 500 while the
// site goes down and recovers. Nothing is delivered during the outage; once
// Telegram returns, the down message arrives after more than one attempt
// and before the up message queued behind it.
func TestE2E3TelegramOutage(t *testing.T) {
	const outage = 5 * time.Second
	svc := startApp(t, func(c *config.Config) {
		// Short retries so the backlog drains within seconds of recovery.
		c.NotifyBackoffBase = 100 * time.Millisecond
		c.NotifyBackoffMax = time.Second
	})
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitStatus(t, svc, s.ID, "up")

	outageStart := time.Now()
	svc.telegram.SetStatus(http.StatusInternalServerError)
	tg.SetStatus(http.StatusInternalServerError)
	waitStatus(t, svc, s.ID, "down")
	tg.SetStatus(http.StatusOK)
	waitStatus(t, svc, s.ID, "up")

	// Telegram stays down for the 5 s of the scenario, and at least until
	// the up notification is queued behind the failing down one, so the
	// order assertion covers a real backlog.
	waitFor(t, 5*time.Second, func() bool { return len(siteNotifications(t, db, s.ID)) == 2 })
	waitFor(t, outage+time.Second, func() bool {
		return time.Since(outageStart) >= outage && svc.telegram.Failed() >= 2
	})
	if msgs := svc.telegram.Messages(); len(msgs) != 0 {
		t.Fatalf("messages accepted during the outage: %v", messageKinds(msgs))
	}
	for i, n := range siteNotifications(t, db, s.ID) {
		if n.State != "pending" {
			t.Fatalf("notification %d (%s) state = %q during the outage, want pending", i, n.Kind, n.State)
		}
	}

	restored := time.Now()
	svc.telegram.SetStatus(http.StatusOK)
	stored := waitAllSent(t, db, s.ID, 2, 5*time.Second)
	got := svc.telegram.Messages()
	assertDelivered(t, got, stored, []string{"down", "up"})
	if got[0].At.Before(restored) {
		t.Errorf("down message accepted at %v, before Telegram returned at %v", got[0].At, restored)
	}
	if stored[0].Attempts <= 1 {
		t.Errorf("down notification attempts = %d, want > 1", stored[0].Attempts)
	}
}

// E2E-5 (SPEC §13.3), FR-18 AC1–AC3: with FLAP_THRESHOLD = 4 and
// FLAP_WINDOW = 20 s (PLAN S-1), four transitions send down, up, down and
// flapping_start; after 20 s without a transition flapping_end follows.
func TestE2E5Flapping(t *testing.T) {
	const window = 20 * time.Second
	svc := startApp(t, func(c *config.Config) {
		c.FlapThreshold = 4
		c.FlapWindow = window
	})
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitStatus(t, svc, s.ID, "up") // unknown → up is not a transition (SPEC §6.5)

	for _, step := range []struct {
		code   int
		status string
	}{
		{http.StatusInternalServerError, "down"}, // transition 1
		{http.StatusOK, "up"},                    // transition 2
		{http.StatusInternalServerError, "down"}, // transition 3
		{http.StatusOK, "up"},                    // transition 4 → flapping_start
	} {
		tg.SetStatus(step.code)
		waitStatus(t, svc, s.ID, step.status)
	}

	stored := waitAllSent(t, db, s.ID, 4, 5*time.Second)
	got := svc.telegram.Messages()
	assertDelivered(t, got, stored, []string{"down", "up", "down", "flapping_start"})
	start := got[3].Text
	if !strings.Contains(start, "State changed 4 times in 20s.") || !strings.HasSuffix(start, "\nCurrent status: UP") {
		t.Errorf("flapping_start message = %q, want 4 transitions in 20s and current status UP", start)
	}
	flapping, lastChange := siteFlapping(t, db, s.ID)
	if !flapping {
		t.Fatal("site flapping = false after flapping_start, want true")
	}

	stored = waitAllSent(t, db, s.ID, 5, window+10*time.Second)
	got = svc.telegram.Messages()
	assertDelivered(t, got, stored, []string{"down", "up", "down", "flapping_start", "flapping_end"})
	end := got[4].Text
	if !strings.Contains(end, "No state changes for 20s.") || !strings.HasSuffix(end, "\nCurrent status: UP") {
		t.Errorf("flapping_end message = %q, want 20s window and current status UP", end)
	}
	if stable := got[4].At.Sub(lastChange); stable < window {
		t.Errorf("flapping_end received %v after the last transition, want ≥ %v", stable, window)
	}
	if flapping, _ := siteFlapping(t, db, s.ID); flapping {
		t.Error("site flapping = true after flapping_end, want false")
	}
}
