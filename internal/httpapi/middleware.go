package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// requestIDHeader carries the request ID in both directions (FR-34 AC2).
const requestIDHeader = "X-Request-ID"

// requestIDBytes is the size of a generated request ID before hex encoding.
const requestIDBytes = 16

// maxBodyBytes is the request body limit of NFR-8 (64 KiB).
const maxBodyBytes = 64 << 10

// unmatchedRoute is the access-log and metrics route of a request that
// matched no pattern (SPEC §10).
const unmatchedRoute = "unmatched"

// otherMethod is the method label of a request whose method is not one of the
// standard HTTP methods. net/http accepts any token as a method, so using it
// verbatim would let clients create unbounded label values.
const otherMethod = "OTHER"

// validRequestID is the shape of a client-supplied request ID that is reused.
var validRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Metrics are the HTTP API's request metrics (SPEC §10). A nil field is
// replaced by an unregistered collector, so the zero value records nothing
// visible.
type Metrics struct {
	// Requests is upwatch_http_requests_total{method, route, code}.
	Requests *prometheus.CounterVec
	// Duration is upwatch_http_request_duration_seconds{method, route}.
	Duration *prometheus.HistogramVec
}

// withDefaults fills nil fields with unregistered collectors.
func (m Metrics) withDefaults() Metrics {
	if m.Requests == nil {
		m.Requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "http_requests_total"},
			[]string{"method", "route", "code"})
	}
	if m.Duration == nil {
		m.Duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "http_request_duration_seconds"},
			[]string{"method", "route"})
	}
	return m
}

// requestIDKey is the context key of the request ID.
type requestIDKey struct{}

// requestIDFrom returns the request ID stored in ctx, or "" if there is none.
func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// newRequestID returns 16 random bytes, hex-encoded (32 characters).
func newRequestID() string {
	b := make([]byte, requestIDBytes)
	// crypto/rand.Read never returns an error (it crashes the program
	// irrecoverably instead), so the error is not checked.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// withMiddleware wraps h in the request chain of FR-34, outermost first:
// request ID, panic recovery, access log.
func (a *api) withMiddleware(h http.Handler) http.Handler {
	return a.withRequestID(a.withRecover(a.withAccessLog(h)))
}

// withRequestID reuses a valid incoming X-Request-ID or generates a new one,
// sets it on the response and stores it in the request context, where
// writeProblem picks it up (FR-34 AC2).
func (a *api) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestIDHeader)
		if !validRequestID.MatchString(id) {
			id = newRequestID()
		}
		w.Header().Set(requestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// withRecover turns a panic in next into a 500 internal_error and an ERROR
// log line with the stack trace (FR-34 AC3). http.ErrAbortHandler is passed
// on untouched. If the response had already started, a 500 can no longer be
// sent; the response is aborted instead so the client does not mistake the
// partial body for a complete one.
func (a *api) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &responseWriter{ResponseWriter: w}
		defer a.recoverPanic(rw, r)
		next.ServeHTTP(rw, r)
	})
}

// recoverPanic is withRecover's deferred handler; it must be deferred
// directly so that recover stops the panic.
func (a *api) recoverPanic(rw *responseWriter, r *http.Request) {
	p := recover()
	if p == nil {
		return
	}
	if p == http.ErrAbortHandler { //nolint:errorlint // sentinel compared as net/http does.
		panic(p)
	}
	a.logger.ErrorContext(r.Context(), "panic in HTTP handler",
		slog.Any("panic", p),
		slog.String("stack", string(debug.Stack())),
		slog.String("request_id", requestIDFrom(r.Context())),
	)
	if rw.wroteHeader() {
		panic(http.ErrAbortHandler)
	}
	a.writeProblem(rw, r, internalProblem())
}

// withAccessLog writes one INFO "http request" line per request (FR-34 AC1)
// and records upwatch_http_requests_total and
// upwatch_http_request_duration_seconds (SPEC §10).
//
// route is r.Pattern, which the ServeMux sets on the request it is given;
// this middleware therefore passes r on unchanged. A request that panics is
// logged and counted with status 500 (withRecover, further out, writes that
// response).
func (a *api) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := a.clock.Now()
		rw := &responseWriter{ResponseWriter: w}
		defer a.logRequest(rw, r, start)
		next.ServeHTTP(rw, r)
		rw.done = true
	})
}

// logRequest writes the access-log line and records the request metrics;
// withAccessLog defers it so that a panicking request is covered too.
func (a *api) logRequest(rw *responseWriter, r *http.Request, start time.Time) {
	status := rw.status
	if status == 0 {
		// Nothing written: net/http sends 200 for a handler that returned,
		// and withRecover sends 500 for one that panicked.
		status = http.StatusOK
		if !rw.done {
			status = http.StatusInternalServerError
		}
	}
	route := r.Pattern
	if route == "" {
		route = unmatchedRoute
	}
	elapsed := a.clock.Now().Sub(start)
	method := methodLabel(r.Method)
	a.metrics.Requests.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
	a.metrics.Duration.WithLabelValues(method, route).Observe(elapsed.Seconds())
	a.logger.InfoContext(r.Context(), "http request",
		slog.String("method", r.Method),
		slog.String("route", route),
		slog.Int("status", status),
		slog.Int64("duration_ms", elapsed.Milliseconds()),
		slog.Int64("bytes", rw.bytes),
		slog.String("request_id", requestIDFrom(r.Context())),
	)
}

// methodLabel returns m if it is a standard HTTP method, else otherMethod.
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	default:
		return otherMethod
	}
}

// withBodyLimits applies NFR-8 to a request that matched a route: POST and
// PATCH must declare Content-Type application/json (parameters such as
// charset allowed), else 415 unsupported_media_type; every body is capped at
// 64 KiB, and decode answers 413 payload_too_large when the cap is hit.
func (a *api) withBodyLimits(w http.ResponseWriter, r *http.Request) bool {
	if (r.Method == http.MethodPost || r.Method == http.MethodPatch) && !isJSONContentType(r.Header.Get("Content-Type")) {
		a.writeProblem(w, r, newProblem(http.StatusUnsupportedMediaType, CodeUnsupportedMediaType,
			"Content-Type must be application/json."))
		return false
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	}
	return true
}

// isJSONContentType reports whether ct is application/json, with any
// parameters.
func isJSONContentType(ct string) bool {
	mediaType, _, err := mime.ParseMediaType(ct)
	return err == nil && mediaType == "application/json"
}

// responseWriter records the status and body size written through it.
type responseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
	// done is set once the wrapped handler returned without panicking.
	done bool
}

func (w *responseWriter) wroteHeader() bool { return w.status != 0 }

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
