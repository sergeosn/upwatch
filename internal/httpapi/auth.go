package httpapi

import (
	"crypto/subtle"
	"net/http"
	"path"
	"strings"
)

// apiPrefix is the path prefix that bearer authentication protects (FR-29).
const apiPrefix = "/api/v1"

// bearerScheme is the Authorization scheme of FR-29 (RFC 6750).
const bearerScheme = "Bearer"

// withAuth requires "Authorization: Bearer <token>" on every /api/v1 request
// when token is non-empty (FR-29 AC1). A missing or wrong token gets
// 401 unauthorized with "WWW-Authenticate: Bearer". Other paths (/healthz,
// /readyz, /metrics) pass through unchecked (FR-27 AC3). An empty token
// disables the check.
//
// It runs before route matching and the body checks, so an unauthenticated
// client learns nothing about which API routes exist. The token is never
// written to the response or the logs.
func (a *api) withAuth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		got, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", bearerScheme)
			a.writeProblem(w, r, newProblem(http.StatusUnauthorized, CodeUnauthorized,
				"A valid bearer token is required."))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isAPIPath reports whether p is under /api/v1. The path is cleaned first, so
// spellings such as "//api/v1/sites" or "/x/../api/v1/sites" (which the mux
// redirects to the clean path) are treated as API paths too.
func isAPIPath(p string) bool {
	clean := path.Clean("/" + p)
	return clean == apiPrefix || strings.HasPrefix(clean, apiPrefix+"/")
}

// bearerToken extracts the credentials of a Bearer Authorization header. The
// scheme is matched case-insensitively (RFC 9110 §11.1).
func bearerToken(header string) (string, bool) {
	scheme, cred, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, bearerScheme) {
		return "", false
	}
	cred = strings.TrimSpace(cred)
	return cred, cred != ""
}
