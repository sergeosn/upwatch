//go:build integration || e2e || load

// Package pgtest is the PostgreSQL harness for integration tests (SPEC §13.1).
//
// A test package starts one postgres:17-alpine container in TestMain, migrated to
// the latest version, and resets its data between tests:
//
//	var testDB *pgtest.DB
//
//	func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, &testDB)) }
//
//	func TestSomething(t *testing.T) {
//		testDB.Reset(t)
//		... connect to testDB.DSN() ...
//	}
//
// The package does not import internal/storage/postgres, so tests inside that
// package can use it without an import cycle.
package pgtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/sergeosn/upwatch/migrations"
)

// Image is the PostgreSQL image every integration test runs against (SPEC §13.1).
const Image = "postgres:17-alpine"

const (
	dbName     = "upwatch"
	dbUser     = "upwatch"
	dbPassword = "upwatch"

	startTimeout = 2 * time.Minute
	opTimeout    = 30 * time.Second
)

// DB is one running PostgreSQL container with the schema migrated to the latest
// version. It is safe for concurrent use.
type DB struct {
	container *tcpostgres.PostgresContainer
	dsn       string
	seq       atomic.Uint64
}

// Start runs a new container and applies every migration to its database.
// The caller must call Terminate.
func Start(ctx context.Context) (_ *DB, err error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	c, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase(dbName),
		tcpostgres.WithUsername(dbUser),
		tcpostgres.WithPassword(dbPassword),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		if c != nil {
			_ = testcontainers.TerminateContainer(c)
		}
		return nil, fmt.Errorf("start %s container: %w", Image, err)
	}
	d := &DB{container: c}
	defer func() {
		if err != nil {
			_ = d.Terminate(context.WithoutCancel(ctx))
		}
	}()

	d.dsn, err = c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, fmt.Errorf("container connection string: %w", err)
	}
	if err := migrateUp(ctx, d.dsn); err != nil {
		return nil, err
	}
	return d, nil
}

// Main starts a DB, stores it in *db, runs the package's tests and terminates
// the container. It returns the exit code for os.Exit.
func Main(m *testing.M, db **DB) int {
	ctx := context.Background()
	d, err := Start(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pgtest: %v (integration tests need Docker)\n", err)
		return 1
	}
	*db = d
	code := m.Run()
	if err := d.Terminate(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "pgtest: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// DSN returns the connection string of the migrated database.
func (d *DB) DSN() string { return d.dsn }

// Terminate stops and removes the container.
func (d *DB) Terminate(ctx context.Context) error {
	if err := testcontainers.TerminateContainer(d.container, testcontainers.StopContext(ctx)); err != nil {
		return fmt.Errorf("terminate container: %w", err)
	}
	return nil
}

// Reset empties every application table of the migrated database and restarts
// its identity sequences (TRUNCATE … RESTART IDENTITY CASCADE). The goose
// version table is kept. Tables added by later migrations are picked up
// automatically.
func (d *DB) Reset(t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), opTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, d.dsn)
	if err != nil {
		t.Fatalf("pgtest: reset: connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	rows, err := conn.Query(ctx,
		`SELECT quote_ident(tablename) FROM pg_tables
		 WHERE schemaname = 'public' AND tablename <> $1 ORDER BY tablename`,
		goose.DefaultTablename)
	if err != nil {
		t.Fatalf("pgtest: reset: list tables: %v", err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("pgtest: reset: list tables: %v", err)
	}
	if len(tables) == 0 {
		return
	}
	if _, err := conn.Exec(ctx,
		"TRUNCATE "+strings.Join(tables, ", ")+" RESTART IDENTITY CASCADE"); err != nil {
		t.Fatalf("pgtest: reset: truncate: %v", err)
	}
}

// EmptyDatabase creates a new database without any migration in the same
// container and returns its DSN. It is dropped when the test ends. Use it for
// tests that exercise migrations themselves.
func (d *DB) EmptyDatabase(t testing.TB) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), opTimeout)
	defer cancel()

	name := fmt.Sprintf("empty_%d_%d", os.Getpid(), d.seq.Add(1))
	if err := d.adminExec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
		defer cancel()
		if err := d.adminExec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: drop database %s: %v", name, err)
		}
	})

	u, err := url.Parse(d.dsn)
	if err != nil {
		t.Fatalf("pgtest: parse dsn: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

// adminExec runs one statement on the container's default database.
func (d *DB) adminExec(ctx context.Context, sql string) error {
	conn, err := pgx.Connect(ctx, d.dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	return nil
}

// migrateUp applies every embedded migration to dsn.
func migrateUp(ctx context.Context, dsn string) (err error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close database: %w", cerr)
		}
	}()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return fmt.Errorf("create migration provider: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	return nil
}
