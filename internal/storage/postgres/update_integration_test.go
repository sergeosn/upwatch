//go:build integration

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// setFlapping sets a site's flapping flag directly.
func setFlapping(t *testing.T, conn *pgx.Conn, id int64, flapping bool) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), `UPDATE sites SET flapping = $2 WHERE id = $1`, id, flapping); err != nil {
		t.Fatalf("set flapping of site %d: %v", id, err)
	}
}

// FR-6 AC3: an empty update returns the site unchanged, updated_at included,
// together with its newest check.
func TestUpdateSiteEmptyUpdateChangesNothing(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	recordSequence(t, s, site.ID, siteTestNow, false)
	before := mustGetSite(t, s, site.ID)

	got, err := s.UpdateSite(t.Context(), site.ID, domain.SiteUpdate{}, siteTestNow.Add(time.Hour))
	if err != nil {
		t.Fatalf("UpdateSite({}) error = %v", err)
	}
	if got.LastCheck == nil {
		t.Fatal("UpdateSite({}) LastCheck = nil, want the newest check")
	}
	assertSite(t, "returned site", got, before)
	assertSite(t, "stored site", mustGetSite(t, s, site.ID), before)
}

// FR-6 AC1, AC4: present fields are written, updated_at = now, and a changed
// interval moves next_check_at to min(next_check_at, now + new interval).
func TestUpdateSiteFieldsAndInterval(t *testing.T) {
	now := siteTestNow.Add(time.Hour)
	tests := []struct {
		name      string
		nextCheck time.Time // next_check_at before the update
		update    domain.SiteUpdate
		wantNext  time.Time
		apply     func(*domain.Site)
	}{
		{
			name:      "shorter interval pulls next_check_at in",
			nextCheck: now.Add(time.Hour),
			update:    domain.SiteUpdate{IntervalSeconds: ptr(30)},
			wantNext:  now.Add(30 * time.Second),
			apply:     func(s *domain.Site) { s.IntervalSeconds = 30 },
		},
		{
			name:      "longer interval keeps an earlier next_check_at",
			nextCheck: now.Add(10 * time.Second),
			update:    domain.SiteUpdate{IntervalSeconds: ptr(300)},
			wantNext:  now.Add(10 * time.Second),
			apply:     func(s *domain.Site) { s.IntervalSeconds = 300 },
		},
		{
			name:      "unchanged interval keeps next_check_at",
			nextCheck: now.Add(time.Hour),
			update:    domain.SiteUpdate{IntervalSeconds: ptr(60)},
			wantNext:  now.Add(time.Hour),
			apply:     func(*domain.Site) {},
		},
		{
			name:      "name and timeout",
			nextCheck: now.Add(time.Hour),
			update:    domain.SiteUpdate{Name: ptr("renamed"), TimeoutSeconds: ptr(5)},
			wantNext:  now.Add(time.Hour),
			apply:     func(s *domain.Site) { s.Name, s.TimeoutSeconds = "renamed", 5 },
		},
		{
			name:      "enabled=true on an enabled site keeps next_check_at",
			nextCheck: now.Add(time.Hour),
			update:    domain.SiteUpdate{Enabled: ptr(true)},
			wantNext:  now.Add(time.Hour),
			apply:     func(*domain.Site) {},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newResultStore(t, clock.NewFake(siteTestNow))
			conn := rawConn(t)
			site := mustCreateSite(t, s, newSite("https://example.com/a", true))
			other := mustCreateSite(t, s, newSite("https://example.com/b", true))
			setNextCheckAt(t, conn, site.ID, tt.nextCheck)
			want := mustGetSite(t, s, site.ID)
			otherBefore := mustGetSite(t, s, other.ID)

			got, err := s.UpdateSite(t.Context(), site.ID, tt.update, now)
			if err != nil {
				t.Fatalf("UpdateSite error = %v", err)
			}
			tt.apply(&want)
			want.NextCheckAt = tt.wantNext
			want.UpdatedAt = now
			assertSite(t, "returned site", got, want)
			assertSite(t, "stored site", mustGetSite(t, s, site.ID), want)
			assertSite(t, "other site", mustGetSite(t, s, other.ID), otherBefore)
		})
	}
}

// FR-7 AC1: pausing a down site closes its open incident with
// resolved_at = now and close_reason = paused, and resets the monitoring
// state; history is kept and no check is written.
func TestUpdateSitePauseClosesIncidentAndResetsState(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))
	at := recordSequence(t, s, site.ID, siteTestNow, false, false, false)
	recordSequence(t, s, other.ID, siteTestNow, false, false, false)
	setFlapping(t, conn, site.ID, true)

	before := mustGetSite(t, s, site.ID)
	if before.Status != domain.StatusDown || before.ConsecutiveFailures != 3 || before.StreakStartedAt == nil {
		t.Fatalf("arranged site = %+v, want down with 3 failures and a streak", before)
	}
	open := readIncidents(t, conn, site.ID)
	if len(open) != 1 || open[0].ResolvedAt != nil {
		t.Fatalf("arranged incidents = %+v, want one open", open)
	}
	checksBefore := countChecks(t, conn)

	now := siteTestNow.Add(time.Hour)
	got, err := s.UpdateSite(t.Context(), site.ID, domain.SiteUpdate{Enabled: ptr(false)}, now)
	if err != nil {
		t.Fatalf("UpdateSite(enabled=false) error = %v", err)
	}

	want := before
	want.Enabled = false
	want.Status = domain.StatusUnknown
	want.ConsecutiveFailures = 0
	want.ConsecutiveSuccesses = 0
	want.StreakStartedAt = nil
	want.Flapping = false
	want.UpdatedAt = now
	assertSite(t, "returned site", got, want)
	assertSite(t, "stored site", mustGetSite(t, s, site.ID), want)

	incidents := readIncidents(t, conn, site.ID)
	if len(incidents) != 1 {
		t.Fatalf("incidents after pause = %d, want 1", len(incidents))
	}
	assertIncident(t, "paused incident", incidents[0], domain.Incident{
		ID: open[0].ID, SiteID: site.ID, StartedAt: at[0], Cause: open[0].Cause,
		ResolvedAt: &now, CloseReason: ptr(domain.CloseReasonPaused),
	})
	if n := countChecks(t, conn); n != checksBefore {
		t.Errorf("checks after pause = %d, want %d", n, checksBefore)
	}

	// The other site's incident stays open.
	if oi := readIncidents(t, conn, other.ID); len(oi) != 1 || oi[0].ResolvedAt != nil {
		t.Errorf("other site's incidents = %+v, want one open", oi)
	}
}

