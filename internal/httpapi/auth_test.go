package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sergeosn/upwatch/internal/clock"
)

// testToken is a 32-character API token. It is built at run time so no
// literal looks like a credential (gosec G101).
var testToken = strings.Repeat("t0k3n-", 5) + "ab"

// authRouter is the full middleware chain with bearer auth, GET
// /api/v1/things (200 "ok") and POST /api/v1/things (201), logging JSON to
// logs.
func authRouter(logs *syncBuffer, token string) http.Handler {
	a := middlewareAPI(logs, clock.NewFake(testNow))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/things", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("POST /api/v1/things", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	return a.withMiddleware(a.withAuth(token, a.withJSONFallback(mux)))
}

func authRequest(t *testing.T, h http.Handler, method, target, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// FR-29 AC1: a missing or wrong token gets 401 unauthorized with
// WWW-Authenticate: Bearer; the right token passes.
func TestAuthBearerToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		method        string
		target        string
		authorization string
		wantStatus    int
	}{
		{"missing", http.MethodGet, "/api/v1/things", "", http.StatusUnauthorized},
		{"wrong token", http.MethodGet, "/api/v1/things", "Bearer " + strings.Repeat("x", len(testToken)), http.StatusUnauthorized},
		{"token prefix", http.MethodGet, "/api/v1/things", "Bearer " + testToken[:31], http.StatusUnauthorized},
		{"token with suffix", http.MethodGet, "/api/v1/things", "Bearer " + testToken + "x", http.StatusUnauthorized},
		{"wrong scheme", http.MethodGet, "/api/v1/things", "Basic " + testToken, http.StatusUnauthorized},
		{"bare token", http.MethodGet, "/api/v1/things", testToken, http.StatusUnauthorized},
		{"empty credentials", http.MethodGet, "/api/v1/things", "Bearer ", http.StatusUnauthorized},
		{"right token", http.MethodGet, "/api/v1/things", "Bearer " + testToken, http.StatusOK},
		{"scheme case-insensitive", http.MethodGet, "/api/v1/things", "bearer " + testToken, http.StatusOK},
		// Auth runs before routing and body checks: an unauthenticated client
		// learns nothing about routes, and gets 401 rather than 415.
		{"unknown API route", http.MethodGet, "/api/v1/nope", "", http.StatusUnauthorized},
		{"API root", http.MethodGet, "/api/v1", "", http.StatusUnauthorized},
		{"POST without content type", http.MethodPost, "/api/v1/things", "", http.StatusUnauthorized},
		{"unclean API path", http.MethodGet, "/x/../api/v1/things", "", http.StatusUnauthorized},
		{"unknown API route authorized", http.MethodGet, "/api/v1/nope", "Bearer " + testToken, http.StatusNotFound},
		{"POST authorized checks content type", http.MethodPost, "/api/v1/things", "Bearer " + testToken, http.StatusUnsupportedMediaType},
		// Outside /api/v1 no token is needed.
		{"other prefix", http.MethodGet, "/api/v1x", "", http.StatusNotFound},
		{"other version", http.MethodGet, "/api/v2/things", "", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logs := &syncBuffer{}
			rec := authRequest(t, authRouter(logs, testToken), tt.method, tt.target, tt.authorization)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantStatus == http.StatusUnauthorized {
				m := assertProblem(t, rec, http.StatusUnauthorized, CodeUnauthorized)
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
				if m["detail"] == "" {
					t.Errorf("detail is empty")
				}
			} else if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("WWW-Authenticate = %q on a %d response, want none", got, rec.Code)
			}
			// NFR-9: the token is never echoed in a response or a log line.
			assertNoToken(t, rec.Body.String(), logs)
			if n := len(logs.linesWithMsg(t, "http request")); n != 1 {
				t.Errorf("access log lines = %d, want 1", n)
			}
		})
	}
}

// FR-29: an empty token disables authentication.
func TestAuthDisabledWithEmptyToken(t *testing.T) {
	t.Parallel()
	rec := authRequest(t, authRouter(&syncBuffer{}, ""), http.MethodGet, "/api/v1/things", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

// FR-27 AC3 through New: /healthz, /readyz and /metrics need no token, while
// every /api/v1 path does.
func TestAuthLeavesHealthAndMetricsOpen(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "upwatch_up 1\n")
	})
	h := New(Deps{
		Logger:         slog.New(slog.NewJSONHandler(logs, nil)),
		APIToken:       testToken,
		Readiness:      &fakeReadiness{fn: pingOK},
		Ready:          func() bool { return true },
		MetricsHandler: metricsHandler,
	})

	for path, want := range map[string]int{
		"/healthz":      http.StatusOK,
		"/readyz":       http.StatusOK,
		"/metrics":      http.StatusOK,
		"/nope":         http.StatusNotFound,
		"/api/v1/sites": http.StatusUnauthorized,
	} {
		rec := authRequest(t, h, http.MethodGet, path, "")
		if rec.Code != want {
			t.Errorf("GET %s without token = %d, want %d", path, rec.Code, want)
		}
		assertNoToken(t, rec.Body.String(), logs)
	}

	// With the token, /api/v1 reaches the router (no site repository here,
	// so the route is not registered).
	rec := authRequest(t, h, http.MethodGet, "/api/v1/sites", "Bearer "+testToken)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /api/v1/sites with token = %d, want 404", rec.Code)
	}
	assertNoToken(t, rec.Body.String(), logs)
}

func TestIsAPIPath(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		"/api/v1":            true,
		"/api/v1/":           true,
		"/api/v1/sites":      true,
		"/api/v1/sites/1":    true,
		"//api/v1/sites":     true,
		"/a/../api/v1/sites": true,
		"api/v1/sites":       true,
		"/api/v1x":           false,
		"/api/v2/sites":      false,
		"/api":               false,
		"/healthz":           false,
		"/metrics":           false,
		"":                   false,
	} {
		if got := isAPIPath(p); got != want {
			t.Errorf("isAPIPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestBearerToken(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		header string
		want   string
		ok     bool
	}{
		{"Bearer abc", "abc", true},
		{"BEARER abc", "abc", true},
		{"Bearer  abc ", "abc", true},
		{"Bearer", "", false},
		{"Bearer ", "", false},
		{"Basic abc", "", false},
		{"", "", false},
		{"Bearerabc", "", false},
	} {
		got, ok := bearerToken(tt.header)
		if got != tt.want || ok != tt.ok {
			t.Errorf("bearerToken(%q) = %q, %v; want %q, %v", tt.header, got, ok, tt.want, tt.ok)
		}
	}
}

// assertNoToken fails if testToken appears in body or in the logs.
func assertNoToken(t *testing.T, body string, logs *syncBuffer) {
	t.Helper()
	if strings.Contains(body, testToken) {
		t.Errorf("response body contains the API token: %s", body)
	}
	logs.mu.Lock()
	out := logs.buf.String()
	logs.mu.Unlock()
	if strings.Contains(out, testToken) {
		t.Errorf("logs contain the API token:\n%s", out)
	}
}
