package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// HistoryRepository reads the check and incident history of a site
// and its uptime report (SPEC §5.2). A missing site yields domain.ErrNotFound.
type HistoryRepository interface {
	// ListChecks returns up to p.Limit checks with checked_at in [from, to),
	// ordered checked_at DESC, id DESC, starting after p.After (FR-24).
	ListChecks(ctx context.Context, siteID int64, from, to time.Time, p domain.Page) ([]domain.Check, error)
	// ListIncidents returns up to p.Limit incidents ordered started_at DESC,
	// id DESC, starting after p.After; open filters on resolved_at being
	// null (true) or not (false), nil lists all (FR-26).
	ListIncidents(ctx context.Context, siteID int64, open *bool, p domain.Page) ([]domain.Incident, error)
	// Uptime returns the uptime report over [from, to); open incidents end
	// at min(now, to) (FR-25).
	Uptime(ctx context.Context, siteID int64, from, to time.Time, now time.Time) (domain.UptimeStats, error)
}

// defaultChecksRange is the length of the check history range when "from"
// is not given (FR-24 AC1).
const defaultChecksRange = 24 * time.Hour

// historyRoutes registers the history endpoints of SPEC §7.4 on mux.
func (a *api) historyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+sitesPath+"/{id}/checks", a.listChecks)
	mux.HandleFunc("GET "+sitesPath+"/{id}/incidents", a.listIncidents)
	mux.HandleFunc("GET "+sitesPath+"/{id}/uptime", a.uptime)
}

// listChecks handles GET /api/v1/sites/{id}/checks (FR-24).
func (a *api) listChecks(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	q := r.URL.Query()
	from, to, p := a.checksRange(q)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	pg, limit, p := parsePage(q)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}

	checks, err := a.history.ListChecks(r.Context(), id, from, to, pg)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "listing checks failed", err)
		return
	}

	more := len(checks) > limit
	if more {
		checks = checks[:limit]
	}
	views := make([]checkView, len(checks))
	var last cursorKey
	for i := range checks {
		views[i] = newCheckView(&checks[i])
		last = cursorKey{Time: checks[i].CheckedAt, ID: checks[i].ID}
	}
	a.writeJSON(w, r, http.StatusOK, pageEnvelope(views, more, last))
}

// checksRange reads "from" and "to" (FR-24 AC1): to defaults to now, from
// to to − 24h; from ≥ to is a 400 invalid_query_param.
func (a *api) checksRange(q url.Values) (from, to time.Time, p *Problem) {
	fromP, p := parseTimeParam(q, "from")
	if p != nil {
		return time.Time{}, time.Time{}, p
	}
	toP, p := parseTimeParam(q, "to")
	if p != nil {
		return time.Time{}, time.Time{}, p
	}
	to = a.clock.Now()
	if toP != nil {
		to = *toP
	}
	from = to.Add(-defaultChecksRange)
	if fromP != nil {
		from = *fromP
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, queryProblem("from", "must be earlier than \"to\" (%s).", formatTime(to))
	}
	return from, to, nil
}

// listIncidents handles GET /api/v1/sites/{id}/incidents (FR-26).
func (a *api) listIncidents(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	q := r.URL.Query()
	open, p := parseBoolParam(q, "open")
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	pg, limit, p := parsePage(q)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}

	incidents, err := a.history.ListIncidents(r.Context(), id, open, pg)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "listing incidents failed", err)
		return
	}

	more := len(incidents) > limit
	if more {
		incidents = incidents[:limit]
	}
	views := make([]incidentView, len(incidents))
	var last cursorKey
	for i := range incidents {
		views[i] = newIncidentView(&incidents[i])
		last = cursorKey{Time: incidents[i].StartedAt, ID: incidents[i].ID}
	}
	a.writeJSON(w, r, http.StatusOK, pageEnvelope(views, more, last))
}

// parsePage reads "limit" and the time-ordered "cursor" of a history list.
// The returned page asks for one row more than limit, which tells whether
// another page follows (SPEC §7.3).
func parsePage(q url.Values) (domain.Page, int, *Problem) {
	limit, p := parseLimit(q)
	if p != nil {
		return domain.Page{}, 0, p
	}
	cursor, p := parseCursor(q, true)
	if p != nil {
		return domain.Page{}, 0, p
	}
	pg := domain.Page{Limit: limit + 1}
	if cursor != nil {
		pg.After = &domain.Cursor{T: cursor.Time, ID: cursor.ID}
	}
	return pg, limit, nil
}
