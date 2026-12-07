//go:build integration

package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
	"github.com/sergeosn/upwatch/migrations"
)

// testDB is the package's one Postgres container (SPEC §13.1), set by TestMain.
var testDB *pgtest.DB

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, &testDB)) }

// versions returns the applied and the latest available migration version of dsn.
func versions(t *testing.T, dsn string) (current, latest int64) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	current, latest, err = p.GetVersions(t.Context())
	if err != nil {
		t.Fatalf("get versions: %v", err)
	}
	return current, latest
}

// tablesExist reports whether every one of the named tables exists in dsn.
func tablesExist(t *testing.T, dsn string, names ...string) bool {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	for _, name := range names {
		var exists bool
		if err := conn.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL", name).Scan(&exists); err != nil {
			t.Fatalf("to_regclass(%s): %v", name, err)
		}
		if !exists {
			return false
		}
	}
	return true
}

func migrate(t *testing.T, dsn, cmd string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Migrate(t.Context(), dsn, cmd, &out); err != nil {
		t.Fatalf("Migrate(%s): %v\noutput:\n%s", cmd, err, out.String())
	}
	return out.String()
}

// FR-32 AC3: up from an empty DB, down to version 0, then up again.
func TestMigrateUpDownUp(t *testing.T) {
	t.Parallel()
	dsn := testDB.EmptyDatabase(t)

	if cur, _ := versions(t, dsn); cur != 0 {
		t.Fatalf("empty database at version %d, want 0", cur)
	}

	out := migrate(t, dsn, MigrateUp)
	cur, latest := versions(t, dsn)
	if latest < 3 || cur != latest {
		t.Fatalf("after up: version %d, want latest %d (≥ 3)", cur, latest)
	}
	if !strings.Contains(out, "OK up") {
		t.Errorf("up report %q lacks an applied migration", out)
	}
	if !tablesExist(t, dsn, "sites", "checks", "incidents", "notifications") {
		t.Fatal("after up: sites/checks/incidents/notifications missing")
	}
	if out := migrate(t, dsn, MigrateUp); !strings.Contains(out, "no migrations to apply") {
		t.Errorf("second up reported %q, want no-op", out)
	}

	// down rolls back one step per call. Version 2 (00003 rolled back) keeps
	// incidents and drops notifications; version 1 (00002 rolled back) keeps
	// the Stage 1 tables and drops incidents.
	for i := int64(0); i < latest; i++ {
		migrate(t, dsn, MigrateDown)
		switch cur, _ := versions(t, dsn); cur {
		case 2:
			if !tablesExist(t, dsn, "sites", "checks", "incidents") || tablesExist(t, dsn, "notifications") {
				t.Fatal("at version 2: want sites, checks and incidents without notifications")
			}
		case 1:
			if !tablesExist(t, dsn, "sites", "checks") || tablesExist(t, dsn, "incidents") {
				t.Fatal("at version 1: want sites and checks without incidents")
			}
		}
	}
	if cur, _ := versions(t, dsn); cur != 0 {
		t.Fatalf("after %d downs: version %d, want 0", latest, cur)
	}
	if tablesExist(t, dsn, "sites") || tablesExist(t, dsn, "checks") {
		t.Fatal("after down to 0: sites/checks still exist")
	}
	if out := migrate(t, dsn, MigrateDown); !strings.Contains(out, "no migrations to roll back") {
		t.Errorf("down at version 0 reported %q, want no-op", out)
	}

	migrate(t, dsn, MigrateUp)
	if cur, _ := versions(t, dsn); cur != latest {
		t.Fatalf("after second up: version %d, want %d", cur, latest)
	}
	if !tablesExist(t, dsn, "sites", "checks", "incidents", "notifications") {
		t.Fatal("after second up: sites/checks/incidents/notifications missing")
	}

	status := migrate(t, dsn, MigrateStatus)
	for _, name := range []string{"00001_sites_checks.sql", "00002_incidents.sql", "00003_notifications.sql"} {
		if !strings.Contains(status, name) {
			t.Errorf("status output %q lacks %s", status, name)
		}
	}
	if !strings.Contains(status, string(goose.StateApplied)) {
		t.Errorf("status output %q lacks an applied migration", status)
	}
}

// pgCheckViolation is the SQLSTATE of a CHECK-constraint violation.
const pgCheckViolation = "23514"

// pgErrCode returns the SQLSTATE and constraint name of err, or empty strings
// when err is not a PostgreSQL error.
func pgErrCode(err error) (code, constraint string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	return "", ""
}

