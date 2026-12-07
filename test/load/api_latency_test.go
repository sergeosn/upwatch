//go:build load

package load

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// NFR-3 scenario and thresholds.
const (
	apiClients      = 10
	apiDuration     = 60 * time.Second
	historyChecks   = 43_200 // 30 days at 60 s
	historyInterval = 60 * time.Second

	listPath     = "/api/v1/sites?limit=50"
	maxListP95   = 50 * time.Millisecond
	maxUptimeP95 = 150 * time.Millisecond
)

// TestAPILatency is the NFR-3 scenario: 1000 sites, one of them with 43 200
// checks, 10 concurrent clients for 60 s alternating the site list and the
// 30-day uptime of the site with the history.
func TestAPILatency(t *testing.T) {
	db, bin := setup(t)
	siteID := seedHistory(t, db.DSN())
	p := startApp(t, bin, appEnv(db.DSN()))
	uptimePath := fmt.Sprintf("/api/v1/sites/%d/uptime?period=30d", siteID)

	type result struct {
		list, uptime []time.Duration
		errs         []string
	}
	results := make([]result, apiClients)
	client := newHTTPClient(apiClients)
	ctx, cancel := context.WithTimeout(t.Context(), apiDuration)
	defer cancel()

	var wg sync.WaitGroup
	for c := range apiClients {
		wg.Go(func() {
			res := &results[c]
			for i := c; ctx.Err() == nil; i++ { // clients start on different endpoints
				path := listPath
				if i%2 == 1 {
					path = uptimePath
				}
				start := time.Now()
				code, _, err := get(ctx, client, p.base+path)
				took := time.Since(start)
				if ctx.Err() != nil {
					return // a request cut off by the end of the run is not a sample
				}
				if err != nil || code != http.StatusOK {
					res.errs = append(res.errs, fmt.Sprintf("GET %s: code %d, err %v", path, code, err))
					continue
				}
				if path == listPath {
					res.list = append(res.list, took)
				} else {
					res.uptime = append(res.uptime, took)
				}
			}
		})
	}
	wg.Wait()

	var list, uptime []time.Duration
	var errs []string
	for _, r := range results {
		list = append(list, r.list...)
		uptime = append(uptime, r.uptime...)
		errs = append(errs, r.errs...)
	}
	slices.Sort(list)
	slices.Sort(uptime)

	r := &report{title: "NFR-3 API latency"}
	r.note("scenario: %d sites, site %d with %d checks, %d clients for %v", siteCount, siteID, historyChecks, apiClients, apiDuration)
	for _, e := range []struct {
		name    string
		samples []time.Duration
		limit   time.Duration
	}{
		{"GET " + listPath, list, maxListP95},
		{"GET /api/v1/sites/{id}/uptime?period=30d", uptime, maxUptimeP95},
	} {
		p95 := durationPercentile(e.samples, 0.95)
		r.note("%s: %d requests, p50 %v, p95 %v, p99 %v, max %v", e.name, len(e.samples),
			ms(durationPercentile(e.samples, 0.5)), ms(p95), ms(durationPercentile(e.samples, 0.99)),
			ms(durationPercentile(e.samples, 1)))
		r.add(e.name+" p95", ms(p95).String(), "≤ "+e.limit.String(), len(e.samples) > 0 && p95 <= e.limit)
	}
	r.add("failed requests", fmt.Sprint(len(errs)), "0", len(errs) == 0)

	t.Log(r.String())
	for i, e := range errs {
		if i == 10 {
			t.Logf("... and %d more failed requests", len(errs)-10)
			break
		}
		t.Log(e)
	}
	for _, f := range r.failures() {
		t.Errorf("%s = %s, limit %s", f.name, f.value, f.limit)
	}
}

// ms rounds d to 0.1 ms for the report.
func ms(d time.Duration) time.Duration { return d.Round(100 * time.Microsecond) }

// seedHistory inserts siteCount sites and historyChecks checks for the first
// of them with COPY, and returns that site's id. The sites are not due for a
// day, so the scheduler stays idle and the run measures the API alone; the
// checks cover the last 30 days at 60 s, with every 50th one failed so the
// uptime query has both kinds of rows. ANALYZE then gives the planner the
// statistics autovacuum would gather in a service that has been running.
func seedHistory(t *testing.T, dsn string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	now := time.Now().UTC().Truncate(time.Microsecond)
	notDue := now.Add(24 * time.Hour)
	sites := make([][]any, siteCount)
	for i := range sites {
		sites[i] = []any{
			fmt.Sprintf("seed-%04d", i), fmt.Sprintf("http://127.0.0.1:9/s/%d", i),
			int32(historyInterval / time.Second), int32(10), true, "up",
			now, now, notDue, now, now,
		}
	}
	n, err := conn.CopyFrom(ctx, pgx.Identifier{"sites"},
		[]string{
			"name", "url", "interval_seconds", "timeout_seconds", "enabled", "status",
			"status_changed_at", "last_checked_at", "next_check_at", "created_at", "updated_at",
		},
		pgx.CopyFromRows(sites))
	if err != nil || n != siteCount {
		t.Fatalf("copy sites: %d rows, %v", n, err)
	}

	var siteID int64
	if err := conn.QueryRow(ctx, `SELECT min(id) FROM sites`).Scan(&siteID); err != nil {
		t.Fatalf("first site id: %v", err)
	}
	checks := make([][]any, historyChecks)
	for i := range checks {
		at := now.Add(-time.Duration(i+1) * historyInterval)
		if i%50 == 49 {
			checks[i] = []any{siteID, at, false, nil, nil, "timeout", "timeout after 10s", int16(2)}
			continue
		}
		checks[i] = []any{siteID, at, true, int16(200), int32(150 + i%100), nil, nil, int16(1)}
	}
	n, err = conn.CopyFrom(ctx, pgx.Identifier{"checks"},
		[]string{"site_id", "checked_at", "success", "status_code", "response_time_ms", "error_kind", "error", "attempts"},
		pgx.CopyFromRows(checks))
	if err != nil || n != historyChecks {
		t.Fatalf("copy checks: %d rows, %v", n, err)
	}
	if _, err := conn.Exec(ctx, `ANALYZE sites, checks`); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	return siteID
}
