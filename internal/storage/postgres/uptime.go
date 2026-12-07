package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// uptimeQuery computes the whole uptime report in one statement, so every
// part of it reads the same snapshot (FR-25).
//
// $1 site id, $2 from, $3 to, $4 the end of open incidents = min(now, to).
//
//   - Checks are counted over checked_at in [from, to). The percentage is
//     NULL without checks; avg and p95 cover successful checks only and are
//     NULL without any. Both are rounded as numeric (half away from zero):
//     round() on double precision rounds half to even.
//   - An incident overlaps [from, to) when it starts before "to" and is open
//     or resolved after "from". Its overlap is clipped to the range; an open
//     incident ends at $4. The summed overlap is floored to whole seconds.
const uptimeQuery = `
SELECT
	EXISTS (SELECT 1 FROM sites WHERE id = $1),
	c.total, c.successful, c.failed, c.percent, c.avg_ms, c.p95_ms,
	i.incidents, i.downtime
FROM (
	SELECT
		count(*) AS total,
		count(*) FILTER (WHERE success) AS successful,
		count(*) FILTER (WHERE NOT success) AS failed,
		round(100.0 * count(*) FILTER (WHERE success) / nullif(count(*), 0), 3)::float8 AS percent,
		round(avg(response_time_ms) FILTER (WHERE success))::bigint AS avg_ms,
		round((percentile_cont(0.95) WITHIN GROUP (ORDER BY response_time_ms)
			FILTER (WHERE success))::numeric)::bigint AS p95_ms
	FROM checks
	WHERE site_id = $1 AND checked_at >= $2 AND checked_at < $3
) AS c, (
	SELECT
		count(*) AS incidents,
		coalesce(floor(extract(epoch FROM sum(greatest(
			least(coalesce(resolved_at, $4::timestamptz), $3::timestamptz) - greatest(started_at, $2::timestamptz),
			interval '0')))), 0)::bigint AS downtime
	FROM incidents
	WHERE site_id = $1 AND started_at < $3 AND (resolved_at IS NULL OR resolved_at > $2)
) AS i`

// Uptime returns the uptime report of the site over [from, to) (FR-25).
// now ends open incidents (at min(now, to)); the caller keeps to ≤ now and
// from < to.
//
// A missing site yields domain.ErrNotFound.
func (s *Store) Uptime(ctx context.Context, siteID int64, from, to, now time.Time) (domain.UptimeStats, error) {
	openEnd := to
	if now.Before(to) {
		openEnd = now
	}

	var (
		st     domain.UptimeStats
		exists bool
	)
	err := s.pool.QueryRow(ctx, uptimeQuery, siteID, from, to, openEnd).Scan(
		&exists,
		&st.TotalChecks, &st.SuccessfulChecks, &st.FailedChecks,
		&st.UptimePercent, &st.AvgResponseTimeMS, &st.P95ResponseTimeMS,
		&st.IncidentCount, &st.DowntimeSeconds,
	)
	if err != nil {
		return domain.UptimeStats{}, fmt.Errorf("uptime of site %d: %w", siteID, err)
	}
	if !exists {
		return domain.UptimeStats{}, fmt.Errorf("uptime of site %d: %w", siteID, domain.ErrNotFound)
	}
	return st, nil
}
