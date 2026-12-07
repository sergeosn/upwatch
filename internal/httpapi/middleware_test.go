package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
)

// syncBuffer is a bytes.Buffer safe for concurrent log writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines decodes every JSON log line written so far.
func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// linesWithMsg returns the decoded log lines whose msg is msg.
func (b *syncBuffer) linesWithMsg(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range b.lines(t) {
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// middlewareAPI returns an api logging JSON to logs, with a fake clock.
func middlewareAPI(logs *syncBuffer, clk clock.Clock) *api {
	return &api{
		logger:  slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		clock:   clk,
		metrics: Metrics{}.withDefaults(),
	}
}

// middlewareRouter is a routed handler wrapped in the full chain: GET /ok
// writes 200 "hello", GET /panic panics, GET /half panics after writing,
// GET /abort panics with http.ErrAbortHandler, GET /empty writes nothing.
func middlewareRouter(a *api) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ok/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("hello"))
	})
	mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("GET /half", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		panic("late boom")
	})
	mux.HandleFunc("GET /abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("GET /empty", func(http.ResponseWriter, *http.Request) {})
	return a.withMiddleware(a.withJSONFallback(mux))
}

var generatedID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// FR-34 AC2: valid IDs are reused, anything else is replaced by 32 hex chars.
func TestRequestIDReuseAndReplace(t *testing.T) {
	t.Parallel()
	h := middlewareRouter(middlewareAPI(&syncBuffer{}, clock.NewFake(testNow)))
	tests := []struct {
		name   string
		in     string
		reused bool
	}{
		{name: "simple", in: "abc-DEF_123", reused: true},
		{name: "one char", in: "x", reused: true},
		{name: "64 chars", in: strings.Repeat("a", 64), reused: true},
		{name: "absent", in: ""},
		{name: "65 chars", in: strings.Repeat("a", 65)},
		{name: "space", in: "abc def"},
		{name: "dot", in: "abc.def"},
		{name: "unicode", in: "abcé"},
		{name: "newline injection", in: "abc\nSet-Cookie: x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ok/1", nil)
			if tt.in != "" {
				req.Header.Set(requestIDHeader, tt.in)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			got := rec.Header().Get(requestIDHeader)
			if tt.reused {
				if got != tt.in {
					t.Errorf("X-Request-ID = %q, want reused %q", got, tt.in)
				}
				return
			}
			if !generatedID.MatchString(got) {
				t.Errorf("X-Request-ID = %q, want 32 hex chars", got)
			}
		})
	}
}

func TestRequestIDsAreUnique(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 100 {
		id := newRequestID()
		if !generatedID.MatchString(id) || seen[id] {
			t.Fatalf("newRequestID = %q (duplicate %v)", id, seen[id])
		}
		seen[id] = true
	}
}

// FR-34 AC2: the header is on every response, and every problem body carries it.
func TestRequestIDOnEveryResponse(t *testing.T) {
	t.Parallel()
	h := middlewareRouter(middlewareAPI(&syncBuffer{}, clock.NewFake(testNow)))
	tests := []struct {
		name   string
		method string
		target string
		status int
		code   string // "" = not a problem
	}{
		{name: "success", method: http.MethodGet, target: "/ok/1", status: http.StatusCreated},
		{name: "404", method: http.MethodGet, target: "/nope", status: http.StatusNotFound, code: CodeRouteNotFound},
		{name: "405", method: http.MethodDelete, target: "/ok/1", status: http.StatusMethodNotAllowed, code: CodeMethodNotAllowed},
		{name: "500", method: http.MethodGet, target: "/panic", status: http.StatusInternalServerError, code: CodeInternalError},
	}
	for _, tt := range tests {
		for _, in := range []string{"client-id-1", ""} {
			req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil)
			if in != "" {
				req.Header.Set(requestIDHeader, in)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			id := rec.Header().Get(requestIDHeader)
			if id == "" || (in != "" && id != in) {
				t.Errorf("%s (in %q): X-Request-ID = %q", tt.name, in, id)
			}
			if tt.code == "" {
				if rec.Code != tt.status {
					t.Errorf("%s: status = %d, want %d", tt.name, rec.Code, tt.status)
				}
				continue
			}
			m := assertProblem(t, rec, tt.status, tt.code)
			if m["request_id"] != id {
				t.Errorf("%s: request_id = %v, want %q", tt.name, m["request_id"], id)
			}
		}
	}
}

