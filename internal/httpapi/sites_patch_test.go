package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

const patchPath = "/api/v1/sites/7"

// patchExisting is the stored site the PATCH tests update.
func patchExisting() domain.Site {
	return storedSite(7, domain.NewSite{
		Name: "Example", URL: "https://example.com/", IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
	})
}

// patchRepo returns a repository holding site; UpdateSite applies the update
// to it the way the store does for plain fields.
func patchRepo(site domain.Site) *fakeSites {
	return &fakeSites{
		get: func(id int64) (domain.Site, error) {
			if id != site.ID {
				return domain.Site{}, domain.ErrNotFound
			}
			return site, nil
		},
		update: func(_ int64, u domain.SiteUpdate) (domain.Site, error) {
			out := site
			if u.Name != nil {
				out.Name = *u.Name
			}
			if u.IntervalSeconds != nil {
				out.IntervalSeconds = *u.IntervalSeconds
			}
			if u.TimeoutSeconds != nil {
				out.TimeoutSeconds = *u.TimeoutSeconds
			}
			if u.Enabled != nil {
				out.Enabled = *u.Enabled
			}
			return out, nil
		},
	}
}

// newPatchHandler is the API over repo with the given limits.
func newPatchHandler(repo SiteRepository, lim Limits, logs *bytes.Buffer) http.Handler {
	return New(Deps{
		Sites:    repo,
		Clock:    clock.NewFake(testNow),
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
		Limits:   lim,
		Resolver: newFakeResolver(),
	})
}

// siteViewMap is the JSON object the API renders for site.
func siteViewMap(t *testing.T, site domain.Site) map[string]any {
	t.Helper()
	b, err := json.Marshal(newSiteView(&site))
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	return m
}

// problemFieldCodes returns "field:code" for each field error of a problem, in order.
func problemFieldCodes(t *testing.T, m map[string]any) []string {
	t.Helper()
	raw, _ := m["errors"].([]any)
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		fe, _ := e.(map[string]any)
		out = append(out, fmt.Sprintf("%v:%v", fe["field"], fe["code"]))
	}
	return out
}

// FR-6 AC3: {} → 200 with the site unchanged; the store gets an empty update.
func TestPatchSiteEmptyObject(t *testing.T) {
	t.Parallel()
	site := patchExisting()
	repo := patchRepo(site)

	rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, patchPath, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	assertMapEqual(t, decodeJSONBody(t, rec), siteViewMap(t, site))
	if len(repo.updateCalls) != 1 {
		t.Fatalf("UpdateSite calls = %d, want 1", len(repo.updateCalls))
	}
	if c := repo.updateCalls[0]; c.id != 7 || c.update != (domain.SiteUpdate{}) || !c.now.Equal(testNow) {
		t.Errorf("UpdateSite(%d, %+v, %v), want (7, {}, %v)", c.id, c.update, c.now, testNow)
	}
}

// FR-6 AC1, FR-7: present keys reach the store validated (name trimmed);
// absent keys stay nil; the response is the updated site.
func TestPatchSiteUpdatesFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want domain.SiteUpdate
	}{
		{
			name: "all keys",
			body: `{"name":"  Renamed  ","interval_seconds":120,"timeout_seconds":20,"enabled":false}`,
			want: domain.SiteUpdate{Name: ptr("Renamed"), IntervalSeconds: ptr(120), TimeoutSeconds: ptr(20), Enabled: ptr(false)},
		},
		{name: "pause", body: `{"enabled":false}`, want: domain.SiteUpdate{Enabled: ptr(false)}},
		{name: "resume", body: `{"enabled":true}`, want: domain.SiteUpdate{Enabled: ptr(true)}},
		{name: "interval only", body: ` { "interval_seconds" : 30 } `, want: domain.SiteUpdate{IntervalSeconds: ptr(30)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			site := patchExisting()
			repo := patchRepo(site)

			rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, patchPath, tt.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			if len(repo.updateCalls) != 1 {
				t.Fatalf("UpdateSite calls = %d, want 1", len(repo.updateCalls))
			}
			got := repo.updateCalls[0].update
			if deref(got.Name) != deref(tt.want.Name) || deref(got.IntervalSeconds) != deref(tt.want.IntervalSeconds) ||
				deref(got.TimeoutSeconds) != deref(tt.want.TimeoutSeconds) || deref(got.Enabled) != deref(tt.want.Enabled) {
				t.Errorf("update = {%s %s %s %s}, want {%s %s %s %s}",
					deref(got.Name), deref(got.IntervalSeconds), deref(got.TimeoutSeconds), deref(got.Enabled),
					deref(tt.want.Name), deref(tt.want.IntervalSeconds), deref(tt.want.TimeoutSeconds), deref(tt.want.Enabled))
			}
			want, _ := repo.update(7, tt.want)
			assertMapEqual(t, decodeJSONBody(t, rec), siteViewMap(t, want))
		})
	}
}