// FR-17 AC3 and SPEC §6.3: at most one open incident per site (partial unique
// index), both CHECKs and the cause limit hold, and deleting a site removes
// its incidents.
func TestIncidentsSchemaConstraints(t *testing.T) {
	testDB.Reset(t)
	conn := rawConn(t)

	newSiteID := func(url string) int64 {
		t.Helper()
		var id int64
		if err := conn.QueryRow(t.Context(),
			`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
			 VALUES ('s', $1, 60, 10, now(), now(), now()) RETURNING id`, url).Scan(&id); err != nil {
			t.Fatalf("insert site: %v", err)
		}
		return id
	}
	site := newSiteID("https://example.com/a")
	other := newSiteID("https://example.com/b")
	start := time.Date(2026, 12, 6, 8, 12, 0, 0, time.UTC)

	insert := func(siteID int64, startedAt time.Time, resolvedAt *time.Time, cause string, reason *string) error {
		_, err := conn.Exec(t.Context(),
			`INSERT INTO incidents (site_id, started_at, resolved_at, cause, close_reason)
			 VALUES ($1, $2, $3, $4, $5)`, siteID, startedAt, resolvedAt, cause, reason)
		return err
	}
	mustInsert := func(siteID int64, startedAt time.Time, resolvedAt *time.Time, reason *string) {
		t.Helper()
		if err := insert(siteID, startedAt, resolvedAt, "timeout: t", reason); err != nil {
			t.Fatalf("insert incident: %v", err)
		}
	}

	resolved := start.Add(3 * time.Minute)
	mustInsert(site, start.Add(-time.Hour), &resolved, ptr(domain.CloseReasonRecovered)) // closed: no conflict
	mustInsert(site, start, nil, nil)                                                    // the one open incident
	mustInsert(other, start, nil, nil)                                                   // another site may have one

	err := insert(site, start.Add(time.Minute), nil, "timeout: t", nil)
	if code, constraint := pgErrCode(err); code != pgUniqueViolation || constraint != "incidents_one_open_per_site" {
		t.Fatalf("second open incident: err = %v (code %q, constraint %q), want unique violation on "+
			"incidents_one_open_per_site", err, code, constraint)
	}

	before := start.Add(-time.Minute)
	for _, tc := range []struct {
		name       string
		resolvedAt *time.Time
		cause      string
		reason     *string
	}{
		{"resolved without reason", &resolved, "c", nil},
		{"reason without resolved", nil, "c", ptr(domain.CloseReasonPaused)},
		{"resolved before started", &before, "c", ptr(domain.CloseReasonRecovered)},
		{"unknown reason", &resolved, "c", ptr("gone")},
		{"cause over 600 bytes", &resolved, strings.Repeat("x", 601), ptr(domain.CloseReasonPaused)},
	} {
		err := insert(other, start, tc.resolvedAt, tc.cause, tc.reason)
		if code, _ := pgErrCode(err); code != pgCheckViolation {
			t.Errorf("%s: err = %v (code %q), want check violation", tc.name, err, code)
		}
	}
	if err := insert(other, start, &resolved, strings.Repeat("x", 600), ptr(domain.CloseReasonPaused)); err != nil {
		t.Errorf("cause of exactly 600 bytes: %v", err)
	}

	if _, err := conn.Exec(t.Context(), `DELETE FROM sites WHERE id = $1`, site); err != nil {
		t.Fatalf("delete site: %v", err)
	}
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM incidents WHERE site_id = $1`, site).Scan(&n); err != nil {
		t.Fatalf("count incidents: %v", err)
	}
	if n != 0 {
		t.Errorf("%d incidents left after deleting the site, want 0 (cascade)", n)
	}
}

// FR-32 AC1: two concurrent "up" runs both succeed (advisory lock) and the
// database ends at the latest version.
func TestMigrateConcurrentUp(t *testing.T) {
	t.Parallel()
	dsn := testDB.EmptyDatabase(t)

	const runs = 2
	var wg sync.WaitGroup
	errs := make([]error, runs)
	for i := range runs {
		wg.Go(func() {
			errs[i] = Migrate(t.Context(), dsn, MigrateUp, &bytes.Buffer{})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("run %d: %v", i, err)
		}
	}
	if cur, latest := versions(t, dsn); cur != latest {
		t.Fatalf("version %d after concurrent up, want latest %d", cur, latest)
	}
}

// The harness DB is migrated and Reset empties tables and restarts identities.
func TestHarnessReset(t *testing.T) {
	dsn := testDB.DSN()
	if cur, latest := versions(t, dsn); cur != latest {
		t.Fatalf("harness DB at version %d, want latest %d", cur, latest)
	}

	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()

	// insert adds a site with one check and returns the site id.
	insert := func(url string) int64 {
		t.Helper()
		var siteID int64
		err := conn.QueryRow(t.Context(),
			`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
			 VALUES ('s', $1, 60, 10, now(), now(), now()) RETURNING id`, url).Scan(&siteID)
		if err != nil {
			t.Fatalf("insert site: %v", err)
		}
		if _, err := conn.Exec(t.Context(),
			`INSERT INTO checks (site_id, checked_at, success, status_code, attempts)
			 VALUES ($1, now(), true, 200, 1)`, siteID); err != nil {
			t.Fatalf("insert check: %v", err)
		}
		return siteID
	}

	testDB.Reset(t)
	insert("https://example.com/")
	if id := insert("https://example.org/"); id != 2 {
		t.Fatalf("second site id = %d, want 2", id)
	}

	testDB.Reset(t)
	for _, table := range []string{"sites", "checks"} {
		var n int
		if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s has %d rows after Reset, want 0", table, n)
		}
	}
	if id := insert("https://example.com/"); id != 1 {
		t.Errorf("first site id after Reset = %d, want 1 (identity restarted)", id)
	}
	if cur, latest := versions(t, dsn); cur != latest {
		t.Errorf("Reset changed the schema version to %d, want %d", cur, latest)
	}
	testDB.Reset(t)
}

// SPEC §6.4: the notifications outbox has its defaults, CHECKs and both
// partial indexes; deleting an incident keeps its notifications
// (incident_id SET NULL) and deleting a site removes them (CASCADE).
func TestNotificationsSchemaConstraints(t *testing.T) {
	testDB.Reset(t)
	conn := rawConn(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	var siteID, incidentID int64
	if err := conn.QueryRow(ctx,
		`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
		 VALUES ('s', 'https://example.com/', 60, 10, $1, $1, $1) RETURNING id`, now).Scan(&siteID); err != nil {
		t.Fatalf("insert site: %v", err)
	}
	if err := conn.QueryRow(ctx,
		`INSERT INTO incidents (site_id, started_at, cause) VALUES ($1, $2, 'timeout: t') RETURNING id`,
		siteID, now).Scan(&incidentID); err != nil {
		t.Fatalf("insert incident: %v", err)
	}

	insert := func(kind, message, state string, attempts int, lastError *string) error {
		_, err := conn.Exec(ctx,
			`INSERT INTO notifications (site_id, incident_id, kind, message, state, attempts, last_error,
			                            next_attempt_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
			siteID, incidentID, kind, message, state, attempts, lastError, now)
		return err
	}

	// Defaults: state pending, attempts 0.
	var notifID int64
	var state string
	var attempts int
	if err := conn.QueryRow(ctx,
		`INSERT INTO notifications (site_id, incident_id, kind, message, next_attempt_at, created_at)
		 VALUES ($1, $2, 'down', 'm', $3, $3) RETURNING id, state, attempts`,
		siteID, incidentID, now).Scan(&notifID, &state, &attempts); err != nil {
		t.Fatalf("insert with defaults: %v", err)
	}
	if state != string(domain.NotificationPending) || attempts != 0 {
		t.Errorf("defaults: state %q, attempts %d; want pending and 0", state, attempts)
	}

	for _, kind := range []domain.NotificationKind{
		domain.NotificationDown, domain.NotificationUp, domain.NotificationFlappingStart, domain.NotificationFlappingEnd,
	} {
		if err := insert(string(kind), "m", "sent", 1, nil); err != nil {
			t.Errorf("kind %s: %v", kind, err)
		}
	}
	if err := insert("up", strings.Repeat("é", 4096), "failed", 3, ptr(strings.Repeat("x", 512))); err != nil {
		t.Errorf("message of 4096 characters and last_error of 512 bytes: %v", err)
	}

	for _, tc := range []struct {
		name      string
		kind      string
		message   string
		state     string
		attempts  int
		lastError *string
	}{
		{"unknown kind", "flapping", "m", "pending", 0, nil},
		{"unknown state", "down", "m", "queued", 0, nil},
		{"message over 4096 characters", "down", strings.Repeat("x", 4097), "pending", 0, nil},
		{"negative attempts", "down", "m", "pending", -1, nil},
		{"last_error over 512 bytes", "down", "m", "failed", 1, ptr(strings.Repeat("é", 257))},
	} {
		err := insert(tc.kind, tc.message, tc.state, tc.attempts, tc.lastError)
		if code, _ := pgErrCode(err); code != pgCheckViolation {
			t.Errorf("%s: err = %v (code %q), want check violation", tc.name, err, code)
		}
	}

	for _, idx := range []string{"notifications_pending_idx", "notifications_created_at_idx"} {
		var pred string
		if err := conn.QueryRow(ctx,
			`SELECT pg_get_expr(i.indpred, i.indrelid) FROM pg_index i
			 WHERE i.indexrelid = to_regclass($1)`, idx).Scan(&pred); err != nil {
			t.Errorf("index %s: %v", idx, err)
			continue
		}
		if !strings.Contains(pred, "state") || !strings.Contains(pred, "pending") {
			t.Errorf("index %s predicate = %q, want a partial index on state", idx, pred)
		}
	}

	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	total := count(`SELECT count(*) FROM notifications WHERE site_id = $1`, siteID)

	if _, err := conn.Exec(ctx, `DELETE FROM incidents WHERE id = $1`, incidentID); err != nil {
		t.Fatalf("delete incident: %v", err)
	}
	if n := count(`SELECT count(*) FROM notifications WHERE site_id = $1 AND incident_id IS NULL`, siteID); n != total {
		t.Errorf("after deleting the incident: %d of %d notifications have incident_id NULL, want all", n, total)
	}

	if _, err := conn.Exec(ctx, `DELETE FROM sites WHERE id = $1`, siteID); err != nil {
		t.Fatalf("delete site: %v", err)
	}
	if n := count(`SELECT count(*) FROM notifications WHERE site_id = $1`, siteID); n != 0 {
		t.Errorf("%d notifications left after deleting the site, want 0 (cascade)", n)
	}
}
