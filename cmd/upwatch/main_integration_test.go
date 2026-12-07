//go:build integration

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

var testDB *pgtest.DB

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, &testDB)) }

// FR-35 AC4: migrate status on an up-to-date database exits 0 and lists the
// applied migrations.
func TestMigrateStatusMigratedDB(t *testing.T) {
	h := newHarness(map[string]string{"UPWATCH_DATABASE_URL": testDB.DSN()})
	if code := h.run(t.Context(), []string{"migrate", "status"}); code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, h.stderr.String())
	}
	out := h.stdout.String()
	if !strings.Contains(out, "00001_sites_checks.sql") || !strings.Contains(out, "applied") {
		t.Errorf("status output lacks the applied migration:\n%s", out)
	}
	if strings.Contains(out, "pending") {
		t.Errorf("status output shows pending migrations:\n%s", out)
	}
}

// FR-32 AC2: migrate up, down and up again on an empty database each exit 0;
// the -config flag may follow the subcommand.
func TestMigrateUpDownUp(t *testing.T) {
	dsn := testDB.EmptyDatabase(t)
	cfgFile := t.TempDir() + "/upwatch.yaml"
	if err := os.WriteFile(cfgFile, []byte("db_connect_timeout: 5s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"migrate", "up"}, "OK up 00001_sites_checks.sql"},
		{[]string{"migrate", "status"}, "applied"},
		{[]string{"migrate", "down", "-config", cfgFile}, "OK down 00003_notifications.sql"},
		{[]string{"migrate", "status"}, "pending"},
		{[]string{"migrate", "down"}, "OK down 00002_incidents.sql"},
		{[]string{"migrate", "down"}, "OK down 00001_sites_checks.sql"},
		{[]string{"migrate", "down"}, "no migrations to roll back"},
		{[]string{"migrate", "-config", cfgFile, "up"}, "OK up 00001_sites_checks.sql"},
	} {
		h := newHarness(map[string]string{"UPWATCH_DATABASE_URL": dsn})
		if code := h.run(t.Context(), step.args); code != exitOK {
			t.Fatalf("%v: exit code = %d, want 0; stderr:\n%s", step.args, code, h.stderr.String())
		}
		if out := h.stdout.String(); !strings.Contains(out, step.want) {
			t.Errorf("%v: output lacks %q:\n%s", step.args, step.want, out)
		}
	}
}
