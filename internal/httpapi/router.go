package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/sergeosn/upwatch/internal/clock"
)

// Deps holds the dependencies of the HTTP API.
type Deps struct {
	// Sites stores sites. When nil, the site endpoints are not registered
	// (their paths answer 404 route_not_found).
	Sites SiteRepository
	// History reads check and incident history. When nil, the history
	// endpoints are not registered.
	History HistoryRepository
	// Clock timestamps created sites. nil uses the system clock.
	Clock clock.Clock
	// Logger receives the API's log lines; it should already carry
	// component=httpapi (NFR-11). nil discards logs.
	Logger *slog.Logger
	// Limits holds the interval/timeout bounds and defaults for validation.
	Limits Limits
	// Resolver resolves site host names for the registration-time SSRF check
	// (FR-3); app passes net.DefaultResolver. nil fails closed: every host
	// name is rejected with unresolvable_host (IP literals are still checked).
	Resolver Resolver
	// AllowPrivate is SSRF_ALLOW_PRIVATE: it skips the blocked-address part
	// of the registration check; resolution failures are still rejected (FR-3 AC4).
	AllowPrivate bool
	// Readiness pings the database for /readyz. nil makes /readyz 503.
	Readiness Readiness
	// Ready reports whether startup finished and shutdown has not started;
	// app backs it with an atomic.Bool. nil makes /readyz 503.
	Ready func() bool
	// Metrics receives the HTTP request metrics; the zero value records
	// nothing.
	Metrics Metrics
	// MetricsHandler serves GET /metrics (FR-28); app passes the registry's
	// handler. When nil, the route is not registered.
	MetricsHandler http.Handler
	// APIToken is API_TOKEN: when non-empty, every /api/v1 request needs
	// "Authorization: Bearer <APIToken>" (FR-29). Empty disables auth.
	APIToken string
}

// api holds the dependencies shared by every handler.
type api struct {
	sites     SiteRepository
	history   HistoryRepository
	clock     clock.Clock
	logger    *slog.Logger
	limits    Limits
	hosts     hostChecker
	readiness Readiness
	ready     func() bool
	metrics   Metrics
	// metricsHandler serves GET /metrics; nil leaves the route out.
	metricsHandler http.Handler
}

// New returns the HTTP handler of the API (SPEC §7).
//
// Every request passes through the FR-34 chain (request ID, panic recovery,
// access log), then bearer authentication of /api/v1 paths when
// Deps.APIToken is set (FR-29); requests that match a route also get the
// NFR-8 content-type check and body limit.
//
// Requests that match no route get JSON problems instead of the ServeMux's
// plain-text defaults: 404 route_not_found, or 405 method_not_allowed with the
// mux's Allow header when the path exists for other methods (SPEC §7.2).
func New(d Deps) http.Handler {
	a := &api{
		sites: d.Sites, history: d.History, clock: d.Clock, logger: d.Logger, limits: d.Limits,
		hosts:     hostChecker{resolver: d.Resolver, allowPrivate: d.AllowPrivate},
		readiness: d.Readiness, ready: d.Ready,
		metrics: d.Metrics.withDefaults(), metricsHandler: d.MetricsHandler,
	}
	if a.logger == nil {
		a.logger = slog.New(slog.DiscardHandler)
	}
	if a.clock == nil {
		a.clock = clock.Real()
	}
	mux := http.NewServeMux()
	a.routes(mux)
	return a.withMiddleware(a.withAuth(d.APIToken, a.withJSONFallback(mux)))
}

// routes registers every endpoint on mux. An endpoint whose dependency is
// missing is left out rather than registered to fail at request time.
// The health endpoints are always present: /readyz answers 503 on its own
// when its dependencies are missing. Like them, /metrics needs no
// authentication (FR-27 AC3): withAuth checks only /api/v1 paths.
func (a *api) routes(mux *http.ServeMux) {
	a.healthRoutes(mux)
	if a.metricsHandler != nil {
		mux.Handle("GET /metrics", a.metricsHandler)
	}
	if a.sites != nil {
		a.siteRoutes(mux)
	}
	if a.history != nil {
		a.historyRoutes(mux)
	}
}

// withJSONFallback serves mux, and acts as the catch-all route for requests
// that match no pattern.
//
// The fallback is not registered as a "/" pattern on mux: a method-less "/"
// matches every request, so the mux would never report 405. Instead, an
// empty pattern from mux.Handler means "no route": the mux's own handler is
// run against a recorder to learn whether it is a 404 or a 405 (and the
// Allow header), and the matching problem is written. Only matched requests
// get the NFR-8 body checks, so an unknown route is a 404/405 whatever its
// content type.
func (a *api) withJSONFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			if a.withBodyLimits(w, r) {
				mux.ServeHTTP(w, r)
			}
			return
		}

		rec := &statusRecorder{header: http.Header{}}
		h.ServeHTTP(rec, r)
		if rec.status == http.StatusMethodNotAllowed {
			if allow := rec.header.Values("Allow"); len(allow) > 0 {
				w.Header()["Allow"] = allow
			}
			a.writeProblem(w, r, newProblem(http.StatusMethodNotAllowed, CodeMethodNotAllowed,
				"Method "+r.Method+" is not allowed for "+r.URL.Path+"."))
			return
		}
		a.writeProblem(w, r, newProblem(http.StatusNotFound, CodeRouteNotFound,
			"No route matches "+r.URL.Path+"."))
	})
}

// statusRecorder captures the status and headers of the mux's built-in
// 404/405 handlers and discards their plain-text body.
type statusRecorder struct {
	header http.Header
	status int
}

func (s *statusRecorder) Header() http.Header { return s.header }

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.WriteHeader(http.StatusOK)
	return len(b), nil
}
