package metrics

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/domain"
)

// fakeSource is a StatsSource with canned values. block makes every query
// wait for its context to end.
type fakeSource struct {
	up         []SiteUpRow
	counts     []SiteCountRow
	pending    int64
	pool       PoolStat
	upErr      error
	countsErr  error
	pendingErr error
	block      bool
}

func (f *fakeSource) wait(ctx context.Context) error {
	if !f.block {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeSource) SiteUp(ctx context.Context) ([]SiteUpRow, error) {
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return f.up, f.upErr
}

func (f *fakeSource) SiteCounts(context.Context) ([]SiteCountRow, error) {
	return f.counts, f.countsErr
}

func (f *fakeSource) PendingNotifications(context.Context) (int64, error) {
	return f.pending, f.pendingErr
}

func (f *fakeSource) PoolStat() PoolStat { return f.pool }

func newTestCollector(src StatsSource) (*DBCollector, *bytes.Buffer, *prometheus.Registry) {
	var buf bytes.Buffer
	c := NewDBCollector(src, slog.New(slog.NewJSONHandler(&buf, nil)))
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	return c, &buf, reg
}

func TestDBCollectorValuesAndLabels(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		up: []SiteUpRow{{SiteID: 1, Up: true}, {SiteID: 7, Up: false}},
		counts: []SiteCountRow{
			{Status: domain.StatusUp, Enabled: true, Count: 3},
			{Status: domain.StatusDown, Enabled: true, Count: 1},
			{Status: domain.StatusUnknown, Enabled: false, Count: 2},
		},
		pending: 5,
		pool:    PoolStat{Acquired: 2, Idle: 3, Total: 5},
	}
	_, logs, reg := newTestCollector(src)

	want := `
# HELP upwatch_db_pool_conns Database pool connections by state.
# TYPE upwatch_db_pool_conns gauge
upwatch_db_pool_conns{state="acquired"} 2
upwatch_db_pool_conns{state="idle"} 3
upwatch_db_pool_conns{state="total"} 5
# HELP upwatch_notifications_pending Pending notification rows.
# TYPE upwatch_notifications_pending gauge
upwatch_notifications_pending 5
# HELP upwatch_site_up 1 = up, 0 = down; only enabled sites with a known status.
# TYPE upwatch_site_up gauge
upwatch_site_up{site_id="1"} 1
upwatch_site_up{site_id="7"} 0
# HELP upwatch_sites Site counts by status and enabled flag.
# TYPE upwatch_sites gauge
upwatch_sites{enabled="false",status="down"} 0
upwatch_sites{enabled="false",status="unknown"} 2
upwatch_sites{enabled="false",status="up"} 0
upwatch_sites{enabled="true",status="down"} 1
upwatch_sites{enabled="true",status="unknown"} 0
upwatch_sites{enabled="true",status="up"} 3
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
	if logs.Len() != 0 {
		t.Errorf("unexpected log output: %s", logs)
	}

	// Values are read at scrape time: a removed site disappears at once.
	src.up = src.up[:1]
	if n, err := testutil.GatherAndCount(reg, "upwatch_site_up"); err != nil || n != 1 {
		t.Errorf("site_up series after removal = %d, %v; want 1", n, err)
	}
}

func TestDBCollectorTypes(t *testing.T) {
	t.Parallel()

	_, _, reg := newTestCollector(&fakeSource{up: []SiteUpRow{{SiteID: 1, Up: true}}})
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	want := map[string]string{
		"upwatch_site_up":               "GAUGE",
		"upwatch_sites":                 "GAUGE",
		"upwatch_notifications_pending": "GAUGE",
		"upwatch_db_pool_conns":         "GAUGE",
	}
	for _, mf := range mfs {
		if typ, ok := want[mf.GetName()]; ok {
			if got := mf.GetType().String(); got != typ {
				t.Errorf("%s type = %s, want %s", mf.GetName(), got, typ)
			}
			delete(want, mf.GetName())
		}
	}
	for name := range want {
		t.Errorf("%s not gathered", name)
	}
}

func TestDBCollectorErrorEmitsNothing(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")
	tests := []struct {
		name string
		src  *fakeSource
	}{
		{"site up", &fakeSource{upErr: boom}},
		{"site counts", &fakeSource{countsErr: boom}},
		{"pending", &fakeSource{pendingErr: boom}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.src.up = []SiteUpRow{{SiteID: 1, Up: true}}
			tt.src.pool = PoolStat{Total: 1}
			_, logs, reg := newTestCollector(tt.src)

			n, err := testutil.GatherAndCount(reg)
			if err != nil {
				t.Fatalf("GatherAndCount: %v", err)
			}
			if n != 0 {
				t.Errorf("gathered %d samples on error, want 0", n)
			}
			assertWarn(t, logs, "boom")
		})
	}
}

func TestDBCollectorTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, logs, reg := newTestCollector(&fakeSource{block: true})

		start := time.Now()
		n, err := testutil.GatherAndCount(reg)
		if err != nil {
			t.Fatalf("GatherAndCount: %v", err)
		}
		if n != 0 {
			t.Errorf("gathered %d samples after timeout, want 0", n)
		}
		if got := time.Since(start); got != DefaultCollectTimeout {
			t.Errorf("scrape took %s, want %s", got, DefaultCollectTimeout)
		}
		assertWarn(t, logs, context.DeadlineExceeded.Error())
	})
}

func TestDBCollectorWithMetricsRegistry(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{})
	m.Registry().MustRegister(NewDBCollector(&fakeSource{pending: 2}, slog.New(slog.DiscardHandler)))
	if v, err := testutil.GatherAndCount(m.Registry(), "upwatch_notifications_pending"); err != nil || v != 1 {
		t.Errorf("notifications_pending series = %d, %v; want 1", v, err)
	}
}

// assertWarn checks that logs hold exactly one WARN record mentioning msg.
func assertWarn(t *testing.T, logs *bytes.Buffer, msg string) {
	t.Helper()
	out := logs.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, msg) {
		t.Errorf("log = %q, want one WARN record containing %q", out, msg)
	}
}
