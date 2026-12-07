//go:build integration

package postgres

import (
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// setStatus sets a site's status directly.
func setStatus(t *testing.T, conn *pgx.Conn, id int64, status domain.Status) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), `UPDATE sites SET status = $2 WHERE id = $1`, id, string(status)); err != nil {
		t.Fatalf("set status of site %d: %v", id, err)
	}
}

// statsFixture creates sites covering every status × enabled combination of
// interest and returns their ids: up, down, unknown (all enabled) and a
// disabled site that is up.
func statsFixture(t *testing.T) (s *Store, conn *pgx.Conn, up, down, unknown, disabled int64) {
	t.Helper()
	s = newSiteStore(t)
	conn = rawConn(t)
	up = mustCreateSite(t, s, newSite("https://example.com/up", true)).ID
	down = mustCreateSite(t, s, newSite("https://example.com/down", true)).ID
	unknown = mustCreateSite(t, s, newSite("https://example.com/unknown", true)).ID
	disabled = mustCreateSite(t, s, newSite("https://example.com/disabled", false)).ID
	setStatus(t, conn, up, domain.StatusUp)
	setStatus(t, conn, down, domain.StatusDown)
	setStatus(t, conn, disabled, domain.StatusUp)
	return s, conn, up, down, unknown, disabled
}

func TestStatsQueries(t *testing.T) {
	s, conn, up, down, _, _ := statsFixture(t)
	ctx := t.Context()

	rows, err := s.SiteUp(ctx)
	if err != nil {
		t.Fatalf("SiteUp: %v", err)
	}
	wantUp := []metrics.SiteUpRow{{SiteID: up, Up: true}, {SiteID: down, Up: false}}
	if !slices.Equal(rows, wantUp) {
		t.Errorf("SiteUp = %+v, want %+v", rows, wantUp)
	}

	counts, err := s.SiteCounts(ctx)
	if err != nil {
		t.Fatalf("SiteCounts: %v", err)
	}
	wantCounts := []metrics.SiteCountRow{
		{Status: domain.StatusDown, Enabled: true, Count: 1},
		{Status: domain.StatusUnknown, Enabled: true, Count: 1},
		{Status: domain.StatusUp, Enabled: false, Count: 1},
		{Status: domain.StatusUp, Enabled: true, Count: 1},
	}
	if !slices.Equal(counts, wantCounts) {
		t.Errorf("SiteCounts = %+v, want %+v", counts, wantCounts)
	}

	insertOutboxRow(t, conn, outboxRow{siteID: up})
	insertOutboxRow(t, conn, outboxRow{siteID: up})
	insertOutboxRow(t, conn, outboxRow{siteID: down, state: domain.NotificationSent, sentAt: &siteTestNow})
	insertOutboxRow(t, conn, outboxRow{siteID: down, state: domain.NotificationFailed})
	pending, err := s.PendingNotifications(ctx)
	if err != nil {
		t.Fatalf("PendingNotifications: %v", err)
	}
	if pending != 2 {
		t.Errorf("PendingNotifications = %d, want 2", pending)
	}

	ps := s.PoolStat()
	if ps.Total < 1 || ps.Total > 4 || ps.Acquired != 0 || ps.Idle != ps.Total {
		t.Errorf("PoolStat = %+v, want 1..4 idle connections and none acquired", ps)
	}
}

func TestStatsEmptyDatabase(t *testing.T) {
	s := newSiteStore(t)
	ctx := t.Context()

	if rows, err := s.SiteUp(ctx); err != nil || len(rows) != 0 {
		t.Errorf("SiteUp = %v, %v; want empty", rows, err)
	}
	if counts, err := s.SiteCounts(ctx); err != nil || len(counts) != 0 {
		t.Errorf("SiteCounts = %v, %v; want empty", counts, err)
	}
	if n, err := s.PendingNotifications(ctx); err != nil || n != 0 {
		t.Errorf("PendingNotifications = %d, %v; want 0", n, err)
	}
}

// A deleted site disappears from upwatch_site_up on the next gather (SPEC §10).
func TestStatsCollectorDeletedSiteDisappears(t *testing.T) {
	s, _, up, down, _, _ := statsFixture(t)

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(metrics.NewDBCollector(s, slog.New(slog.DiscardHandler)))

	before := `
# HELP upwatch_site_up 1 = up, 0 = down; only enabled sites with a known status.
# TYPE upwatch_site_up gauge
upwatch_site_up{site_id="1"} 1
upwatch_site_up{site_id="2"} 0
`
	if up != 1 || down != 2 {
		t.Fatalf("fixture ids = %d, %d; want 1, 2", up, down)
	}
	if err := testutil.GatherAndCompare(reg, strings.NewReader(before), "upwatch_site_up"); err != nil {
		t.Fatalf("before delete: %v", err)
	}

	if err := s.DeleteSite(t.Context(), down); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	after := `
# HELP upwatch_site_up 1 = up, 0 = down; only enabled sites with a known status.
# TYPE upwatch_site_up gauge
upwatch_site_up{site_id="1"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(after), "upwatch_site_up"); err != nil {
		t.Errorf("after delete: %v", err)
	}
	sites := `
# HELP upwatch_sites Site counts by status and enabled flag.
# TYPE upwatch_sites gauge
upwatch_sites{enabled="false",status="down"} 0
upwatch_sites{enabled="false",status="unknown"} 0
upwatch_sites{enabled="false",status="up"} 1
upwatch_sites{enabled="true",status="down"} 0
upwatch_sites{enabled="true",status="unknown"} 1
upwatch_sites{enabled="true",status="up"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(sites), "upwatch_sites"); err != nil {
		t.Errorf("sites after delete: %v", err)
	}
}

// Database failures are returned as errors.
func TestStatsReportErrors(t *testing.T) {
	s := newSiteStore(t)
	s.Close()
	ctx := t.Context()

	if _, err := s.SiteUp(ctx); err == nil {
		t.Error("SiteUp on closed store: nil error")
	}
	if _, err := s.SiteCounts(ctx); err == nil {
		t.Error("SiteCounts on closed store: nil error")
	}
	if _, err := s.PendingNotifications(ctx); err == nil {
		t.Error("PendingNotifications on closed store: nil error")
	}
}
