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

// CreateSite stores a new site with status "unknown", zero counters and
// next_check_at = created_at = updated_at = now (FR-1 AC3). A site with the
// same URL yields domain.ErrAlreadyExists (FR-1 AC4).
//
// maxSites <= 0 means "no limit". The FR-9 limit itself is enforced from
// Stage 2 on (PLAN S-8); until then the parameter is accepted but not checked.
func (s *Store) CreateSite(ctx context.Context, n domain.NewSite, maxSites int, now time.Time) (domain.Site, error) {
	_ = maxSites // FR-9 enforcement arrives in Stage 2 (PLAN S-8).

	row := s.pool.QueryRow(ctx,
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
