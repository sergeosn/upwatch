package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sergeosn/upwatch/internal/domain"
)

const (
	// pgUniqueViolation is the SQLSTATE of a unique-constraint violation.
	pgUniqueViolation = "23505"
	// sitesURLKey is the unique index on sites.url (SPEC §6.1).
	sitesURLKey = "sites_url_key"
)

// ErrInvalidPage is returned by listings when the page limit is not positive.
var ErrInvalidPage = errors.New("invalid page")

// siteColumns lists every sites column in the order scanned by siteDest.
const siteColumns = `s.id, s.name, s.url, s.interval_seconds, s.timeout_seconds, s.enabled, s.status,
	s.consecutive_failures, s.consecutive_successes, s.streak_started_at, s.flapping,
	s.status_changed_at, s.last_checked_at, s.next_check_at, s.created_at, s.updated_at`

// siteWithLastCheck selects sites aliased "s" together with the newest check of
// each site (NULL columns when it has none). Callers append WHERE/ORDER/LIMIT.
const siteWithLastCheck = `SELECT ` + siteColumns + `,
	c.id, c.checked_at, c.success, c.status_code, c.response_time_ms, c.error_kind, c.error, c.attempts
FROM sites s
LEFT JOIN LATERAL (
	SELECT id, checked_at, success, status_code, response_time_ms, error_kind, error, attempts
	FROM checks
	WHERE site_id = s.id
	ORDER BY checked_at DESC, id DESC
	LIMIT 1
) c ON true`

// siteLimitLockKey is the pg_advisory_xact_lock key that serializes the
// count-then-insert of CreateSite when a site limit is set (FR-9, PLAN R-3).
// Any constant works as long as nothing else in the schema uses it.
const siteLimitLockKey int64 = 0x7570_7761_7463_6801 // "upwatch" + 0x01