// FR-7 AC1 without an open incident: pausing an up site only resets state.
func TestUpdateSitePauseWithoutIncident(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	recordSequence(t, s, site.ID, siteTestNow, true)
	before := mustGetSite(t, s, site.ID)
	if before.Status != domain.StatusUp {
		t.Fatalf("arranged status = %s, want up", before.Status)
	}

	now := siteTestNow.Add(time.Hour)
	got, err := s.UpdateSite(t.Context(), site.ID, domain.SiteUpdate{Enabled: ptr(false)}, now)
	if err != nil {
		t.Fatalf("UpdateSite(enabled=false) error = %v", err)
	}
	want := before
	want.Enabled = false
	want.Status = domain.StatusUnknown
	want.ConsecutiveSuccesses = 0
	want.StreakStartedAt = nil
	want.UpdatedAt = now
	assertSite(t, "paused site", got, want)
	if n := countIncidents(t, conn); n != 0 {
		t.Errorf("incidents = %d, want 0", n)
	}
}

// FR-7 AC3: resuming a disabled site sets next_check_at = now, also when the
// interval changes in the same update.
func TestUpdateSiteResumeSetsNextCheckAtNow(t *testing.T) {
	now := siteTestNow.Add(time.Hour)
	tests := []struct {
		name   string
		update domain.SiteUpdate
		apply  func(*domain.Site)
	}{
		{"enabled only", domain.SiteUpdate{Enabled: ptr(true)}, func(*domain.Site) {}},
		{
			name:   "with interval",
			update: domain.SiteUpdate{Enabled: ptr(true), IntervalSeconds: ptr(30)},
			apply:  func(s *domain.Site) { s.IntervalSeconds = 30 },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newResultStore(t, clock.NewFake(siteTestNow))
			conn := rawConn(t)
			site := mustCreateSite(t, s, newSite("https://example.com/a", false))
			setNextCheckAt(t, conn, site.ID, now.Add(24*time.Hour))
			want := mustGetSite(t, s, site.ID)

			got, err := s.UpdateSite(t.Context(), site.ID, tt.update, now)
			if err != nil {
				t.Fatalf("UpdateSite error = %v", err)
			}
			tt.apply(&want)
			want.Enabled = true
			want.NextCheckAt = now
			want.UpdatedAt = now
			assertSite(t, "resumed site", got, want)
			assertSite(t, "stored site", mustGetSite(t, s, site.ID), want)
		})
	}
}

// enabled=false on a disabled site keeps next_check_at and closes nothing.
func TestUpdateSiteDisableDisabledSite(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	site := mustCreateSite(t, s, newSite("https://example.com/a", false))
	want := mustGetSite(t, s, site.ID)

	now := siteTestNow.Add(time.Hour)
	got, err := s.UpdateSite(t.Context(), site.ID, domain.SiteUpdate{Enabled: ptr(false)}, now)
	if err != nil {
		t.Fatalf("UpdateSite error = %v", err)
	}
	want.UpdatedAt = now
	assertSite(t, "site", got, want)
}

// The pause and the field change are one transaction: a value the schema
// rejects leaves the site and its open incident as they were.
func TestUpdateSiteRollsBackOnConstraintViolation(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	recordSequence(t, s, site.ID, siteTestNow, false, false, false)
	before := mustGetSite(t, s, site.ID)
	incidentsBefore := readIncidents(t, conn, site.ID)

	update := domain.SiteUpdate{Enabled: ptr(false), Name: ptr(strings.Repeat("x", 101))}
	if _, err := s.UpdateSite(t.Context(), site.ID, update, siteTestNow.Add(time.Hour)); err == nil {
		t.Fatal("UpdateSite(name of 101 chars) error = nil, want constraint violation")
	}
	assertSite(t, "site after failed update", mustGetSite(t, s, site.ID), before)
	after := readIncidents(t, conn, site.ID)
	if len(after) != 1 {
		t.Fatalf("incidents after failed update = %d, want 1", len(after))
	}
	assertIncident(t, "incident after failed update", after[0], incidentsBefore[0])
}

// A missing site yields domain.ErrNotFound; database errors are returned.
func TestUpdateSiteNotFoundAndErrors(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	update := domain.SiteUpdate{Name: ptr("x")}

	for _, u := range []domain.SiteUpdate{{}, update} {
		if _, err := s.UpdateSite(t.Context(), site.ID+1, u, siteTestNow); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("UpdateSite(missing, %+v) error = %v, want ErrNotFound", u, err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.UpdateSite(ctx, site.ID, update, siteTestNow); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("UpdateSite(canceled ctx) error = %v, want a database error", err)
	}

	s.Close()
	if _, err := s.UpdateSite(t.Context(), site.ID, update, siteTestNow); err == nil {
		t.Error("UpdateSite(closed store) error = nil, want error")
	}
}
