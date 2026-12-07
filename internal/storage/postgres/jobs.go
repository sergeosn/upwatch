package postgres

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/scheduler"
)

// claimDueQuery is the normative claim query of SPEC §8.2 ($1 = now, $2 = limit).
// FOR UPDATE SKIP LOCKED lets concurrent claimers each take distinct sites
// (FR-10 AC2).
const claimDueQuery = `UPDATE sites s
SET    next_check_at = $1 + make_interval(secs => s.interval_seconds)
FROM  (SELECT id, next_check_at AS due_at
       FROM   sites
       WHERE  enabled AND next_check_at <= $1
       ORDER  BY next_check_at
       LIMIT  $2
       FOR UPDATE SKIP LOCKED) d
WHERE  s.id = d.id
RETURNING s.id, s.url, s.timeout_seconds, d.due_at`

// ClaimDue atomically selects up to limit enabled sites with
// next_check_at <= now, ordered by next_check_at, sets their next_check_at to
// now + interval (FR-10 AC1) and returns them as jobs ordered by due time.
// Disabled sites are never claimed (FR-7 AC2). A limit below 1 claims nothing.
func (s *Store) ClaimDue(ctx context.Context, now time.Time, limit int) ([]scheduler.Job, error) {
	if limit < 1 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, claimDueQuery, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due sites: %w", err)
	}
	jobs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (scheduler.Job, error) {
		var (
			j              scheduler.Job
			timeoutSeconds int
		)
		if err := row.Scan(&j.Target.SiteID, &j.Target.URL, &timeoutSeconds, &j.DueAt); err != nil {
			return scheduler.Job{}, fmt.Errorf("scan claimed site: %w", err)
		}
		j.Target.Timeout = time.Duration(timeoutSeconds) * time.Second
		j.ClaimedAt = now
		j.DueAt = utc(j.DueAt)
		return j, nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim due sites: %w", err)
	}
	// RETURNING does not preserve the subquery's order.
	slices.SortFunc(jobs, func(a, b scheduler.Job) int {
		return cmp.Or(a.DueAt.Compare(b.DueAt), cmp.Compare(a.Target.SiteID, b.Target.SiteID))
	})
	return jobs, nil
}

// Release sets next_check_at = at for the given sites, so that jobs claimed but
// never started become due again (FR-33 AC4). Unknown ids are ignored.
func (s *Store) Release(ctx context.Context, siteIDs []int64, at time.Time) error {
	if len(siteIDs) == 0 {
		return nil
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE sites SET next_check_at = $2 WHERE id = ANY($1)`, siteIDs, at); err != nil {
		return fmt.Errorf("release %d sites: %w", len(siteIDs), err)
	}
	return nil
}

// Compile-time check that Store is a scheduler job source.
var _ scheduler.JobSource = (*Store)(nil)
