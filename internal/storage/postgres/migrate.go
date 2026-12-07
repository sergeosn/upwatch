package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/sergeosn/upwatch/migrations"
)

// Migration commands accepted by Migrate (SPEC FR-32 AC2).
const (
	MigrateUp     = "up"
	MigrateDown   = "down"
	MigrateStatus = "status"
)

// ErrUnknownMigrateCommand is returned by Migrate for a command other than
// up, down or status.
var ErrUnknownMigrateCommand = errors.New("unknown migrate command")

// Migrate runs a goose command over the embedded migrations against dsn:
// "up" applies every pending migration, "down" rolls back the latest one and
// "status" lists every migration with its state. Up and down hold a Postgres
// advisory lock (goose session locker), so concurrent runs do not conflict
// (FR-32 AC1). A human-readable report is written to w.
func Migrate(ctx context.Context, dsn, command string, w io.Writer) (err error) {
	switch command {
	case MigrateUp, MigrateDown, MigrateStatus:
	default:
		return fmt.Errorf("%w: %q (want up, down or status)", ErrUnknownMigrateCommand, command)
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close database: %w", cerr)
		}
	}()
	// Fail fast on an unreachable server instead of inside the locker's retry loop.
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("create migration locker: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS,
		goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("create migration provider: %w", err)
	}

	switch command {
	case MigrateUp:
		return migrateUp(ctx, provider, w)
	case MigrateDown:
		return migrateDown(ctx, provider, w)
	default:
		return migrateStatus(ctx, provider, w)
	}
}

func migrateUp(ctx context.Context, p *goose.Provider, w io.Writer) error {
	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	if len(results) == 0 {
		_, err = fmt.Fprintln(w, "no migrations to apply")
		return writeErr(err)
	}
	for _, r := range results {
		if err := writeResult(w, r); err != nil {
			return err
		}
	}
	return nil
}

func migrateDown(ctx context.Context, p *goose.Provider, w io.Writer) error {
	r, err := p.Down(ctx)
	if errors.Is(err, goose.ErrNoNextVersion) {
		_, err = fmt.Fprintln(w, "no migrations to roll back")
		return writeErr(err)
	}
	if err != nil {
		return fmt.Errorf("migrate down: %w", err)
	}
	return writeResult(w, r)
}

func migrateStatus(ctx context.Context, p *goose.Provider, w io.Writer) error {
	statuses, err := p.Status(ctx)
	if err != nil {
		return fmt.Errorf("migrate status: %w", err)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "VERSION\tSTATE\tAPPLIED AT\tFILE")
	for _, s := range statuses {
		applied := "-"
		if s.State == goose.StateApplied {
			applied = s.AppliedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", s.Source.Version, s.State, applied, s.Source.Path)
	}
	return writeErr(tw.Flush())
}

func writeResult(w io.Writer, r *goose.MigrationResult) error {
	_, err := fmt.Fprintf(w, "OK %s %s (%s)\n", r.Direction, r.Source.Path, r.Duration.Round(time.Millisecond))
	return writeErr(err)
}

func writeErr(err error) error {
	if err != nil {
		return fmt.Errorf("write migration report: %w", err)
	}
	return nil
}