// CreateSite stores a new site with status "unknown", zero counters and
// next_check_at = created_at = updated_at = now (FR-1 AC3). A site with the
// same URL yields domain.ErrAlreadyExists (FR-1 AC4).
//
// maxSites <= 0 means "no limit". Otherwise the insert runs in a transaction
// that first takes a transaction-scoped advisory lock, so concurrent creates
// count and insert one at a time, and yields domain.ErrLimitReached when
// maxSites sites already exist (FR-9).
func (s *Store) CreateSite(ctx context.Context, n domain.NewSite, maxSites int, now time.Time) (domain.Site, error) {
	if maxSites <= 0 {
		return insertSite(ctx, s.pool, n, now)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Site{}, fmt.Errorf("create site: begin: %w", err)
	}
	defer func() {
		// After a successful commit Rollback is a no-op returning ErrTxClosed.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, siteLimitLockKey); err != nil {
		return domain.Site{}, fmt.Errorf("create site: lock: %w", err)
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sites`).Scan(&count); err != nil {
		return domain.Site{}, fmt.Errorf("create site: count: %w", err)
	}
	if count >= maxSites {
		return domain.Site{}, fmt.Errorf("create site: %d of %d sites exist: %w", count, maxSites, domain.ErrLimitReached)
	}
	site, err := insertSite(ctx, tx, n, now)
	if err != nil {
		return domain.Site{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Site{}, fmt.Errorf("create site: commit: %w", err)
	}
	return site, nil
}

// queryRower is the part of *pgxpool.Pool and pgx.Tx that insertSite uses.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// insertSite inserts n as described by CreateSite, without the site limit.
func insertSite(ctx context.Context, q queryRower, n domain.NewSite, now time.Time) (domain.Site, error) {
	row := q.QueryRow(ctx,
		`INSERT INTO sites AS s (name, url, interval_seconds, timeout_seconds, enabled,
		                         next_check_at, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $6, $6)
		 RETURNING `+siteColumns,
		n.Name, n.URL, n.IntervalSeconds, n.TimeoutSeconds, n.Enabled, now)

	var (
		site   domain.Site
		status string
	)
	if err := row.Scan(siteDest(&site, &status)...); err != nil {
		if isUniqueViolation(err, sitesURLKey) {
			return domain.Site{}, fmt.Errorf("create site %q: %w", n.URL, domain.ErrAlreadyExists)
		}
		return domain.Site{}, fmt.Errorf("create site: %w", err)
	}
	site.Status = domain.Status(status)
	normalizeSiteTimes(&site)
	return site, nil
}

// DeleteSite removes the site with the given id; the schema's ON DELETE
// CASCADE removes its checks and incidents (FR-8). A missing site yields
// domain.ErrNotFound.
func (s *Store) DeleteSite(ctx context.Context, id int64) error {
	var deleted int64
	err := s.pool.QueryRow(ctx, `DELETE FROM sites WHERE id = $1 RETURNING id`, id).Scan(&deleted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("delete site %d: %w", id, domain.ErrNotFound)
	case err != nil:
		return fmt.Errorf("delete site %d: %w", id, err)
	}
	return nil
}

// GetSite returns the site with the given id together with its newest check
// (LastCheck is nil before the first check). A missing site yields
// domain.ErrNotFound.
func (s *Store) GetSite(ctx context.Context, id int64) (domain.Site, error) {
	rows, err := s.pool.Query(ctx, siteWithLastCheck+` WHERE s.id = $1`, id)
	if err != nil {
		return domain.Site{}, fmt.Errorf("get site %d: %w", id, err)
	}
	site, err := pgx.CollectExactlyOneRow(rows, scanSiteWithLastCheck)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Site{}, fmt.Errorf("get site %d: %w", id, domain.ErrNotFound)
		}
		return domain.Site{}, fmt.Errorf("get site %d: %w", id, err)
	}
	return site, nil
}

// ListSites returns up to p.Limit sites ordered by id, starting after
// p.After.ID, each with its newest check. Non-nil filter fields combine with
// AND (FR-4 AC1). Callers that need to detect a next page ask for one row more
// than they return (SPEC §7.3).
func (s *Store) ListSites(ctx context.Context, f domain.SiteFilter, p domain.Page) ([]domain.Site, error) {
	if p.Limit < 1 {
		return nil, fmt.Errorf("list sites: %w: limit %d", ErrInvalidPage, p.Limit)
	}

	var (
		conds []string
		args  []any
	)
	add := func(cond string, arg any) {
		args = append(args, arg)
		conds = append(conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if f.Status != nil {
		add("s.status = ?", string(*f.Status))
	}
	if f.Enabled != nil {
		add("s.enabled = ?", *f.Enabled)
	}
	if p.After != nil {
		add("s.id > ?", p.After.ID)
	}

	query := siteWithLastCheck
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, p.Limit)
	query += " ORDER BY s.id LIMIT $" + strconv.Itoa(len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	sites, err := pgx.CollectRows(rows, scanSiteWithLastCheck)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	return sites, nil
}

// UpdateSite applies the non-nil fields of u to the site with the given id in
// one transaction that holds the site row lock (SELECT … FOR UPDATE), and
// returns the resulting site with its newest check. A missing site yields
// domain.ErrNotFound.
//
//   - An update with every field nil changes nothing, updated_at included
//     (FR-6 AC3). Otherwise updated_at = now.
//   - A changed interval sets next_check_at = min(next_check_at, now + new
//     interval) (FR-6 AC4).
//   - Pausing an enabled site closes its open incident with resolved_at = now
//     and close_reason = "paused", and resets status to "unknown", both
//     counters to 0, streak_started_at to NULL and flapping to false (FR-7 AC1).
//     No notification is written.
//   - Resuming a disabled site sets next_check_at = now (FR-7 AC3).
//
// Field values are validated by the caller; a value the schema rejects rolls
// the whole update back and is returned as an error.
func (s *Store) UpdateSite(ctx context.Context, id int64, u domain.SiteUpdate, now time.Time) (domain.Site, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Site{}, fmt.Errorf("update site %d: begin: %w", id, err)
	}
	defer func() {
		// After a successful commit Rollback is a no-op returning ErrTxClosed.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	cur, found, err := lockSite(ctx, tx, id)
	if err != nil {
		return domain.Site{}, fmt.Errorf("update site %d: %w", id, err)
	}
	if !found {
		return domain.Site{}, fmt.Errorf("update site %d: %w", id, domain.ErrNotFound)
	}

	if !isEmptyUpdate(u) {
		next := applySiteUpdate(cur, u, now)
		if cur.Enabled && !next.Enabled {
			if _, err := closeOpenIncident(ctx, tx, id, now, domain.CloseReasonPaused); err != nil {
				return domain.Site{}, fmt.Errorf("update site %d: %w", id, err)
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE sites
			 SET name = $2, interval_seconds = $3, timeout_seconds = $4, enabled = $5,
			     status = $6, consecutive_failures = $7, consecutive_successes = $8,
			     streak_started_at = $9, flapping = $10, next_check_at = $11, updated_at = $12
			 WHERE id = $1`,
			id, next.Name, next.IntervalSeconds, next.TimeoutSeconds, next.Enabled,
			string(next.Status), next.ConsecutiveFailures, next.ConsecutiveSuccesses,
			next.StreakStartedAt, next.Flapping, next.NextCheckAt, next.UpdatedAt); err != nil {
			return domain.Site{}, fmt.Errorf("update site %d: %w", id, err)
		}
	}

	rows, err := tx.Query(ctx, siteWithLastCheck+` WHERE s.id = $1`, id)
	if err != nil {
		return domain.Site{}, fmt.Errorf("update site %d: read back: %w", id, err)
	}
	site, err := pgx.CollectExactlyOneRow(rows, scanSiteWithLastCheck)
	if err != nil {
		return domain.Site{}, fmt.Errorf("update site %d: read back: %w", id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Site{}, fmt.Errorf("update site %d: commit: %w", id, err)
	}
	return site, nil
}

