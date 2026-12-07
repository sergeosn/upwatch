//go:build e2e

package e2e

import (
	"net/http"
	"testing"

	"github.com/sergeosn/upwatch/internal/config"
)

// problemBody is the subset of an RFC 9457 problem (SPEC §7.2) E2E-7 reads.
type problemBody struct {
	Code   string `json:"code"`
	Errors []struct {
		Field   string `json:"field"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

// E2E-7 (FR-3 AC1): with SSRF_ALLOW_PRIVATE=false, registering a target on
// 127.0.0.1 is rejected with 422, field url, code address_blocked, and no
// site is stored.
func TestE2E7SSRFRegistrationBlocked(t *testing.T) {
	tg := newTarget(t)
	svc := startApp(t, func(c *config.Config) { c.SSRFAllowPrivate = false })

	code, b := svc.api.do(http.MethodPost, "/api/v1/sites", map[string]any{"url": tg.URL()})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /api/v1/sites %s = %d, want 422: %s", tg.URL(), code, b)
	}
	var p problemBody
	svc.api.decodeJSON(b, &p)
	if p.Code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", p.Code)
	}
	if len(p.Errors) != 1 || p.Errors[0].Field != "url" || p.Errors[0].Code != "address_blocked" {
		t.Fatalf("errors = %+v, want exactly url:address_blocked", p.Errors)
	}

	code, b = svc.api.do(http.MethodGet, "/api/v1/sites", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/sites = %d, want 200: %s", code, b)
	}
	var list struct {
		Items []site `json:"items"`
	}
	svc.api.decodeJSON(b, &list)
	if len(list.Items) != 0 {
		t.Errorf("sites stored after a rejected registration: %+v", list.Items)
	}
}
