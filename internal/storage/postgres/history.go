package postgres

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
)

// ListChecks returns up to p.Limit checks of the site with checked_at in
// [from, to), ordered checked_at DESC, id DESC (FR-24). With p.After set, only
// checks strictly after that key in this order are returned, i.e.
// (checked_at, id) < (p.After.T, p.After.ID). Callers that need to detect a
// next page ask for one row more than they return (SPEC §7.3).
//
// A missing site yields domain.ErrNotFound; a site without checks in range
// yields an empty slice.
func (s *Store) ListChecks(ctx context.Context, siteID int64, from, to time.Time, p domain.Page) ([]domain.Check, error) {
	if p.Limit < 1 {
		return nil, fmt.Errorf("list checks: %w: limit %d", ErrInvalidPage, p.Limit)
	}

	args := []any{siteID, from, to}
	query := `SELECT id, site_id, checked_at, success, status_code, response_time_ms, error_kind, error, attempts
		FROM checks
		WHERE site_id = $1 AND checked_at >= $2 AND checked_at < $3`
	if p.After != nil {
		args = append(args, p.After.T, p.After.ID)
		query += ` AND (checked_at, id) < ($4, $5)`
	}
	args = append(args, p.Limit)
	query += ` ORDER BY checked_at DESC, id DESC LIMIT $` + strconv.Itoa(len(args))

	checks, err := listForSite(ctx, s, siteID, query, args, scanCheck)
	if err != nil {
		return nil, fmt.Errorf("list checks of site %d: %w", siteID, err)
	}
	return checks, nil
}

// ListIncidents returns up to p.Limit incidents of the site ordered
// started_at DESC, id DESC (FR-26). open filters on resolved_at IS NULL
// (true) or IS NOT NULL (false); nil lists both. With p.After set, only
// incidents with (started_at, id) < (p.After.T, p.After.ID) are returned.
//
// A missing site yields domain.ErrNotFound.
func (s *Store) ListIncidents(ctx context.Context, siteID int64, open *bool, p domain.Page) ([]domain.Incident, error) {
	if p.Limit < 1 {
		return nil, fmt.Errorf("list incidents: %w: limit %d", ErrInvalidPage, p.Limit)
	}

	args := []any{siteID}
	query := `SELECT id, site_id, started_at, resolved_at, cause, close_reason
		FROM incidents
		WHERE site_id = $1`
	if open != nil {
		if *open {
			query += ` AND resolved_at IS NULL`
		} else {
			query += ` AND resolved_at IS NOT NULL`
		}
	}
	if p.After != nil {
		args = append(args, p.After.T, p.After.ID)
		query += ` AND (started_at, id) < ($2, $3)`
	}
	args = append(args, p.Limit)
	query += ` ORDER BY started_at DESC, id DESC LIMIT $` + strconv.Itoa(len(args))

	incidents, err := listForSite(ctx, s, siteID, query, args, scanIncident)
	if err != nil {
		return nil, fmt.Errorf("list incidents of site %d: %w", siteID, err)
	}
	return incidents, nil
}

// listForSite runs query in a read-only transaction after checking that the
// site exists, so "missing site" (domain.ErrNotFound) and "no rows" are told
// apart on one snapshot.
func listForSite[T any](
	ctx context.Context, s *Store, siteID int64, query string, args []any, scan pgx.RowToFunc[T],
) ([]T, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() {
		// The transaction only reads, so ending it with Rollback is enough.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sites WHERE id = $1)`, siteID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("site exists: %w", err)
	}
	if !exists {
		return nil, domain.ErrNotFound
	}

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, err
	}
	return items, nil
}

// scanCheck scans one checks row selected in table column order.
func scanCheck(row pgx.CollectableRow) (domain.Check, error) {
	var (
		c       domain.Check
		errKind *string
	)
	if err := row.Scan(&c.ID, &c.SiteID, &c.CheckedAt, &c.Success, &c.StatusCode, &c.ResponseTimeMS,
		&errKind, &c.Error, &c.Attempts); err != nil {
		return domain.Check{}, fmt.Errorf("scan check: %w", err)
	}
	c.CheckedAt = utc(c.CheckedAt)
	if errKind != nil {
		k := domain.ErrorKind(*errKind)
		c.ErrorKind = &k
	}
	return c, nil
}

// scanIncident scans one incidents row selected in table column order.
func scanIncident(row pgx.CollectableRow) (domain.Incident, error) {
	var in domain.Incident
	if err := row.Scan(&in.ID, &in.SiteID, &in.StartedAt, &in.ResolvedAt, &in.Cause, &in.CloseReason); err != nil {
		return domain.Incident{}, fmt.Errorf("scan incident: %w", err)
	}
	in.StartedAt = utc(in.StartedAt)
	in.ResolvedAt = utcPtr(in.ResolvedAt)
	return in, nil
}
