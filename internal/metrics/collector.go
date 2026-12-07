package metrics

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sergeosn/upwatch/internal/domain"
)

// DefaultCollectTimeout bounds the database queries of one scrape (SPEC §10).
const DefaultCollectTimeout = 2 * time.Second

// SiteUpRow is the state of one enabled site whose status is known.
type SiteUpRow struct {
	SiteID int64
	Up     bool
}

// SiteCountRow is the number of sites with a given status and enabled flag.
type SiteCountRow struct {
	Status  domain.Status
	Enabled bool
	Count   int64
}

// PoolStat is a snapshot of the database connection pool.
type PoolStat struct {
	Acquired int64
	Idle     int64
	Total    int64
}

// StatsSource provides the values of the DB-backed gauges.
type StatsSource interface {
	// SiteUp returns enabled sites whose status is not unknown.
	SiteUp(ctx context.Context) ([]SiteUpRow, error)
	// SiteCounts returns site counts grouped by status and enabled flag.
	SiteCounts(ctx context.Context) ([]SiteCountRow, error)
	// PendingNotifications returns the number of pending outbox rows.
	PendingNotifications(ctx context.Context) (int64, error)
	// PoolStat returns the current connection pool statistics.
	PoolStat() PoolStat
}

var (
	siteUpDesc = prometheus.NewDesc(namespace+"_site_up",
		"1 = up, 0 = down; only enabled sites with a known status.", []string{"site_id"}, nil)
	sitesDesc = prometheus.NewDesc(namespace+"_sites",
		"Site counts by status and enabled flag.", []string{"status", "enabled"}, nil)
	pendingDesc = prometheus.NewDesc(namespace+"_notifications_pending",
		"Pending notification rows.", nil, nil)
	poolConnsDesc = prometheus.NewDesc(namespace+"_db_pool_conns",
		"Database pool connections by state.", []string{"state"}, nil)
)

// DBCollector is a prometheus.Collector that reads the DB-backed gauges of
// SPEC §10 from a StatsSource at scrape time. When any query fails it emits
// nothing for that scrape and logs a warning.
type DBCollector struct {
	src     StatsSource
	logger  *slog.Logger
	timeout time.Duration
}

var _ prometheus.Collector = (*DBCollector)(nil)

// NewDBCollector returns a collector reading src with DefaultCollectTimeout.
func NewDBCollector(src StatsSource, logger *slog.Logger) *DBCollector {
	return &DBCollector{src: src, logger: logger, timeout: DefaultCollectTimeout}
}

// Describe implements prometheus.Collector.
func (c *DBCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- siteUpDesc
	ch <- sitesDesc
	ch <- pendingDesc
	ch <- poolConnsDesc
}

// Collect implements prometheus.Collector. prometheus gives Collect no
// context, so the scrape is bounded by the collector's own timeout.
func (c *DBCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	ms, err := c.gather(ctx)
	if err != nil {
		c.logger.WarnContext(ctx, "collect database metrics", slog.String("error", err.Error()))
		return
	}
	for _, m := range ms {
		ch <- m
	}
}

// gather queries every value first so that a failure emits nothing.
func (c *DBCollector) gather(ctx context.Context) ([]prometheus.Metric, error) {
	up, err := c.src.SiteUp(ctx)
	if err != nil {
		return nil, fmt.Errorf("site up: %w", err)
	}
	counts, err := c.src.SiteCounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("site counts: %w", err)
	}
	pending, err := c.src.PendingNotifications(ctx)
	if err != nil {
		return nil, fmt.Errorf("pending notifications: %w", err)
	}
	pool := c.src.PoolStat()

	ms := make([]prometheus.Metric, 0, len(up)+6+1+3)
	for _, r := range up {
		v := 0.0
		if r.Up {
			v = 1
		}
		ms = append(ms, prometheus.MustNewConstMetric(siteUpDesc, prometheus.GaugeValue, v,
			strconv.FormatInt(r.SiteID, 10)))
	}

	// Every status × enabled combination is exported, 0 when absent.
	type key struct {
		status  domain.Status
		enabled bool
	}
	byKey := make(map[key]int64, len(counts))
	for _, r := range counts {
		byKey[key{r.Status, r.Enabled}] += r.Count
	}
	for _, s := range []domain.Status{domain.StatusUnknown, domain.StatusUp, domain.StatusDown} {
		for _, e := range []bool{true, false} {
			ms = append(ms, prometheus.MustNewConstMetric(sitesDesc, prometheus.GaugeValue,
				float64(byKey[key{s, e}]), string(s), strconv.FormatBool(e)))
		}
	}

	ms = append(ms,
		prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(pending)),
		prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(pool.Acquired), "acquired"),
		prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(pool.Idle), "idle"),
		prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(pool.Total), "total"),
	)
	return ms, nil
}
