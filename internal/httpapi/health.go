package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// Readiness checks the database for GET /readyz (SPEC §5.2).
type Readiness interface {
	Ping(ctx context.Context) error
}

// readyPingTimeout bounds the database ping of GET /readyz (FR-27 AC2).
const readyPingTimeout = time.Second

// statusBody is the body of a successful /healthz or /readyz response.
type statusBody struct {
	Status string `json:"status"`
}

// healthRoutes registers the liveness and readiness endpoints (SPEC §7.4.9).
// Neither requires authentication (FR-27 AC3).
func (a *api) healthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("GET /readyz", a.readyz)
}

// healthz handles GET /healthz: 200 while the process runs, without
// dependency checks (FR-27 AC1).
func (a *api) healthz(w http.ResponseWriter, r *http.Request) {
	a.writeJSON(w, r, http.StatusOK, statusBody{Status: "ok"})
}

// readyz handles GET /readyz: 200 only when the application reports ready
// (startup finished, shutdown not started) and a database ping succeeds
// within 1 s; otherwise 503 not_ready (FR-27 AC2). A missing Ready or
// Readiness dependency counts as not ready.
func (a *api) readyz(w http.ResponseWriter, r *http.Request) {
	if a.ready == nil || !a.ready() {
		a.writeProblem(w, r, notReady("The service is starting or shutting down."))
		return
	}
	if a.readiness == nil {
		a.writeProblem(w, r, notReady("The database is not configured."))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), readyPingTimeout)
	defer cancel()
	err := a.readiness.Ping(ctx)
	if err == nil {
		// A Ping that ignored the deadline and succeeded late still took too long.
		err = ctx.Err()
	}
	if err != nil {
		// DEBUG, not ERROR: probes poll /readyz during an outage, and the
		// scheduler already logs the outage once per tick (NFR-6).
		a.logger.DebugContext(r.Context(), "readiness ping failed", slog.String("error", err.Error()))
		a.writeProblem(w, r, notReady("The database is not reachable."))
		return
	}
	a.writeJSON(w, r, http.StatusOK, statusBody{Status: "ready"})
}

// notReady is the 503 not_ready problem.
func notReady(detail string) Problem {
	return newProblem(http.StatusServiceUnavailable, CodeNotReady, detail)
}
