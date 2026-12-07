package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/domain"
)

// TestNewRegistersSpecMetrics checks every non-DB-backed metric of SPEC §10:
// name, type and label names (NFR-12, S-6).
func TestNewRegistersSpecMetrics(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{Version: "v1.2.3", Commit: "abc123"})
	// Vectors without pre-initialised children are only gathered once used.
	m.HTTPRequestsTotal.WithLabelValues(http.MethodGet, "GET /api/v1/sites", "200").Inc()
	m.HTTPRequestDuration.WithLabelValues(http.MethodGet, "GET /api/v1/sites").Observe(0.01)

	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	type family struct {
		typ    string
		labels []string
	}
	got := make(map[string]family, len(mfs))
	for _, mf := range mfs {
		var labels []string
		if ms := mf.GetMetric(); len(ms) > 0 {
			for _, lp := range ms[0].GetLabel() {
				labels = append(labels, lp.GetName())
			}
		}
		got[mf.GetName()] = family{typ: mf.GetType().String(), labels: labels}
	}

	tests := []struct {
		name   string
		typ    string
		labels []string
	}{
		{"upwatch_build_info", "GAUGE", []string{"commit", "go_version", "version"}},
		{"upwatch_checks_total", "COUNTER", []string{"error_kind", "result"}},
		{"upwatch_check_duration_seconds", "HISTOGRAM", []string{"result"}},
		{"upwatch_check_attempts_total", "COUNTER", nil},
		{"upwatch_state_transitions_total", "COUNTER", []string{"to"}},
		{"upwatch_scheduler_lag_seconds", "HISTOGRAM", nil},
		{"upwatch_scheduler_claimed_total", "COUNTER", nil},
		{"upwatch_scheduler_skipped_ticks_total", "COUNTER", nil},
		{"upwatch_workers_busy", "GAUGE", nil},
		{"upwatch_workers_total", "GAUGE", nil},
		{"upwatch_result_store_errors_total", "COUNTER", nil},
		{"upwatch_notifications_created_total", "COUNTER", []string{"kind"}},
		{"upwatch_notifications_send_total", "COUNTER", []string{"kind", "outcome"}},
		{"upwatch_retention_deleted_total", "COUNTER", []string{"table"}},
		{"upwatch_http_requests_total", "COUNTER", []string{"code", "method", "route"}},
		{"upwatch_http_request_duration_seconds", "HISTOGRAM", []string{"method", "route"}},
		// Go and process collectors (SPEC §10).
		{"go_goroutines", "GAUGE", nil},
		{"process_start_time_seconds", "GAUGE", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, ok := got[tt.name]
			if !ok {
				t.Fatalf("metric %s not gathered", tt.name)
			}
			if f.typ != tt.typ {
				t.Errorf("type = %s, want %s", f.typ, tt.typ)
			}
			if !slices.Equal(f.labels, tt.labels) {
				t.Errorf("labels = %v, want %v", f.labels, tt.labels)
			}
		})
	}

	// DB-backed gauges belong to the scrape-time collector (T-56).
	for _, name := range []string{"upwatch_site_up", "upwatch_sites", "upwatch_notifications_pending", "upwatch_db_pool_conns"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s registered by New; it is collected from the database", name)
		}
	}
}

func TestBuildInfo(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{Version: "v1.2.3", Commit: "abc123"})
	want := `
# HELP upwatch_build_info Build metadata; always 1.
# TYPE upwatch_build_info gauge
upwatch_build_info{commit="abc123",go_version="` + runtime.Version() + `",version="v1.2.3"} 1
`
	if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(want), "upwatch_build_info"); err != nil {
		t.Error(err)
	}
}

func TestHistogramBuckets(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{})
	m.SchedulerLag.Observe(0.2)
	m.HTTPRequestDuration.WithLabelValues(http.MethodGet, RouteUnmatched).Observe(0.1)
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	want := map[string][]float64{
		"upwatch_check_duration_seconds":        {0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		"upwatch_scheduler_lag_seconds":         {0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
		"upwatch_http_request_duration_seconds": {.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}
	for _, mf := range mfs {
		buckets, ok := want[mf.GetName()]
		if !ok {
			continue
		}
		delete(want, mf.GetName())
		var got []float64
		for _, b := range mf.GetMetric()[0].GetHistogram().GetBucket() {
			got = append(got, b.GetUpperBound())
		}
		if !slices.Equal(got, buckets) {
			t.Errorf("%s buckets = %v, want %v", mf.GetName(), got, buckets)
		}
	}
	for name := range want {
		t.Errorf("histogram %s not gathered", name)
	}
}

func TestPreinitialisedLabels(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{})
	tests := []struct {
		name string
		want int
	}{
		{"upwatch_checks_total", 1 + len(FailureErrorKinds())},
		{"upwatch_check_duration_seconds", 2},
		{"upwatch_state_transitions_total", 2},
		{"upwatch_notifications_created_total", 4},
		{"upwatch_notifications_send_total", 4 * 3},
		{"upwatch_retention_deleted_total", 2},
		{"upwatch_http_requests_total", 0},
	}
	for _, tt := range tests {
		got, err := testutil.GatherAndCount(m.Registry(), tt.name)
		if err != nil {
			t.Fatalf("GatherAndCount(%s): %v", tt.name, err)
		}
		if got != tt.want {
			t.Errorf("%s: %d series, want %d", tt.name, got, tt.want)
		}
	}

	// Every FR-13 failure kind is exported at zero, plus result=success/none.
	for _, k := range FailureErrorKinds() {
		if !k.Valid() || k == domain.ErrorKindNone {
			t.Fatalf("FailureErrorKinds contains %q", k)
		}
		if v := testutil.ToFloat64(m.ChecksTotal.WithLabelValues(ResultFailure, string(k))); v != 0 {
			t.Errorf("checks_total{failure,%s} = %v, want 0", k, v)
		}
	}
}

func TestErrorKindLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   domain.ErrorKind
		want string
	}{
		{domain.ErrorKindNone, "none"},
		{domain.ErrorKindTimeout, "timeout"},
		{domain.ErrorKindHTTPStatus, "http_status"},
	}
	for _, tt := range tests {
		if got := ErrorKindLabel(tt.in); got != tt.want {
			t.Errorf("ErrorKindLabel(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestHandlerServesExposition(t *testing.T) {
	t.Parallel()

	m := New(BuildInfo{Version: "dev", Commit: "none"})
	m.ChecksTotal.WithLabelValues(ResultSuccess, ErrorKindNone).Inc()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))

	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain exposition format", ct)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	for _, line := range []string{
		`upwatch_checks_total{error_kind="none",result="success"} 1`,
		`upwatch_build_info{commit="none",go_version="` + runtime.Version() + `",version="dev"} 1`,
		"# TYPE upwatch_check_duration_seconds histogram",
		"go_goroutines ",
		"process_start_time_seconds ",
	} {
		if !strings.Contains(string(body), line) {
			t.Errorf("body missing %q", line)
		}
	}
}

func TestNewIsIndependent(t *testing.T) {
	t.Parallel()

	// Two instances must not share state (no global registry).
	a, b := New(BuildInfo{}), New(BuildInfo{})
	a.CheckAttemptsTotal.Add(3)
	if v := testutil.ToFloat64(b.CheckAttemptsTotal); v != 0 {
		t.Errorf("second instance check_attempts_total = %v, want 0", v)
	}
}
