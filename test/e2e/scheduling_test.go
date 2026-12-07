//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// siteCreatedAt reads sites.created_at at full database precision.
func siteCreatedAt(t *testing.T, db *pgxpool.Pool, siteID int64) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	var at time.Time
	if err := db.QueryRow(ctx, `SELECT created_at FROM sites WHERE id = $1`, siteID).Scan(&at); err != nil {
		t.Fatalf("query created_at: %v", err)
	}
	return at
}

// FR-10 AC4: five sites with interval 2 s against a target that answers
// immediately each get 9–11 checks in the 20 s after their creation.
func TestSchedulingCadence(t *testing.T) {
	const (
		sites    = 5
		interval = 2 * time.Second
		window   = 20 * time.Second
	)
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	ids := make([]int64, sites)
	created := make([]time.Time, sites)
	for i := range ids {
		s := svc.api.CreateSite(map[string]any{
			"url":              fmt.Sprintf("%ssite-%d", tg.URL(), i),
			"interval_seconds": int(interval / time.Second),
			"timeout_seconds":  1,
		})
		ids[i] = s.ID
		created[i] = siteCreatedAt(t, db, s.ID)
	}

	// Observe until every site has a check past the end of its window, so
	// the window is complete without a fixed sleep.
	waitFor(t, window+10*time.Second, func() bool {
		for i, id := range ids {
			checks := siteChecks(t, db, id)
			if len(checks) == 0 || checks[len(checks)-1].CheckedAt.Before(created[i].Add(window)) {
				return false
			}
		}
		return true
	})

	for i, id := range ids {
		n := 0
		for _, c := range siteChecks(t, db, id) {
			if c.CheckedAt.Before(created[i].Add(window)) {
				n++
				if !c.Success {
					t.Errorf("site %d: check at %s failed, want every check to succeed", id, c.CheckedAt)
				}
			}
		}
		if n < 9 || n > 11 {
			t.Errorf("site %d: %d checks in the %v after creation, want 9–11", id, n, window)
		}
	}
}

// FR-10 AC5: a new enabled site gets its first checks row within
// SCHEDULER_TICK + 1 s of creation when the target answers immediately.
func TestSchedulingFirstCheck(t *testing.T) {
	tick := e2eConfig().SchedulerTick
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	createdAt := siteCreatedAt(t, db, s.ID)

	var first storedCheck
	waitFor(t, tick+5*time.Second, func() bool {
		checks := siteChecks(t, db, s.ID)
		if len(checks) == 0 {
			return false
		}
		first = checks[0]
		return true
	})

	limit := tick + time.Second
	if d := first.CheckedAt.Sub(createdAt); d < 0 || d > limit {
		t.Errorf("first check at %s, site created at %s: delay %v, want 0 ≤ delay ≤ %v",
			first.CheckedAt, createdAt, d, limit)
	}
}
