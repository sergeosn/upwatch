package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// SiteRepository stores sites (SPEC §5.2). Repository errors are
// domain.ErrNotFound, domain.ErrAlreadyExists and domain.ErrLimitReached,
// matched with errors.Is.
type SiteRepository interface {
	// CreateSite stores s. It returns domain.ErrLimitReached when maxSites
	// sites already exist; maxSites <= 0 means "no limit" (FR-9).
	CreateSite(ctx context.Context, s domain.NewSite, maxSites int, now time.Time) (domain.Site, error)
	// GetSite returns the site with its newest check as LastCheck.
	GetSite(ctx context.Context, id int64) (domain.Site, error)
	// ListSites returns up to p.Limit sites with id > p.After.ID, ordered by
	// id, each with its LastCheck.
	ListSites(ctx context.Context, f domain.SiteFilter, p domain.Page) ([]domain.Site, error)
	// UpdateSite applies the non-nil fields of u and returns the resulting
	// site with its LastCheck; an empty u changes nothing (FR-6, FR-7).
	UpdateSite(ctx context.Context, id int64, u domain.SiteUpdate, now time.Time) (domain.Site, error)
	// DeleteSite removes the site together with its checks and incidents (FR-8).
	DeleteSite(ctx context.Context, id int64) error
}

// sitesPath is the collection path; Location headers point below it.
const sitesPath = "/api/v1/sites"

// siteStatuses are the accepted values of the "status" filter (FR-4 AC1).
var siteStatuses = []string{
	string(domain.StatusUnknown), string(domain.StatusUp), string(domain.StatusDown),
}

// siteRoutes registers the site endpoints of SPEC §7.4 on mux.
func (a *api) siteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+sitesPath, a.createSite)
	mux.HandleFunc("GET "+sitesPath, a.listSites)
	mux.HandleFunc("GET "+sitesPath+"/{id}", a.getSite)
	mux.HandleFunc("PATCH "+sitesPath+"/{id}", a.patchSite)
	mux.HandleFunc("DELETE "+sitesPath+"/{id}", a.deleteSite)
}

// createSite handles POST /api/v1/sites (FR-1).
func (a *api) createSite(w http.ResponseWriter, r *http.Request) {
	var req createSiteRequest
	if !a.decode(w, r, &req) {
		return
	}
	ns, errs := validateCreate(r.Context(), req, a.limits, a.hosts)
	if len(errs) > 0 {
		a.writeProblem(w, r, validationProblem(errs))
		return
	}

	site, err := a.sites.CreateSite(r.Context(), ns, a.limits.MaxSites, a.clock.Now())
	switch {
	case errors.Is(err, domain.ErrLimitReached):
		a.writeProblem(w, r, newProblem(http.StatusConflict, CodeSiteLimitReached,
			fmt.Sprintf("The limit of %d sites is reached.", a.limits.MaxSites)))
		return
	case errors.Is(err, domain.ErrAlreadyExists):
		a.writeProblem(w, r, newProblem(http.StatusConflict, CodeSiteAlreadyExists,
			fmt.Sprintf("A site with URL %s already exists.", ns.URL)))
		return
	case err != nil:
		a.internalError(w, r, "creating site failed", err)
		return
	}

	w.Header().Set("Location", sitesPath+"/"+strconv.FormatInt(site.ID, 10))
	a.writeJSON(w, r, http.StatusCreated, newSiteView(&site))
}

// listSites handles GET /api/v1/sites (FR-4).
func (a *api) listSites(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, p := parseLimit(q)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	cursor, p := parseCursor(q, false)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	status, p := parseEnumParam(q, "status", siteStatuses...)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	enabled, p := parseBoolParam(q, "enabled")
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}

	var f domain.SiteFilter
	if status != nil {
		s := domain.Status(*status)
		f.Status = &s
	}
	f.Enabled = enabled

	// One extra row tells whether another page follows (SPEC §7.3).
	pg := domain.Page{Limit: limit + 1}
	if cursor != nil {
		pg.After = &domain.Cursor{ID: cursor.ID}
	}
	sites, err := a.sites.ListSites(r.Context(), f, pg)
	if err != nil {
		a.internalError(w, r, "listing sites failed", err)
		return
	}

	more := len(sites) > limit
	if more {
		sites = sites[:limit]
	}
	views := make([]siteView, len(sites))
	var last cursorKey
	for i := range sites {
		views[i] = newSiteView(&sites[i])
		last.ID = sites[i].ID
	}
	a.writeJSON(w, r, http.StatusOK, pageEnvelope(views, more, last))
}

// getSite handles GET /api/v1/sites/{id} (FR-5).
func (a *api) getSite(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	site, err := a.sites.GetSite(r.Context(), id)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "getting site failed", err)
		return
	}
	a.writeJSON(w, r, http.StatusOK, newSiteView(&site))
}

// deleteSite handles DELETE /api/v1/sites/{id} (FR-8): 204 with an empty body.
func (a *api) deleteSite(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	err := a.sites.DeleteSite(r.Context(), id)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "deleting site failed", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// siteNotFound is the 404 site_not_found problem for id.
func siteNotFound(id int64) Problem {
	return newProblem(http.StatusNotFound, CodeSiteNotFound, fmt.Sprintf("Site %d does not exist.", id))
}

// internalError logs err at ERROR and writes the 500 internal_error problem,
// whose detail never carries err (SPEC §7.2).
func (a *api) internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	a.logger.ErrorContext(r.Context(), msg, slog.String("error", err.Error()))
	a.writeProblem(w, r, internalProblem())
}
