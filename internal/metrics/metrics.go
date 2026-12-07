// Package metrics defines the Prometheus metrics of SPEC §10 in a custom
// registry and serves them over HTTP.
//
// The DB-backed gauges (upwatch_site_up, upwatch_sites,
// upwatch_notifications_pending, upwatch_db_pool_conns) are collected at
// scrape time by a separate collector registered on the same registry.
package metrics

import (
	"net/http"
	"runtime"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/sergeosn/upwatch/internal/domain"
)

const namespace = "upwatch"

// Label values used by the metrics (SPEC §10).
const (
	ResultSuccess = "success"
	ResultFailure = "failure"

	// ErrorKindNone is the error_kind label value of a successful check.
	ErrorKindNone = "none"

	OutcomeSent   = "sent"
	OutcomeRetry  = "retry"
	OutcomeFailed = "failed"

	TableChecks        = "checks"
	TableNotifications = "notifications"

	// RouteUnmatched is the route label value of a request no pattern matched.
	RouteUnmatched = "unmatched"
)

// Histogram buckets fixed by SPEC §10.
var (
	checkDurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	schedulerLagBuckets  = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60}
)

// BuildInfo is the build metadata exported by upwatch_build_info.
type BuildInfo struct {
	Version string
	Commit  string
}

// Metrics holds the registry and every metric that components update directly.
type Metrics struct {
	reg *prometheus.Registry

	ChecksTotal            *prometheus.CounterVec   // result, error_kind
	CheckDuration          *prometheus.HistogramVec // result
	CheckAttemptsTotal     prometheus.Counter
	StateTransitionsTotal  *prometheus.CounterVec // to
	SchedulerLag           prometheus.Histogram
	SchedulerClaimedTotal  prometheus.Counter
	SchedulerSkippedTicks  prometheus.Counter
	WorkersBusy            prometheus.Gauge
	WorkersTotal           prometheus.Gauge
	ResultStoreErrorsTotal prometheus.Counter
	NotificationsCreated   *prometheus.CounterVec // kind
	NotificationsSendTotal *prometheus.CounterVec // kind, outcome
	RetentionDeletedTotal  *prometheus.CounterVec // table
	HTTPRequestsTotal      *prometheus.CounterVec // method, route, code
	HTTPRequestDuration    *prometheus.HistogramVec
	buildInfo              *prometheus.GaugeVec
}

// New creates a custom registry with the Go and process collectors and every
// metric of SPEC §10 except the DB-backed gauges. Label combinations whose
// values are fixed by the spec are pre-initialised so they appear at zero.
func New(info BuildInfo) *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "build_info", Help: "Build metadata; always 1.",
		}, []string{"version", "commit", "go_version"}),
		ChecksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "checks_total", Help: "Finished, stored checks.",
		}, []string{"result", "error_kind"}),
		CheckDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "check_duration_seconds",
			Help:    "Whole check duration including retries.",
			Buckets: checkDurationBuckets,
		}, []string{"result"}),
		CheckAttemptsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "check_attempts_total", Help: "HTTP attempts made.",
		}),
		StateTransitionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "state_transitions_total", Help: "Site status transitions.",
		}, []string{"to"}),
		SchedulerLag: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "scheduler_lag_seconds",
			Help:    "Delay between a job's due time and its claim time.",
			Buckets: schedulerLagBuckets,
		}),
		SchedulerClaimedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "scheduler_claimed_total", Help: "Jobs claimed.",
		}),
		SchedulerSkippedTicks: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "scheduler_skipped_ticks_total",
			Help: "Scheduler ticks skipped because no worker was free.",
		}),
		WorkersBusy: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "workers_busy", Help: "Workers running a check.",
		}),
		WorkersTotal: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "workers_total", Help: "Configured worker count (WORKER_COUNT).",
		}),
		ResultStoreErrorsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "result_store_errors_total", Help: "Failed RecordResult transactions.",
		}),
		NotificationsCreated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "notifications_created_total", Help: "Notifications enqueued.",
		}, []string{"kind"}),
		NotificationsSendTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "notifications_send_total", Help: "Notification delivery attempts by outcome.",
		}, []string{"kind", "outcome"}),
		RetentionDeletedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "retention_deleted_total", Help: "Rows deleted by the retention job.",
		}, []string{"table"}),
		HTTPRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "http_requests_total", Help: "API requests.",
		}, []string{"method", "route", "code"}),
		HTTPRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "http_request_duration_seconds",
			Help:    "API request duration.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
	}

	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.buildInfo,
		m.ChecksTotal,
		m.CheckDuration,
		m.CheckAttemptsTotal,
		m.StateTransitionsTotal,
		m.SchedulerLag,
		m.SchedulerClaimedTotal,
		m.SchedulerSkippedTicks,
		m.WorkersBusy,
		m.WorkersTotal,
		m.ResultStoreErrorsTotal,
		m.NotificationsCreated,
		m.NotificationsSendTotal,
		m.RetentionDeletedTotal,
		m.HTTPRequestsTotal,
		m.HTTPRequestDuration,
	)

	m.buildInfo.WithLabelValues(info.Version, info.Commit, runtime.Version()).Set(1)
	m.preinitialise()
	return m
}

// preinitialise creates the label combinations whose values are enumerated by
// SPEC §10, so that they are exported at zero before the first event.
func (m *Metrics) preinitialise() {
	m.ChecksTotal.WithLabelValues(ResultSuccess, ErrorKindNone)
	for _, k := range FailureErrorKinds() {
		m.ChecksTotal.WithLabelValues(ResultFailure, string(k))
	}
	for _, r := range []string{ResultSuccess, ResultFailure} {
		m.CheckDuration.WithLabelValues(r)
	}
	for _, to := range []domain.Status{domain.StatusUp, domain.StatusDown} {
		m.StateTransitionsTotal.WithLabelValues(string(to))
	}
	for _, k := range notificationKinds() {
		m.NotificationsCreated.WithLabelValues(string(k))
		for _, o := range []string{OutcomeSent, OutcomeRetry, OutcomeFailed} {
			m.NotificationsSendTotal.WithLabelValues(string(k), o)
		}
	}
	for _, t := range []string{TableChecks, TableNotifications} {
		m.RetentionDeletedTotal.WithLabelValues(t)
	}
}

// FailureErrorKinds returns the FR-13 error kinds of a failed check.
func FailureErrorKinds() []domain.ErrorKind {
	return []domain.ErrorKind{
		domain.ErrorKindTimeout,
		domain.ErrorKindDNS,
		domain.ErrorKindConnection,
		domain.ErrorKindTLS,
		domain.ErrorKindHTTPStatus,
		domain.ErrorKindTooManyRedirects,
		domain.ErrorKindBlockedAddress,
		domain.ErrorKindOther,
	}
}

// ErrorKindLabel maps an error kind to its error_kind label value.
func ErrorKindLabel(k domain.ErrorKind) string {
	if k == domain.ErrorKindNone {
		return ErrorKindNone
	}
	return string(k)
}

func notificationKinds() []domain.NotificationKind {
	return []domain.NotificationKind{
		domain.NotificationDown,
		domain.NotificationUp,
		domain.NotificationFlappingStart,
		domain.NotificationFlappingEnd,
	}
}

// Registry returns the registry, for registering additional collectors
// (the DB-backed gauges) and for tests.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves the registry in the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}
