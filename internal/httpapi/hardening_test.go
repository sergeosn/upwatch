package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sergeosn/upwatch/internal/domain"
)

// serveWithType sends body with the given Content-Type header ("" = none).
func serveWithType(h http.Handler, method, target, contentType, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// hardeningHandlers returns, per method, a handler whose repository accepts
// the request and the path to send it to.
func hardeningHandlers() map[string]struct {
	h    http.Handler
	path string
	ok   int
} {
	create := &fakeSites{create: func(ns domain.NewSite) (domain.Site, error) { return storedSite(1, ns), nil }}
	return map[string]struct {
		h    http.Handler
		path string
		ok   int
	}{
		http.MethodPost:  {h: newSitesHandler(create, &bytes.Buffer{}), path: "/api/v1/sites", ok: http.StatusCreated},
		http.MethodPatch: {h: newPatchHandler(patchRepo(patchExisting()), testLimits, &bytes.Buffer{}), path: patchPath, ok: http.StatusOK},
	}
}

// NFR-8: POST and PATCH need Content-Type application/json; charset allowed.
func TestContentTypeEnforced(t *testing.T) {
	t.Parallel()
	const body = `{"url":"https://example.com"}`
	const patchBody = `{"name":"renamed"}`
	tests := []struct {
		name        string
		contentType string
		want        int // 0 = the handler's success status
	}{
		{name: "missing", contentType: "", want: http.StatusUnsupportedMediaType},
		{name: "text/plain", contentType: "text/plain", want: http.StatusUnsupportedMediaType},
		{name: "form", contentType: "application/x-www-form-urlencoded", want: http.StatusUnsupportedMediaType},
		{name: "json suffix type", contentType: "application/problem+json", want: http.StatusUnsupportedMediaType},
		{name: "malformed", contentType: "application/json; charset", want: http.StatusUnsupportedMediaType},
		{name: "json", contentType: "application/json"},
		{name: "json with charset", contentType: "application/json; charset=utf-8"},
		{name: "json mixed case", contentType: "Application/JSON; Charset=UTF-8"},
	}
	for method, hc := range hardeningHandlers() {
		for _, tt := range tests {
			t.Run(method+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				b := body
				if method == http.MethodPatch {
					b = patchBody
				}
				rec := serveWithType(hc.h, method, hc.path, tt.contentType, b)
				if tt.want == 0 {
					if rec.Code != hc.ok {
						t.Errorf("status = %d, want %d (body %s)", rec.Code, hc.ok, rec.Body.String())
					}
					return
				}
				m := assertProblem(t, rec, tt.want, CodeUnsupportedMediaType)
				if m["request_id"] == nil {
					t.Errorf("request_id is null")
				}
			})
		}
	}
}

// The content-type check does not apply to GET/DELETE, nor to unknown
// routes, which stay 404/405.
func TestContentTypeOnlyForMatchedPostPatch(t *testing.T) {
	t.Parallel()
	repo := &fakeSites{
		get: func(id int64) (domain.Site, error) { return storedSite(id, domain.NewSite{Name: "x"}), nil },
		del: func(int64) error { return nil },
	}
	h := newSitesHandler(repo, &bytes.Buffer{})
	if rec := serveWithType(h, http.MethodGet, "/api/v1/sites/3", "text/plain", ""); rec.Code != http.StatusOK {
		t.Errorf("GET = %d, want 200", rec.Code)
	}
	if rec := serveWithType(h, http.MethodDelete, "/api/v1/sites/3", "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE = %d, want 204", rec.Code)
	}
	assertProblem(t, serveWithType(h, http.MethodPost, "/api/v1/nope", "text/plain", "x"),
		http.StatusNotFound, CodeRouteNotFound)
	assertProblem(t, serveWithType(h, http.MethodPost, "/api/v1/sites/3", "text/plain", "x"),
		http.StatusMethodNotAllowed, CodeMethodNotAllowed)
}

// padJSON returns body followed by whitespace so the total is n bytes.
func padJSON(body string, n int) string {
	return body + strings.Repeat(" ", n-len(body))
}

// NFR-8: bodies up to 64 KiB are accepted; 64 KiB + 1 is 413.
func TestBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 64 << 10
	longName := `{"name":"` + strings.Repeat("a", limit) + `"}`
	for method, hc := range hardeningHandlers() {
		body := `{"url":"https://example.com"}`
		if method == http.MethodPatch {
			body = `{"name":"renamed"}`
		}
		t.Run(method+"/exactly 64 KiB", func(t *testing.T) {
			t.Parallel()
			rec := serveWithType(hc.h, method, hc.path, "application/json", padJSON(body, limit))
			if rec.Code != hc.ok {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, hc.ok, rec.Body.String())
			}
		})
		t.Run(method+"/64 KiB + 1 trailing whitespace", func(t *testing.T) {
			t.Parallel()
			rec := serveWithType(hc.h, method, hc.path, "application/json", padJSON(body, limit+1))
			m := assertProblem(t, rec, http.StatusRequestEntityTooLarge, CodePayloadTooLarge)
			if m["detail"] != "Request body must not exceed 65536 bytes." {
				t.Errorf("detail = %v", m["detail"])
			}
		})
		t.Run(method+"/oversized value", func(t *testing.T) {
			t.Parallel()
			rec := serveWithType(hc.h, method, hc.path, "application/json", longName)
			assertProblem(t, rec, http.StatusRequestEntityTooLarge, CodePayloadTooLarge)
		})
	}
}

// Malformed JSON inside the limit is still 400 invalid_json.
func TestBodyLimitKeepsInvalidJSON(t *testing.T) {
	t.Parallel()
	hc := hardeningHandlers()[http.MethodPost]
	rec := serveWithType(hc.h, http.MethodPost, hc.path, "application/json", `{"url":`)
	assertProblem(t, rec, http.StatusBadRequest, CodeInvalidJSON)
}