// isEmptyUpdate reports whether u changes no field (FR-6 AC3).
func isEmptyUpdate(u domain.SiteUpdate) bool {
	return u.Name == nil && u.IntervalSeconds == nil && u.TimeoutSeconds == nil && u.Enabled == nil
}

// applySiteUpdate returns cur with the fields of the non-empty update u
// applied and the pause/resume and next_check_at rules of UpdateSite.
func applySiteUpdate(cur domain.Site, u domain.SiteUpdate, now time.Time) domain.Site {
	next := cur
	next.UpdatedAt = now
	if u.Name != nil {
		next.Name = *u.Name
	}
	if u.TimeoutSeconds != nil {
		next.TimeoutSeconds = *u.TimeoutSeconds
	}
	if u.IntervalSeconds != nil && *u.IntervalSeconds != cur.IntervalSeconds {
		next.IntervalSeconds = *u.IntervalSeconds
		if due := now.Add(time.Duration(next.IntervalSeconds) * time.Second); due.Before(next.NextCheckAt) {
			next.NextCheckAt = due
		}
	}
	if u.Enabled != nil {
		next.Enabled = *u.Enabled
		switch {
		case cur.Enabled && !next.Enabled: // pause (FR-7 AC1)
			next.Status = domain.StatusUnknown
			next.ConsecutiveFailures = 0
			next.ConsecutiveSuccesses = 0
			next.StreakStartedAt = nil
			next.Flapping = false
		case !cur.Enabled && next.Enabled: // resume (FR-7 AC3)
			next.NextCheckAt = now
		}
	}
	return next
}

// siteDest returns scan destinations for siteColumns. The status column is
// scanned into *status and must be copied into site.Status by the caller.
func siteDest(site *domain.Site, status *string) []any {
	return []any{
		&site.ID, &site.Name, &site.URL, &site.IntervalSeconds, &site.TimeoutSeconds, &site.Enabled, status,
		&site.ConsecutiveFailures, &site.ConsecutiveSuccesses, &site.StreakStartedAt, &site.Flapping,
		&site.StatusChangedAt, &site.LastCheckedAt, &site.NextCheckAt, &site.CreatedAt, &site.UpdatedAt,
	}
}

// scanSiteWithLastCheck scans one row of siteWithLastCheck.
func scanSiteWithLastCheck(row pgx.CollectableRow) (domain.Site, error) {
	var (
		site   domain.Site
		status string

		checkID   *int64
		checkedAt *time.Time
		success   *bool
		code      *int
		respMS    *int
		errKind   *string
		errText   *string
		attempts  *int
	)
	dest := append(siteDest(&site, &status),
		&checkID, &checkedAt, &success, &code, &respMS, &errKind, &errText, &attempts)
	if err := row.Scan(dest...); err != nil {
		return domain.Site{}, fmt.Errorf("scan site: %w", err)
	}
	site.Status = domain.Status(status)
	normalizeSiteTimes(&site)

	if checkID != nil {
		c := &domain.Check{
			ID:             *checkID,
			SiteID:         site.ID,
			CheckedAt:      utc(*checkedAt),
			Success:        *success,
			StatusCode:     code,
			ResponseTimeMS: respMS,
			Error:          errText,
			Attempts:       *attempts,
		}
		if errKind != nil {
			k := domain.ErrorKind(*errKind)
			c.ErrorKind = &k
		}
		site.LastCheck = c
	}
	return site, nil
}

// normalizeSiteTimes converts every timestamp of site to UTC, matching clock.Clock.
func normalizeSiteTimes(site *domain.Site) {
	site.NextCheckAt = utc(site.NextCheckAt)
	site.CreatedAt = utc(site.CreatedAt)
	site.UpdatedAt = utc(site.UpdatedAt)
	site.StreakStartedAt = utcPtr(site.StreakStartedAt)
	site.StatusChangedAt = utcPtr(site.StatusChangedAt)
	site.LastCheckedAt = utcPtr(site.LastCheckedAt)
}

func utc(t time.Time) time.Time { return t.UTC() }

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// isUniqueViolation reports whether err is a unique violation of constraint.
func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == constraint
}
