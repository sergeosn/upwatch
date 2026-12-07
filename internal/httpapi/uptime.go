package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// uptimePeriods are the values of the "period" parameter of the uptime
// report, each ending now (FR-25 AC1).
var uptimePeriods = map[string]time.Duration{
	"1h":  time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// defaultUptimePeriod applies when neither "period" nor "from"/"to" is given.
const defaultUptimePeriod = "24h"

// uptimeView is the uptime report of SPEC §7.4.7. Absent values are null.
type uptimeView struct {
	SiteID            int64    `json:"site_id"`
	From              string   `json:"from"`
	To                string   `json:"to"`
	TotalChecks       int64    `json:"total_checks"`
	SuccessfulChecks  int64    `json:"successful_checks"`
	FailedChecks      int64    `json:"failed_checks"`
	UptimePercent     *float64 `json:"uptime_percent"`
	AvgResponseTimeMS *int64   `json:"avg_response_time_ms"`
	P95ResponseTimeMS *int64   `json:"p95_response_time_ms"`
	IncidentCount     int64    `json:"incident_count"`
	DowntimeSeconds   int64    `json:"downtime_seconds"`
}

// uptime handles GET /api/v1/sites/{id}/uptime (FR-25).
func (a *api) uptime(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	now := a.clock.Now()
	from, to, p := uptimeRange(r.URL.Query(), now)
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}

	st, err := a.history.Uptime(r.Context(), id, from, to, now)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "uptime report failed", err)
		return
	}

	a.writeJSON(w, r, http.StatusOK, uptimeView{
		SiteID:            id,
		From:              formatTime(from),
		To:                formatTime(to),
		TotalChecks:       st.TotalChecks,
		SuccessfulChecks:  st.SuccessfulChecks,
		FailedChecks:      st.FailedChecks,
		UptimePercent:     st.UptimePercent,
		AvgResponseTimeMS: st.AvgResponseTimeMS,
		P95ResponseTimeMS: st.P95ResponseTimeMS,
		IncidentCount:     st.IncidentCount,
		DowntimeSeconds:   st.DowntimeSeconds,
	})
}

// uptimeRange selects the report range (FR-25 AC1): "period" ending now, or
// "from" and "to" together; both forms at once, or only one of from/to, is
// a 400 invalid_query_param. Neither form means period=24h. A "to" later
// than now is clamped to now; from ≥ to (after clamping) is a 400.
func uptimeRange(q url.Values, now time.Time) (from, to time.Time, p *Problem) {
	period, p := parseEnumParam(q, "period", "1h", "24h", "7d", "30d")
	if p != nil {
		return time.Time{}, time.Time{}, p
	}
	fromP, p := parseTimeParam(q, "from")
	if p != nil {
		return time.Time{}, time.Time{}, p
	}
	toP, p := parseTimeParam(q, "to")
	if p != nil {
		return time.Time{}, time.Time{}, p
	}

	switch {
	case period != nil && (fromP != nil || toP != nil):
		return time.Time{}, time.Time{}, queryProblem("period", "must not be combined with \"from\" or \"to\".")
	case fromP != nil && toP == nil:
		return time.Time{}, time.Time{}, queryProblem("to", "is required when \"from\" is given.")
	case fromP == nil && toP != nil:
		return time.Time{}, time.Time{}, queryProblem("from", "is required when \"to\" is given.")
	case fromP == nil:
		name := defaultUptimePeriod
		if period != nil {
			name = *period
		}
		return now.Add(-uptimePeriods[name]), now, nil
	}

	from, to = *fromP, *toP
	if to.After(now) {
		to = now
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, queryProblem("from", "must be earlier than \"to\" (%s).", formatTime(to))
	}
	return from, to, nil
}
