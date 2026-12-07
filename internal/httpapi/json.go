package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
)

// Content types of SPEC §7.1.
const (
	contentTypeJSON    = "application/json; charset=utf-8"
	contentTypeProblem = "application/problem+json"
)

// writeJSON writes v as a JSON response with the given status. v is encoded
// before any header is sent, so an encoding failure becomes a clean 500.
func (a *api) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		a.logger.ErrorContext(r.Context(), "encoding JSON response failed", slog.String("error", err.Error()))
		a.writeProblem(w, r, internalProblem())
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	a.writeBody(w, r, body)
}

// writeProblem writes p as application/problem+json with status p.Status.
//
// request_id is filled from the request context (FR-34 AC2); it stays null
// only for a request that bypassed the middleware chain.
func (a *api) writeProblem(w http.ResponseWriter, r *http.Request, p Problem) {
	if id := requestIDFrom(r.Context()); id != "" {
		p.RequestID = &id
	}
	body, err := json.Marshal(p)
	if err != nil { // a Problem holds only strings and ints; kept for safety.
		a.logger.ErrorContext(r.Context(), "encoding problem failed", slog.String("error", err.Error()))
		http.Error(w, internalErrorDetail, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentTypeProblem)
	w.WriteHeader(p.Status)
	a.writeBody(w, r, body)
}

// writeBody writes a response body followed by a newline. A failed write
// means the client went away; it is logged at DEBUG.
func (a *api) writeBody(w http.ResponseWriter, r *http.Request, body []byte) {
	if _, err := w.Write(append(body, '\n')); err != nil {
		a.logger.DebugContext(r.Context(), "writing response failed", slog.String("error", err.Error()))
	}
}

// jsonError is a request body that is not exactly one JSON value matching
// the target type (SPEC §7.2 invalid_json). Its detail is safe to show to
// clients.
type jsonError struct {
	detail string
	err    error
}

func (e *jsonError) Error() string { return "invalid JSON body: " + e.detail }
func (e *jsonError) Unwrap() error { return e.err }

// decodeJSON decodes exactly one JSON value from body into dst. Unknown
// fields, malformed JSON, wrong JSON types, an empty body and trailing data
// after the value are rejected with a *jsonError (NFR-8). Other read errors
// are returned wrapped as they are.
func decodeJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return classifyDecodeError(err)
	}
	// Only whitespace may follow the value.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return fmt.Errorf("read request body: %w", err)
		}
		return &jsonError{detail: "Request body must contain a single JSON value.", err: err}
	}
	return nil
}

// unknownFieldPrefix is how encoding/json reports DisallowUnknownFields
// violations; it has no typed error for them.
const unknownFieldPrefix = "json: unknown field "

// classifyDecodeError maps a json.Decoder error to a *jsonError with a
// client-safe detail.
func classifyDecodeError(err error) error {
	var (
		syntaxErr *json.SyntaxError
		typeErr   *json.UnmarshalTypeError
	)
	switch {
	case errors.Is(err, io.EOF):
		return &jsonError{detail: "Request body is empty.", err: err}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return &jsonError{detail: "Request body is not valid JSON: unexpected end of input.", err: err}
	case errors.As(err, &syntaxErr):
		return &jsonError{
			detail: fmt.Sprintf("Request body is not valid JSON at byte %d.", syntaxErr.Offset),
			err:    err,
		}
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return &jsonError{
				detail: fmt.Sprintf("Request body must be a JSON %s, not %s.", jsonKind(typeErr.Type.Kind()), typeErr.Value),
				err:    err,
			}
		}
		return &jsonError{
			detail: fmt.Sprintf("Field %q must not be a JSON %s.", typeErr.Field, typeErr.Value),
			err:    err,
		}
	case strings.HasPrefix(err.Error(), unknownFieldPrefix):
		return &jsonError{
			detail: fmt.Sprintf("Request body contains unknown field %s.", strings.TrimPrefix(err.Error(), unknownFieldPrefix)),
			err:    err,
		}
	default:
		return fmt.Errorf("read request body: %w", err)
	}
}

// jsonKind names the JSON value that corresponds to a Go kind.
func jsonKind(k reflect.Kind) string {
	switch k {
	case reflect.Struct, reflect.Map:
		return "object"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	default:
		return "number"
	}
}

// decode decodes the request body into dst. On failure it writes the error
// response (400 invalid_json, 413 payload_too_large when the body exceeds
// the NFR-8 limit, or 500 for other read errors) and returns false.
func (a *api) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := decodeJSON(r.Body, dst)
	if err == nil {
		return true
	}
	var je *jsonError
	if errors.As(err, &je) {
		a.writeProblem(w, r, newProblem(http.StatusBadRequest, CodeInvalidJSON, je.detail))
		return false
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		a.writeProblem(w, r, newProblem(http.StatusRequestEntityTooLarge, CodePayloadTooLarge,
			fmt.Sprintf("Request body must not exceed %d bytes.", tooLarge.Limit)))
		return false
	}
	a.logger.ErrorContext(r.Context(), "reading request body failed", slog.String("error", err.Error()))
	a.writeProblem(w, r, internalProblem())
	return false
}