// SPEC §7.2 invalid_json: malformed bodies, unknown keys and wrong JSON types
// are 400 before the repository is consulted.
func TestPatchSiteInvalidJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       string
		wantDetail string // substring
	}{
		{"empty body", "", "empty"},
		{"malformed", `{"name":`, "not valid JSON"},
		{"trailing data", `{} {}`, "single JSON value"},
		{"null body", `null`, "JSON object"},
		{"array body", `[]`, "JSON object"},
		{"string body", `"x"`, "JSON object"},
		{"unknown key", `{"name":"a","bogus":1}`, `unknown field "bogus"`},
		{"unknown key with url", `{"url":"https://x.test/","zzz":true}`, `unknown field "zzz"`},
		{"name not a string", `{"name":5}`, `"name"`},
		{"fractional interval", `{"interval_seconds":1.5}`, `"interval_seconds"`},
		{"interval as string", `{"interval_seconds":"60"}`, `"interval_seconds"`},
		{"huge timeout", `{"timeout_seconds":1e30}`, `"timeout_seconds"`},
		{"enabled as string", `{"enabled":"true"}`, `"enabled"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := patchRepo(patchExisting())
			rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, patchPath, tt.body)
			m := assertProblem(t, rec, http.StatusBadRequest, CodeInvalidJSON)
			if d, _ := m["detail"].(string); !strings.Contains(d, tt.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", d, tt.wantDetail)
			}
			if len(repo.getCalls) != 0 || len(repo.updateCalls) != 0 {
				t.Errorf("repository called (get %d, update %d), want none", len(repo.getCalls), len(repo.updateCalls))
			}
		})
	}
}

// FR-6 AC2 and the create rules: every field error is reported at once,
// sorted by field, and the store is not updated.
func TestPatchSiteFieldErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want []string
	}{
		{"url present", `{"url":"https://example.com/"}`, []string{"url:immutable"}},
		{"url null", `{"url":null}`, []string{"url:immutable"}},
		{"name null", `{"name":null}`, []string{"name:null_not_allowed"}},
		{
			"every key null", `{"timeout_seconds":null,"enabled":null,"name":null,"interval_seconds":null}`,
			[]string{
				"enabled:null_not_allowed", "interval_seconds:null_not_allowed",
				"name:null_not_allowed", "timeout_seconds:null_not_allowed",
			},
		},
		{"empty name", `{"name":"   "}`, []string{"name:empty"}},
		{"long name", `{"name":"` + strings.Repeat("é", 101) + `"}`, []string{"name:too_long"}},
		{"control character", `{"name":"a\u0007b"}`, []string{"name:invalid_characters"}},
		{"interval too small", `{"interval_seconds":29}`, []string{"interval_seconds:out_of_range"}},
		{"interval too large", `{"interval_seconds":3601}`, []string{"interval_seconds:out_of_range"}},
		{"timeout zero", `{"timeout_seconds":0}`, []string{"timeout_seconds:out_of_range"}},
		{"timeout too large", `{"timeout_seconds":31}`, []string{"timeout_seconds:out_of_range"}},
		{
			"mixed", `{"url":"x","name":null,"interval_seconds":10,"timeout_seconds":0,"enabled":false}`,
			[]string{"interval_seconds:out_of_range", "name:null_not_allowed", "timeout_seconds:out_of_range", "url:immutable"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := patchRepo(patchExisting())
			rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, patchPath, tt.body)
			m := assertProblem(t, rec, http.StatusUnprocessableEntity, CodeValidationFailed)
			if got := problemFieldCodes(t, m); !slices.Equal(got, tt.want) {
				t.Errorf("field errors = %v, want %v", got, tt.want)
			}
			if len(repo.updateCalls) != 0 {
				t.Errorf("UpdateSite called %d times, want 0", len(repo.updateCalls))
			}
		})
	}
}

// FR-6 AC1 budget rule against the resulting values: the key that is absent
// is taken from the stored site. CHECK_RETRIES=1, CHECK_RETRY_DELAY=2s, so
// timeout × 2 + 2 s must not exceed the interval.
func TestPatchSiteBudgetRuleUsesExistingValues(t *testing.T) {
	t.Parallel()
	lim := testLimits
	lim.Retries = 1
	lim.RetryDelay = 2 * time.Second

	tests := []struct {
		name               string
		interval, timeout  int // stored
		body               string
		wantBudgetExceeded bool
	}{
		{"new timeout vs stored interval exceeds", 30, 10, `{"timeout_seconds":15}`, true},
		{"new timeout vs stored interval fits", 30, 10, `{"timeout_seconds":14}`, false},
		{"new interval vs stored timeout exceeds", 60, 15, `{"interval_seconds":30}`, true},
		{"new interval vs stored timeout fits", 60, 14, `{"interval_seconds":30}`, false},
		{"both new values exceed", 60, 10, `{"interval_seconds":30,"timeout_seconds":15}`, true},
		{"both new values fit although stored pair would not", 30, 15, `{"interval_seconds":60,"timeout_seconds":20}`, false},
		{"untouched pair is not checked", 30, 15, `{"name":"x","enabled":false}`, false},
		{"empty update is not checked", 30, 15, `{}`, false},
		{"out-of-range value skips the budget rule", 30, 10, `{"timeout_seconds":31}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			site := patchExisting()
			site.IntervalSeconds, site.TimeoutSeconds = tt.interval, tt.timeout
			repo := patchRepo(site)

			rec := serve(newPatchHandler(repo, lim, &bytes.Buffer{}), http.MethodPatch, patchPath, tt.body)
			var codes []string
			if rec.Code == http.StatusUnprocessableEntity {
				codes = problemFieldCodes(t, decodeProblem(t, rec))
			}
			got := slices.Contains(codes, "timeout_seconds:"+fieldCodeTimeoutBudgetExceeded)
			if got != tt.wantBudgetExceeded {
				t.Fatalf("budget exceeded = %v, want %v (status %d, body %s)", got, tt.wantBudgetExceeded, rec.Code, rec.Body.String())
			}
			if tt.wantBudgetExceeded && len(repo.updateCalls) != 0 {
				t.Errorf("UpdateSite called %d times, want 0", len(repo.updateCalls))
			}
		})
	}
}

