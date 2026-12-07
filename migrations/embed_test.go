package migrations_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/sergeosn/upwatch/migrations"
)

const (
	initialFile = "00001_sites_checks.sql"
	upMarker    = "-- +goose Up"
	downMarker  = "-- +goose Down"
)

func readInitial(t *testing.T) string {
	t.Helper()

	b, err := fs.ReadFile(migrations.FS, initialFile)
	if err != nil {
		t.Fatalf("read %s from FS: %v", initialFile, err)
	}

	return string(b)
}

// splitSections returns the Up and Down sections of a goose SQL migration.
func splitSections(t *testing.T, sql string) (up, down string) {
	t.Helper()

	if n := strings.Count(sql, upMarker); n != 1 {
		t.Fatalf("%q occurs %d times, want 1", upMarker, n)
	}
	if n := strings.Count(sql, downMarker); n != 1 {
		t.Fatalf("%q occurs %d times, want 1", downMarker, n)
	}

	upIdx := strings.Index(sql, upMarker)
	downIdx := strings.Index(sql, downMarker)
	if upIdx > downIdx {
		t.Fatalf("Up section (offset %d) must precede Down section (offset %d)", upIdx, downIdx)
	}

	return sql[upIdx+len(upMarker) : downIdx], sql[downIdx+len(downMarker):]
}

func TestFSContainsOnlySQLMigrations(t *testing.T) {
	t.Parallel()

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	var found bool
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			t.Errorf("unexpected non-SQL file %q in FS", e.Name())
		}
		if e.Name() == initialFile {
			found = true
		}
	}
	if !found {
		t.Fatalf("FS does not contain %s", initialFile)
	}
}

func TestInitialMigrationUpSection(t *testing.T) {
	t.Parallel()

	up, _ := splitSections(t, readInitial(t))

	// Fragments of SPEC §6.1–6.2 that must be present: tables, every
	// column constraint, table-level CHECKs and indexes.
	tests := []struct {
		name     string
		fragment string
	}{
		{"sites table", "CREATE TABLE sites ("},
		{"sites identity pk", "id                    bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY"},
		{"name length", "CHECK (char_length(name) BETWEEN 1 AND 100)"},
		{"url length", "CHECK (char_length(url) <= 2048)"},
		{"interval positive", "CHECK (interval_seconds > 0)"},
		{"timeout positive", "CHECK (timeout_seconds > 0)"},
		{"enabled default", "enabled               boolean     NOT NULL DEFAULT true"},
		{"status values", "CHECK (status IN ('unknown', 'up', 'down'))"},
		{"status default", "DEFAULT 'unknown'"},
		{"failures non-negative", "CHECK (consecutive_failures >= 0)"},
		{"successes non-negative", "CHECK (consecutive_successes >= 0)"},
		{"streak_started_at", "streak_started_at     timestamptz NULL"},
		{"flapping", "flapping              boolean     NOT NULL DEFAULT false"},
		{"status_changed_at", "status_changed_at     timestamptz NULL"},
		{"last_checked_at", "last_checked_at       timestamptz NULL"},
		{"next_check_at", "next_check_at         timestamptz NOT NULL"},
		{"created_at", "created_at            timestamptz NOT NULL"},
		{"updated_at", "updated_at            timestamptz NOT NULL"},
		{"single streak", "CHECK (consecutive_failures = 0 OR consecutive_successes = 0)"},
		{"url unique", "CREATE UNIQUE INDEX sites_url_key    ON sites (url)"},
		{"due index", "CREATE INDEX        sites_due_idx    ON sites (next_check_at) WHERE enabled"},
		{"status index", "CREATE INDEX        sites_status_idx ON sites (status)"},

		{"checks table", "CREATE TABLE checks ("},
		{"site fk cascade", "REFERENCES sites (id) ON DELETE CASCADE"},
		{"checked_at", "checked_at       timestamptz NOT NULL"},
		{"success", "success          boolean     NOT NULL"},
		{"status code range", "CHECK (status_code BETWEEN 100 AND 599)"},
		{"response time non-negative", "CHECK (response_time_ms >= 0)"},
		{"error kinds", "CHECK (error_kind IN ('timeout', 'dns', 'connection', 'tls',\n" +
			"                                   'http_status', 'too_many_redirects', 'blocked_address', 'other'))"},
		{"error length", "CHECK (octet_length(error) <= 512)"},
		{"attempts positive", "CHECK (attempts >= 1)"},
		{"success iff no error kind", "CHECK (success = (error_kind IS NULL))"},
		{"site time index", "CREATE INDEX checks_site_time_idx  ON checks (site_id, checked_at DESC, id DESC)"},
		{"retention index", "CREATE INDEX checks_checked_at_idx ON checks (checked_at)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if !strings.Contains(up, tt.fragment) {
				t.Errorf("Up section is missing %q", tt.fragment)
			}
		})
	}

	// Later-stage tables belong to their own migrations (SPEC §6).
	for _, table := range []string{"incidents", "notifications"} {
		if strings.Contains(up, "CREATE TABLE "+table) {
			t.Errorf("Up section must not create %s", table)
		}
	}
}

func TestInitialMigrationDownSection(t *testing.T) {
	t.Parallel()

	_, down := splitSections(t, readInitial(t))

	checksIdx := strings.Index(down, "DROP TABLE checks;")
	sitesIdx := strings.Index(down, "DROP TABLE sites;")
	if checksIdx < 0 || sitesIdx < 0 {
		t.Fatalf("Down section must drop checks and sites, got:\n%s", down)
	}
	if checksIdx > sitesIdx {
		t.Errorf("Down must drop checks before sites (reverse creation order)")
	}
}
