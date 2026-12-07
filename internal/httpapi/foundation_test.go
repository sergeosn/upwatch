package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// newTestAPI returns an api whose logs go to buf.
func newTestAPI(buf *bytes.Buffer) *api {
	return &api{logger: slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
}

// decodeProblem checks the problem content type and decodes the body into a
// generic map, so the exact JSON shape (null vs absent) can be asserted.
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeProblem {
		t.Fatalf("Content-Type = %q, want %q", ct, contentTypeProblem)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("problem body %q is not JSON: %v", rec.Body.String(), err)
	}
	return m
}

// assertProblem checks status, code, type, title, and that request_id equals
// the X-Request-ID response header (null when the request bypassed the
// middleware chain and no header was set).
func assertProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Errorf("status = %d, want %d (body %s)", rec.Code, status, rec.Body.String())
	}
	m := decodeProblem(t, rec)
	if m["code"] != code || m["type"] != problemTypePrefix+code {
		t.Errorf("code/type = %v/%v, want %s", m["code"], m["type"], code)
	}
	if m["status"] != float64(status) {
		t.Errorf("body status = %v, want %d", m["status"], status)
	}
	if title, _ := m["title"].(string); title == "" {
		t.Errorf("title is empty")
	}
	if id := rec.Header().Get(requestIDHeader); id != "" {
		if m["request_id"] != id {
			t.Errorf("request_id = %v, want %q (the X-Request-ID header)", m["request_id"], id)
		}
	} else if v, ok := m["request_id"]; !ok || v != nil {
		t.Errorf("request_id = %v (present %v), want null", v, ok)
	}
	return m
}

// SPEC §7.2: problem shape; errors only for validation_failed, sorted by field.
func TestProblemShape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		problem    Problem
		wantStatus int
		wantCode   string
		wantDetail string
		wantErrors []FieldError // nil = key absent
	}{
		{
			name:       "plain problem",
			problem:    newProblem(http.StatusNotFound, CodeSiteNotFound, "Site 7 does not exist."),
			wantStatus: http.StatusNotFound, wantCode: CodeSiteNotFound, wantDetail: "Site 7 does not exist.",
		},
		{
			name:       "500 never leaks the given detail",
			problem:    newProblem(http.StatusInternalServerError, CodeInternalError, "pq: password=secret"),
			wantStatus: http.StatusInternalServerError, wantCode: CodeInternalError, wantDetail: "Internal server error.",
		},
		{
			name:       "internal problem",
			problem:    internalProblem(),
			wantStatus: http.StatusInternalServerError, wantCode: CodeInternalError, wantDetail: "Internal server error.",
		},
		{
			name: "validation errors sorted by field, stable within a field",
			problem: validationProblem([]FieldError{
				{Field: "url", Code: "address_blocked", Message: "blocked"},
				{Field: "interval_seconds", Code: "out_of_range", Message: "must be between 30 and 3600"},
				{Field: "name", Code: "empty", Message: "first"},
				{Field: "name", Code: "too_long", Message: "second"},
			}),
			wantStatus: http.StatusUnprocessableEntity, wantCode: CodeValidationFailed,
			wantDetail: "Request body has 4 invalid fields.",
			wantErrors: []FieldError{
				{Field: "interval_seconds", Code: "out_of_range", Message: "must be between 30 and 3600"},
				{Field: "name", Code: "empty", Message: "first"},
				{Field: "name", Code: "too_long", Message: "second"},
				{Field: "url", Code: "address_blocked", Message: "blocked"},
			},
		},
		{
			name:       "one validation error",
			problem:    validationProblem([]FieldError{{Field: "url", Code: "required", Message: "is required"}}),
			wantStatus: http.StatusUnprocessableEntity, wantCode: CodeValidationFailed,
			wantDetail: "Request body has 1 invalid field.",
			wantErrors: []FieldError{{Field: "url", Code: "required", Message: "is required"}},
		},
		{
			name:       "unknown code falls back to the status text title",
			problem:    newProblem(http.StatusTeapot, "teapot", "short and stout"),
			wantStatus: http.StatusTeapot, wantCode: "teapot", wantDetail: "short and stout",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			rec := httptest.NewRecorder()
			newTestAPI(&logs).writeProblem(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), tt.problem)

			m := assertProblem(t, rec, tt.wantStatus, tt.wantCode)
			if m["detail"] != tt.wantDetail {
				t.Errorf("detail = %q, want %q", m["detail"], tt.wantDetail)
			}
			wantKeys := []string{"code", "detail", "request_id", "status", "title", "type"}
			if tt.wantErrors != nil {
				wantKeys = append(wantKeys, "errors")
			}
			gotKeys := make([]string, 0, len(m))
			for k := range m {
				gotKeys = append(gotKeys, k)
			}
			slices.Sort(gotKeys)
			slices.Sort(wantKeys)
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("keys = %v, want %v", gotKeys, wantKeys)
			}
			if tt.wantErrors != nil {
				var p Problem
				if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(p.Errors, tt.wantErrors) {
					t.Errorf("errors = %+v, want %+v", p.Errors, tt.wantErrors)
				}
			}
		})
	}
}