// Invalid ids are 400 without touching the repository; a missing site (at
// load or at update time) is 404; repository failures are 500 without leaks.
func TestPatchSiteErrors(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/api/v1/sites/abc", "/api/v1/sites/0", "/api/v1/sites/-3", "/api/v1/sites/9223372036854775808"} {
		t.Run("invalid id "+path, func(t *testing.T) {
			t.Parallel()
			repo := patchRepo(patchExisting())
			rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, path, `{}`)
			assertProblem(t, rec, http.StatusBadRequest, CodeInvalidPathParam)
			if len(repo.getCalls) != 0 || len(repo.updateCalls) != 0 {
				t.Errorf("repository called, want no call")
			}
		})
	}

	t.Run("unknown id", func(t *testing.T) {
		t.Parallel()
		repo := patchRepo(patchExisting())
		rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, "/api/v1/sites/99", `{"name":"x"}`)
		m := assertProblem(t, rec, http.StatusNotFound, CodeSiteNotFound)
		if d, _ := m["detail"].(string); !strings.Contains(d, "99") {
			t.Errorf("detail = %q, want the id", d)
		}
		if len(repo.updateCalls) != 0 {
			t.Errorf("UpdateSite called %d times, want 0", len(repo.updateCalls))
		}
	})

	t.Run("unknown id wins over field errors", func(t *testing.T) {
		t.Parallel()
		repo := patchRepo(patchExisting())
		rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, "/api/v1/sites/99", `{"name":null}`)
		assertProblem(t, rec, http.StatusNotFound, CodeSiteNotFound)
	})

	t.Run("deleted before update", func(t *testing.T) {
		t.Parallel()
		repo := patchRepo(patchExisting())
		repo.update = func(int64, domain.SiteUpdate) (domain.Site, error) {
			return domain.Site{}, fmt.Errorf("update: %w", domain.ErrNotFound)
		}
		rec := serve(newPatchHandler(repo, testLimits, &bytes.Buffer{}), http.MethodPatch, patchPath, `{"enabled":false}`)
		assertProblem(t, rec, http.StatusNotFound, CodeSiteNotFound)
	})

	t.Run("load fails", func(t *testing.T) {
		t.Parallel()
		repo := patchRepo(patchExisting())
		repo.get = func(int64) (domain.Site, error) { return domain.Site{}, errDB }
		var logs bytes.Buffer
		rec := serve(newSitesHandler(repo, &logs), http.MethodPatch, patchPath, `{}`)
		assertInternalError(t, rec, &logs)
	})

	t.Run("update fails", func(t *testing.T) {
		t.Parallel()
		repo := patchRepo(patchExisting())
		repo.update = func(int64, domain.SiteUpdate) (domain.Site, error) { return domain.Site{}, errDB }
		var logs bytes.Buffer
		rec := serve(newSitesHandler(repo, &logs), http.MethodPatch, patchPath, `{"name":"x"}`)
		assertInternalError(t, rec, &logs)
	})
}

// PATCH is routed on the item path only and is listed in Allow for it.
func TestPatchSiteRouting(t *testing.T) {
	t.Parallel()
	h := newSitesHandler(&fakeSites{}, &bytes.Buffer{})

	rec := serve(h, http.MethodPut, "/api/v1/sites/1", "")
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodPatch) {
		t.Errorf("Allow = %q, want it to contain PATCH", allow)
	}
	rec = serve(h, http.MethodPatch, "/api/v1/sites", `{}`)
	assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
}
