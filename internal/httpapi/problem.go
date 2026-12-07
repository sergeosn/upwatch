// Package httpapi implements the REST API of SPEC §7 on net/http.
package httpapi

import (
	"fmt"
	"net/http"
	"sort"
)

// problemTypePrefix prefixes every problem type URI (SPEC §7.2).
const problemTypePrefix = "urn:upwatch:problem:"

// Problem codes of SPEC §7.2.
const (
	CodeInvalidJSON          = "invalid_json"
	CodeInvalidQueryParam    = "invalid_query_param"
	CodeInvalidCursor        = "invalid_cursor"
	CodeInvalidPathParam     = "invalid_path_param"
	CodeUnauthorized         = "unauthorized"
	CodeSiteNotFound         = "site_not_found"
	CodeRouteNotFound        = "route_not_found"
	CodeMethodNotAllowed     = "method_not_allowed"
	CodeSiteAlreadyExists    = "site_already_exists"
	CodeSiteLimitReached     = "site_limit_reached"
	CodePayloadTooLarge      = "payload_too_large"
	CodeUnsupportedMediaType = "unsupported_media_type"
	CodeValidationFailed     = "validation_failed"
	CodeInternalError        = "internal_error"
	CodeNotReady             = "not_ready"
)

// problemTitles maps each code to its human-readable title.
var problemTitles = map[string]string{
	CodeInvalidJSON:          "Invalid JSON",
	CodeInvalidQueryParam:    "Invalid query parameter",
	CodeInvalidCursor:        "Invalid cursor",
	CodeInvalidPathParam:     "Invalid path parameter",
	CodeUnauthorized:         "Unauthorized",
	CodeSiteNotFound:         "Site not found",
	CodeRouteNotFound:        "Route not found",
	CodeMethodNotAllowed:     "Method not allowed",
	CodeSiteAlreadyExists:    "Site already exists",
	CodeSiteLimitReached:     "Site limit reached",
	CodePayloadTooLarge:      "Payload too large",
	CodeUnsupportedMediaType: "Unsupported media type",
	CodeValidationFailed:     "Validation failed",
	CodeInternalError:        "Internal server error",
	CodeNotReady:             "Not ready",
}

// internalErrorDetail is the only detail a 500 response ever carries, so no
// internals leak (SPEC §7.2).
const internalErrorDetail = "Internal server error."

// Problem is an RFC 9457 problem document (SPEC §7.2), served as
// application/problem+json.
type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Code   string `json:"code"`
	// RequestID is null until request IDs are assigned (T-54).
	RequestID *string `json:"request_id"`
	// Errors is present only for validation_failed.
	Errors []FieldError `json:"errors,omitempty"`
}

// FieldError is one field-level validation error (SPEC §7.2).
type FieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// newProblem builds a problem without field errors. A 500 always gets the
// fixed internal-error detail, whatever detail is passed.
func newProblem(status int, code, detail string) Problem {
	title, ok := problemTitles[code]
	if !ok {
		title = http.StatusText(status)
	}
	if status == http.StatusInternalServerError {
		detail = internalErrorDetail
	}
	return Problem{
		Type:   problemTypePrefix + code,
		Title:  title,
		Status: status,
		Detail: detail,
		Code:   code,
	}
}

// internalProblem is the 500 internal_error problem.
func internalProblem() Problem {
	return newProblem(http.StatusInternalServerError, CodeInternalError, internalErrorDetail)
}

// validationProblem is the 422 validation_failed problem for errs, sorted by
// field name (stable, so errors of one field keep their order).
func validationProblem(errs []FieldError) Problem {
	sorted := sortFieldErrors(errs)

	noun := "fields"
	if len(sorted) == 1 {
		noun = "field"
	}
	p := newProblem(http.StatusUnprocessableEntity, CodeValidationFailed,
		fmt.Sprintf("Request body has %d invalid %s.", len(sorted), noun))
	p.Errors = sorted
	return p
}

// sortFieldErrors returns a copy of errs sorted by field name (SPEC §7.2).
// The sort is stable, so errors of one field keep their order.
func sortFieldErrors(errs []FieldError) []FieldError {
	sorted := make([]FieldError, len(errs))
	copy(sorted, errs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Field < sorted[j].Field })
	return sorted
}