// validationProblem must not reorder the caller's slice.
func TestValidationProblemDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	in := []FieldError{{Field: "url"}, {Field: "name"}}
	_ = validationProblem(in)
	if in[0].Field != "url" {
		t.Errorf("input reordered: %+v", in)
	}
}

func TestWriteJSON(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := newTestAPI(&logs)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)

	rec := httptest.NewRecorder()
	a.writeJSON(rec, req, http.StatusCreated, map[string]any{"id": 1, "last_check": nil})
	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if got, want := rec.Body.String(), `{"id":1,"last_check":null}`+"\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}

	// A value that cannot be encoded becomes a clean 500 problem.
	rec = httptest.NewRecorder()
	a.writeJSON(rec, req, http.StatusOK, math.NaN())
	assertProblem(t, rec, http.StatusInternalServerError, CodeInternalError)
	if !strings.Contains(logs.String(), "encoding JSON response failed") {
		t.Errorf("encode failure not logged: %s", logs.String())
	}
}

// A client that went away: the write error is logged at DEBUG only.
func TestWriteBodyLogsWriteFailure(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	newTestAPI(&logs).writeJSON(failingWriter{httptest.NewRecorder()},
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), http.StatusOK, 1)
	if !strings.Contains(logs.String(), "level=DEBUG msg=\"writing response failed\"") {
		t.Errorf("write failure not logged at DEBUG: %s", logs.String())
	}
}

type failingWriter struct{ *httptest.ResponseRecorder }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

type decodeTarget struct {
	Name     string `json:"name"`
	Interval int    `json:"interval_seconds"`
	Enabled  *bool  `json:"enabled"`
}

// NFR-8: malformed JSON, unknown fields, trailing data and wrong types → invalid_json.
func TestDecodeJSONRejectsInvalidBodies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       string
		wantDetail string
	}{
		{"empty body", ``, "Request body is empty."},
		{"whitespace only", "  \n", "Request body is empty."},
		{"malformed", `{"name": "a",}`, "Request body is not valid JSON at byte 14."},
		{"truncated", `{"name": "a"`, "Request body is not valid JSON: unexpected end of input."},
		{"unknown field", `{"name": "a", "colour": "red"}`, `Request body contains unknown field "colour".`},
		{"trailing value", `{"name": "a"} {"name": "b"}`, "Request body must contain a single JSON value."},
		{"trailing garbage", `{"name": "a"} x`, "Request body must contain a single JSON value."},
		{"string for int", `{"interval_seconds": "60"}`, `Field "interval_seconds" must not be a JSON string.`},
		{"number for string", `{"name": 5}`, `Field "name" must not be a JSON number.`},
		{"string for bool", `{"enabled": "yes"}`, `Field "enabled" must not be a JSON string.`},
		{"float for int", `{"interval_seconds": 1.5}`, `Field "interval_seconds" must not be a JSON number 1.5.`},
		{"array instead of object", `[1, 2]`, "Request body must be a JSON object, not array."},
		{"string instead of object", `"hi"`, "Request body must be a JSON object, not string."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			a := newTestAPI(&logs)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()

			var dst decodeTarget
			if a.decode(rec, req, &dst) {
				t.Fatalf("decode(%q) = true, want false", tt.body)
			}
			m := assertProblem(t, rec, http.StatusBadRequest, CodeInvalidJSON)
			if m["detail"] != tt.wantDetail {
				t.Errorf("detail = %q, want %q", m["detail"], tt.wantDetail)
			}
			if _, ok := m["errors"]; ok {
				t.Errorf("invalid_json problem has errors key")
			}
		})
	}
}

