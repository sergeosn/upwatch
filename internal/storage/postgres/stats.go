package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// Store is the source of the DB-backed gauges.
var _ metrics.StatsSource = (*Store)(nil)

// SiteUp implements metrics.StatsSource: enabled sites whose status is known,
// ordered by id.
func (s *Store) SiteUp(ctx context.Context) ([]metrics.SiteUpRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, status = 'up' FROM sites WHERE enabled AND status <> 'unknown' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query site up: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (metrics.SiteUpRow, error) {
		var row metrics.SiteUpRow
		err := r.Scan(&row.SiteID, &row.Up)
		return row, err
	})
	if err != nil {
		return nil, fmt.Errorf("read site up: %w", err)
	}
	return out, nil
}

// SiteCounts implements metrics.StatsSource: site counts by status and
// enabled flag. Combinations without sites are omitted.
func (s *Store) SiteCounts(ctx context.Context) ([]metrics.SiteCountRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT status, enabled, count(*) FROM sites GROUP BY status, enabled ORDER BY status, enabled`)
	if err != nil {
		return nil, fmt.Errorf("query site counts: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (metrics.SiteCountRow, error) {
		var (
			row    metrics.SiteCountRow
			status string
		)
		err := r.Scan(&status, &row.Enabled, &row.Count)
		row.Status = domain.Status(status)
		return row, err
	})
	if err != nil {
		return nil, fmt.Errorf("read site counts: %w", err)
	}
	return out, nil
}

// PendingNotifications implements metrics.StatsSource.
func (s *Store) PendingNotifications(ctx context.Context) (int64, error) {
	var n int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM notifications WHERE state = 'pending'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count pending notifications: %w", err)
	}
	return n, nil
}

// PoolStat implements metrics.StatsSource from pgxpool.Stat.
func (s *Store) PoolStat() metrics.PoolStat {
	st := s.pool.Stat()
	return metrics.PoolStat{
		Acquired: int64(st.AcquiredConns()),
		Idle:     int64(st.IdleConns()),
		Total:    int64(st.TotalConns()),
	}
}
