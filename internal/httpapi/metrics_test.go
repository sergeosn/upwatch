package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// newTestMetrics returns request metrics registered on a fresh registry, so
// tests can read them back with testutil.
func newTestMetrics(t *testing.T) (Metrics, *prometheus.Registry) {
	t.Helper()
	m := metrics.New(metrics.BuildInfo{Version: "test", Commit: "abc"})
	return Metrics{Requests: m.HTTPRequestsTotal, Duration: m.HTTPRequestDuration}, m.Registry()
}

// SPEC §10: upwatch_http_requests_total{method, route, code} counts every
// request with route = matched pattern or "unmatched"; panics count as 500.
func TestHTTPRequestMetrics(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		target string
		route  string
		code   string
	}{
		{name: "matched", method: http.MethodGet, target: "/ok/7", route: "GET /ok/{id}", code: "201"},
		{name: "nothing written", method: http.MethodGet, target: "/empty", route: "GET /empty", code: "200"},
		{name: "404", method: http.MethodGet, target: "/missing", route: unmatchedRoute, code: "404"},
		{name: "405", method: http.MethodPost, target: "/ok/7", route: unmatchedRoute, code: "405"},
		{name: "panic", method: http.MethodGet, target: "/panic", route: "GET /panic", code: "500"},
		{name: "non-standard method", method: "BREW", target: "/ok/7", route: unmatchedRoute, code: "405"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, _ := newTestMetrics(t)
			a := middlewareAPI(&syncBuffer{}, &fakeTicker{now: testNow, step: 250 * time.Millisecond})
			a.metrics = m
			h := middlewareRouter(a)
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil))

			wantMethod := tt.method
			if tt.method == "BREW" {
				wantMethod = otherMethod
			}
			if got := testutil.CollectAndCount(m.Requests); got != 1 {
				t.Errorf("request series = %d, want 1", got)
			}
			if got := testutil.ToFloat64(m.Requests.WithLabelValues(wantMethod, tt.route, tt.code)); got != 1 {
				t.Errorf("http_requests_total{%s,%s,%s} = %v, want 1", wantMethod, tt.route, tt.code, got)
			}
			want := `
# HELP upwatch_http_request_duration_seconds API request duration.
# TYPE upwatch_http_request_duration_seconds histogram
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.005"} 0
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.01"} 0
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.025"} 0
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.05"} 0
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.1"} 0
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.25"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="0.5"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="1"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="2.5"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="5"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="10"} 1
upwatch_http_request_duration_seconds_bucket{method="` + wantMethod + `",route="` + tt.route + `",le="+Inf"} 1
upwatch_http_request_duration_seconds_sum{method="` + wantMethod + `",route="` + tt.route + `"} 0.25
upwatch_http_request_duration_seconds_count{method="` + wantMethod + `",route="` + tt.route + `"} 1
`
			if err := testutil.CollectAndCompare(m.Duration, strings.NewReader(want)); err != nil {
				t.Errorf("duration histogram: %v", err)
			}
		})
	}
}

func TestMethodLabel(t *testing.T) {
	t.Parallel()
	for _, m := range []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace,
	} {
		if got := methodLabel(m); got != m {
			t.Errorf("methodLabel(%q) = %q, want unchanged", m, got)
		}
	}
	for _, m := range []string{"", "get", "PROPFIND", strings.Repeat("X", 100)} {
		if got := methodLabel(m); got != otherMethod {
			t.Errorf("methodLabel(%q) = %q, want %q", m, got, otherMethod)
		}
	}
}

// FR-28: GET /metrics serves the registry in the Prometheus text format,
// without authentication, and the scrape is itself counted under its pattern.
func TestMetricsEndpoint(t *testing.T) {
	t.Parallel()
	reg := metrics.New(metrics.BuildInfo{Version: "1.2.3", Commit: "abc"})
	m := Metrics{Requests: reg.HTTPRequestsTotal, Duration: reg.HTTPRequestDuration}
	h := New(Deps{
		Clock:          clock.NewFake(testNow),
		Metrics:        m,
		MetricsHandler: reg.Handler(),
	})

	// Make one request first so its series appears in the scrape.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain exposition format", ct)
	}
	if rec.Header().Get(requestIDHeader) == "" {
		t.Errorf("/metrics response has no %s; it must pass through the middleware chain", requestIDHeader)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`upwatch_build_info{commit="abc",go_version="`,
		`upwatch_http_requests_total{code="200",method="GET",route="GET /healthz"} 1`,
		`upwatch_http_request_duration_seconds_count{method="GET",route="GET /healthz"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("scrape lacks %q:\n%s", want, body)
		}
	}

	// The scrape itself is counted once it finished.
	if got := testutil.ToFloat64(m.Requests.WithLabelValues(http.MethodGet, "GET /metrics", "200")); got != 1 {
		t.Errorf("http_requests_total for GET /metrics = %v, want 1", got)
	}

	// Only GET (and HEAD) are routed.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/metrics", nil))
	assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
}

// Without a MetricsHandler the route is not registered.
func TestMetricsEndpointAbsentWithoutHandler(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	New(Deps{}).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	assertProblem(t, rec, http.StatusNotFound, CodeRouteNotFound)
}