func TestDecodeJSONAcceptsOneValue(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := newTestAPI(&logs)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/",
		strings.NewReader("  {\"name\": \"a\", \"interval_seconds\": 60, \"enabled\": false}\n\t "))
	rec := httptest.NewRecorder()

	var dst decodeTarget
	if !a.decode(rec, req, &dst) {
		t.Fatalf("decode = false, body %s", rec.Body.String())
	}
	if dst.Name != "a" || dst.Interval != 60 || dst.Enabled == nil || *dst.Enabled {
		t.Errorf("decoded %+v", dst)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("response written on success: %s", rec.Body.String())
	}
}

// A body read error that is not a JSON problem is a 500, logged at ERROR.
func TestDecodeReadErrorIsInternal(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := newTestAPI(&logs)
	readErr := errors.New("connection reset")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", io.NopCloser(iotest.ErrReader(readErr)))
	rec := httptest.NewRecorder()

	if a.decode(rec, req, &decodeTarget{}) {
		t.Fatal("decode = true, want false")
	}
	m := assertProblem(t, rec, http.StatusInternalServerError, CodeInternalError)
	if m["detail"] != "Internal server error." {
		t.Errorf("detail = %q", m["detail"])
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "connection reset") {
		t.Errorf("read error not logged at ERROR: %s", logs.String())
	}

	if err := decodeJSON(iotest.ErrReader(readErr), &decodeTarget{}); !errors.Is(err, readErr) {
		t.Errorf("decodeJSON error = %v, want wrapping %v", err, readErr)
	}
	var je *jsonError
	if err := decodeJSON(strings.NewReader("{"), &decodeTarget{}); !errors.As(err, &je) ||
		!errors.Is(err, io.ErrUnexpectedEOF) || !strings.HasPrefix(err.Error(), "invalid JSON body: ") {
		t.Errorf("decodeJSON(\"{\") = %v, want *jsonError wrapping io.ErrUnexpectedEOF", err)
	}
}

// testRouter is New's handler with one known route, GET /api/v1/things.
func testRouter() http.Handler {
	a := &api{logger: slog.New(slog.DiscardHandler)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/things", func(w http.ResponseWriter, r *http.Request) {
		a.writeJSON(w, r, http.StatusOK, map[string]string{"ok": "yes"})
	})
	mux.HandleFunc("DELETE /api/v1/things", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return a.withJSONFallback(mux)
}

func TestRouterUnknownPathIsRouteNotFound(t *testing.T) {
	t.Parallel()
	for _, h := range []http.Handler{New(Deps{}), testRouter()} {
		for _, target := range []string{"/", "/nope", "/api/v1/things/extra", "/api/v2/things"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
			m := assertProblem(t, rec, http.StatusNotFound, CodeRouteNotFound)
			if m["detail"] != "No route matches "+target+"." {
				t.Errorf("%s: detail = %q", target, m["detail"])
			}
			if a := rec.Header().Get("Allow"); a != "" {
				t.Errorf("%s: Allow = %q on 404", target, a)
			}
		}
	}
}

func TestRouterWrongMethodIsMethodNotAllowed(t *testing.T) {
	t.Parallel()
	h := testRouter()
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodPut} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "/api/v1/things", nil))
		m := assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
		if want := "Method " + method + " is not allowed for /api/v1/things."; m["detail"] != want {
			t.Errorf("detail = %q, want %q", m["detail"], want)
		}
		if got, want := rec.Header().Get("Allow"), "DELETE, GET, HEAD"; got != want {
			t.Errorf("%s: Allow = %q, want %q", method, got, want)
		}
	}
}

func TestRouterServesMatchedRoutes(t *testing.T) {
	t.Parallel()
	h := testRouter()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/things", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":"yes"}`+"\n" {
		t.Errorf("GET = %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/things", nil))
	if rec.Code != http.StatusNoContent {
		t.Errorf("DELETE = %d", rec.Code)
	}
}

func TestStatusRecorderKeepsFirstStatus(t *testing.T) {
	t.Parallel()
	rec := &statusRecorder{header: http.Header{}}
	if n, err := rec.Write([]byte("abc")); n != 3 || err != nil {
		t.Errorf("Write = %d, %v", n, err)
	}
	rec.WriteHeader(http.StatusNotFound)
	if rec.status != http.StatusOK {
		t.Errorf("status = %d, want 200 (first write wins)", rec.status)
	}
}
