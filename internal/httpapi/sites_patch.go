package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/sergeosn/upwatch/internal/domain"
)

// Field error codes of SPEC §7.2 produced only by PATCH (FR-6 AC2).
const (
	fieldCodeImmutable      = "immutable"
	fieldCodeNullNotAllowed = "null_not_allowed"
)

// patchSiteRequest is the decoded body of PATCH /api/v1/sites/{id}
// (SPEC §7.4.5): the updatable keys present with a non-null value, still
// unvalidated (Name is not trimmed yet).
type patchSiteRequest struct {
	Name            *string
	IntervalSeconds *int
	TimeoutSeconds  *int
	Enabled         *bool
}

// patchSite handles PATCH /api/v1/sites/{id} with JSON merge semantics:
// only the keys present are changed (FR-6, FR-7).
//
// Order of checks: path id (400), body syntax, unknown keys and JSON types
// (400 invalid_json), site existence (404), then every field error at once
// (422: immutable url, null values, the create rules and the budget rule
// against the resulting interval and timeout).
func (a *api) patchSite(w http.ResponseWriter, r *http.Request) {
	id, p := parseID(r.PathValue("id"))
	if p != nil {
		a.writeProblem(w, r, *p)
		return
	}
	var raw map[string]json.RawMessage
	if !a.decode(w, r, &raw) {
		return
	}
	req, errs, jerr := parsePatch(raw)
	if jerr != nil {
		a.writeProblem(w, r, newProblem(http.StatusBadRequest, CodeInvalidJSON, jerr.detail))
		return
	}

	// The budget rule needs the values the update leaves unchanged.
	existing, err := a.sites.GetSite(r.Context(), id)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "getting site for update failed", err)
		return
	}

	u, verrs := validatePatch(req, existing, a.limits)
	if errs = append(errs, verrs...); len(errs) > 0 {
		a.writeProblem(w, r, validationProblem(errs))
		return
	}

	site, err := a.sites.UpdateSite(r.Context(), id, u, a.clock.Now())
	switch {
	case errors.Is(err, domain.ErrNotFound): // deleted since it was loaded
		a.writeProblem(w, r, siteNotFound(id))
		return
	case err != nil:
		a.internalError(w, r, "updating site failed", err)
		return
	}
	a.writeJSON(w, r, http.StatusOK, newSiteView(&site))
}

// parsePatch turns the body's keys into a patchSiteRequest (FR-6 AC1, AC2).
//
// A nil map (body "null"), an unknown key or a value of the wrong JSON type
// is a *jsonError (400 invalid_json); keys are examined in sorted order so
// the reported key is deterministic. A present "url" key and null values are
// field errors (immutable, null_not_allowed), reported with the other
// field errors of the request.
func parsePatch(raw map[string]json.RawMessage) (patchSiteRequest, []FieldError, *jsonError) {
	var (
		req  patchSiteRequest
		errs []FieldError
	)
	if raw == nil {
		return req, nil, &jsonError{detail: "Request body must be a JSON object, not null."}
	}

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		v := raw[k]
		var dst any
		switch k {
		case "url":
			errs = append(errs, FieldError{Field: k, Code: fieldCodeImmutable, Message: "cannot be changed"})
			continue
		case "name":
			dst = &req.Name
		case "interval_seconds":
			dst = &req.IntervalSeconds
		case "timeout_seconds":
			dst = &req.TimeoutSeconds
		case "enabled":
			dst = &req.Enabled
		default:
			return patchSiteRequest{}, nil, &jsonError{
				detail: fmt.Sprintf("Request body contains unknown field %q.", k),
			}
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			errs = append(errs, FieldError{Field: k, Code: fieldCodeNullNotAllowed, Message: "must not be null"})
			continue
		}
		if err := json.Unmarshal(v, dst); err != nil {
			return patchSiteRequest{}, nil, &jsonError{
				detail: fmt.Sprintf("Field %q has the wrong JSON type.", k),
				err:    err,
			}
		}
	}
	return req, errs, nil
}

// validatePatch applies the create rules (SPEC §7.4.2) to the fields present
// in req and returns the update to store. When interval_seconds or
// timeout_seconds is present and both resulting values are in range, the
// budget rule is checked against the resulting pair, taking the missing one
// from existing (FR-6 AC1).
func validatePatch(req patchSiteRequest, existing domain.Site, lim Limits) (domain.SiteUpdate, []FieldError) {
	var (
		u    domain.SiteUpdate
		errs []FieldError
	)

	if req.Name != nil {
		name, fe := validateName(*req.Name)
		if fe != nil {
			errs = append(errs, *fe)
		} else {
			u.Name = &name
		}
	}

	interval, intervalOK := existing.IntervalSeconds, true
	if req.IntervalSeconds != nil {
		interval = *req.IntervalSeconds
		if fe := checkRange("interval_seconds", interval, wholeSeconds(lim.MinInterval), wholeSeconds(lim.MaxInterval)); fe != nil {
			errs = append(errs, *fe)
			intervalOK = false
		}
		u.IntervalSeconds = req.IntervalSeconds
	}

	timeout, timeoutOK := existing.TimeoutSeconds, true
	if req.TimeoutSeconds != nil {
		timeout = *req.TimeoutSeconds
		if fe := checkRange("timeout_seconds", timeout, 1, wholeSeconds(lim.MaxTimeout)); fe != nil {
			errs = append(errs, *fe)
			timeoutOK = false
		}
		u.TimeoutSeconds = req.TimeoutSeconds
	}

	// An update that touches neither value cannot break the budget; a stored
	// pair that no longer fits the current settings does not block it.
	if (req.IntervalSeconds != nil || req.TimeoutSeconds != nil) && intervalOK && timeoutOK {
		if fe := checkBudget(interval, timeout, lim); fe != nil {
			errs = append(errs, *fe)
		}
	}

	u.Enabled = req.Enabled

	if len(errs) > 0 {
		return domain.SiteUpdate{}, errs
	}
	return u, nil
}