// FR-34 AC2 through New: problems from real handlers carry the ID.
func TestRequestIDInHandlerProblems(t *testing.T) {
	t.Parallel()
	h := newSitesHandler(&fakeSites{}, &bytes.Buffer{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sites/abc", nil)
	req.Header.Set(requestIDHeader, "trace-42")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	m := assertProblem(t, rec, http.StatusBadRequest, CodeInvalidPathParam)
	if m["request_id"] != "trace-42" {
		t.Errorf("request_id = %v, want trace-42", m["request_id"])
	}
}

// FR-34 AC3: a panic becomes a 500 problem, is logged at ERROR with a stack,
// and the handler keeps serving.
func TestRecoverPanic(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	h := middlewareRouter(middlewareAPI(logs, clock.NewFake(testNow)))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic", nil)
	req.Header.Set(requestIDHeader, "panic-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	m := assertProblem(t, rec, http.StatusInternalServerError, CodeInternalError)
	if m["detail"] != internalErrorDetail {
		t.Errorf("detail = %v, want %q", m["detail"], internalErrorDetail)
	}
	if strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("panic value leaked into the response: %s", rec.Body.String())
	}

	errs := logs.linesWithMsg(t, "panic in HTTP handler")
	if len(errs) != 1 {
		t.Fatalf("got %d panic log lines, want 1: %v", len(errs), logs.lines(t))
	}
	e := errs[0]
	if e["level"] != "ERROR" || e["panic"] != "boom" || e["request_id"] != "panic-1" {
		t.Errorf("panic line = %v", e)
	}
	if stack, _ := e["stack"].(string); !strings.Contains(stack, "goroutine") || !strings.Contains(stack, "middleware_test.go") {
		t.Errorf("stack does not reach the panicking handler: %q", stack)
	}

	// The next request is served normally.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ok/1", nil))
	if rec.Code != http.StatusCreated || rec.Body.String() != "hello" {
		t.Errorf("next request = %d %q", rec.Code, rec.Body.String())
	}
}

// After a panic on a real server the process keeps serving.
func TestRecoverPanicOverNetwork(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(middlewareRouter(middlewareAPI(&syncBuffer{}, clock.Real())))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		path   string
		status int
	}{{"/panic", http.StatusInternalServerError}, {"/ok/1", http.StatusCreated}, {"/panic", http.StatusInternalServerError}} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("GET %s = %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
	}
}

// A panic after the response started cannot become a 500: the response is
// aborted with http.ErrAbortHandler; ErrAbortHandler itself passes through.
func TestRecoverAbortsStartedResponse(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/half", "/abort"} {
		logs := &syncBuffer{}
		h := middlewareRouter(middlewareAPI(logs, clock.NewFake(testNow)))
		func() {
			defer func() {
				p := recover()
				if err, ok := p.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
					t.Errorf("%s: recovered %v, want http.ErrAbortHandler", path, p)
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		}()
		wantLogged := 0
		if path == "/half" {
			wantLogged = 1
		}
		if n := len(logs.linesWithMsg(t, "panic in HTTP handler")); n != wantLogged {
			t.Errorf("%s: %d panic log lines, want %d", path, n, wantLogged)
		}
	}
}

// fakeTicker advances its clock on every Now call, so a request "takes" step.
type fakeTicker struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *fakeTicker) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now
	c.now = c.now.Add(c.step)
	return t
}

// FR-34 AC1: one INFO "http request" line per request with every field.
func TestAccessLog(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		target string
		route  string
		status float64
		bytes  float64 // < 0: only check > 0
	}{
		{name: "matched", method: http.MethodGet, target: "/ok/7", route: "GET /ok/{id}", status: 201, bytes: 5},
		{name: "nothing written", method: http.MethodGet, target: "/empty", route: "GET /empty", status: 200, bytes: 0},
		{name: "404", method: http.MethodGet, target: "/missing", route: unmatchedRoute, status: 404, bytes: -1},
		{name: "405", method: http.MethodPost, target: "/ok/7", route: unmatchedRoute, status: 405, bytes: -1},
		{name: "panic", method: http.MethodGet, target: "/panic", route: "GET /panic", status: 500, bytes: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logs := &syncBuffer{}
			clk := &fakeTicker{now: testNow, step: 42 * time.Millisecond}
			h := middlewareRouter(middlewareAPI(logs, clk))
			req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil)
			req.Header.Set(requestIDHeader, "log-"+strings.ReplaceAll(tt.name, " ", "-"))
			h.ServeHTTP(httptest.NewRecorder(), req)

			lines := logs.linesWithMsg(t, "http request")
			if len(lines) != 1 {
				t.Fatalf("got %d access lines, want 1: %v", len(lines), logs.lines(t))
			}
			l := lines[0]
			want := map[string]any{
				"level": "INFO", "method": tt.method, "route": tt.route, "status": tt.status,
				"duration_ms": float64(42), "request_id": req.Header.Get(requestIDHeader),
			}
			for k, v := range want {
				if l[k] != v {
					t.Errorf("%s = %v (%T), want %v", k, l[k], l[k], v)
				}
			}
			b, ok := l["bytes"].(float64)
			switch {
			case !ok:
				t.Errorf("bytes missing: %v", l)
			case tt.bytes < 0 && b <= 0:
				t.Errorf("bytes = %v, want > 0", b)
			case tt.bytes >= 0 && b != tt.bytes:
				t.Errorf("bytes = %v, want %v", b, tt.bytes)
			}
		})
	}
}

// The access log route is the ServeMux pattern of the real API.
func TestAccessLogRouteFromNew(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	h := New(Deps{
		Sites:  &fakeSites{},
		Clock:  clock.NewFake(testNow),
		Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		Limits: testLimits,
	})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sites/9", nil))
	lines := logs.linesWithMsg(t, "http request")
	if len(lines) != 1 || lines[0]["route"] != "GET /api/v1/sites/{id}" {
		t.Errorf("access lines = %v", lines)
	}
}

func TestResponseWriterUnwrap(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	rw := &responseWriter{ResponseWriter: rec}
	if rw.Unwrap() != rec {
		t.Errorf("Unwrap did not return the wrapped writer")
	}
	if err := http.NewResponseController(rw).Flush(); err != nil {
		t.Errorf("Flush through Unwrap: %v", err)
	}
	rw.WriteHeader(http.StatusAccepted)
	rw.WriteHeader(http.StatusTeapot)
	if rw.status != http.StatusAccepted {
		t.Errorf("status = %d, want first status 202", rw.status)
	}
}
