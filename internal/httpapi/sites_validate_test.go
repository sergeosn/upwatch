package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// testLimits are the SPEC §8.1 / §11 interval and timeout defaults without
// retries; tests about the budget rule with retries set them explicitly.
var testLimits = Limits{
	DefaultInterval: 60 * time.Second,
	MinInterval:     30 * time.Second,
	MaxInterval:     time.Hour,
	DefaultTimeout:  10 * time.Second,
	MaxTimeout:      30 * time.Second,
	MaxSites:        1000,
}

func ptr[T any](v T) *T { return &v }

// fieldCodes returns "field:code" for each error, in order.
func fieldCodes(errs []FieldError) []string {
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		out = append(out, e.Field+":"+e.Code)
	}
	return out
}

// FR-1 AC2: omitted fields take their defaults; the URL is normalized (FR-2).
func TestValidateCreateDefaults(t *testing.T) {
	t.Parallel()
	got, errs := validateCreate(t.Context(), createSiteRequest{URL: ptr("HTTPS://Example.COM:8443?a=1#x")}, testLimits, publicHosts())
	if errs != nil {
		t.Fatalf("errs = %v, want none", errs)
	}
	want := domain.NewSite{
		Name:            "example.com:8443",
		URL:             "https://example.com:8443/?a=1",
		IntervalSeconds: 60,
		TimeoutSeconds:  10,
		Enabled:         true,
	}
	if got != want {
		t.Errorf("site = %+v, want %+v", got, want)
	}
}

func TestValidateCreateExplicitValues(t *testing.T) {
	t.Parallel()
	req := createSiteRequest{
		URL:             ptr("https://api.example.com/health"),
		Name:            ptr("  Example API  "),
		IntervalSeconds: ptr(120),
		TimeoutSeconds:  ptr(30),
		Enabled:         ptr(false),
	}
	got, errs := validateCreate(t.Context(), req, testLimits, publicHosts())
	if errs != nil {
		t.Fatalf("errs = %v, want none", errs)
	}
	want := domain.NewSite{
		Name:            "Example API",
		URL:             "https://api.example.com/health",
		IntervalSeconds: 120,
		TimeoutSeconds:  30,
		Enabled:         false,
	}
	if got != want {
		t.Errorf("site = %+v, want %+v", got, want)
	}
}

// One table row per field rule of SPEC §7.4.2 and FR-2, including both
// sides of every boundary.
func TestValidateCreateFieldRules(t *testing.T) {
	t.Parallel()
	const okURL = "https://example.com/"
	retrying := testLimits
	retrying.Retries = 1
	retrying.RetryDelay = 2 * time.Second
	// 10 s default timeout × 4 + 3 × 2 s = 46 s > 30 s.
	threeRetries := retrying
	threeRetries.Retries = 3

	tests := []struct {
		name     string
		req      createSiteRequest
		lim      Limits
		wantCode string // "" = valid
		field    string
	}{
		// url (FR-2): urlguard codes pass through.
		{name: "url absent", req: createSiteRequest{}, wantCode: "required", field: "url"},
		{name: "url empty", req: createSiteRequest{URL: ptr("")}, wantCode: "required", field: "url"},
		{name: "url scheme", req: createSiteRequest{URL: ptr("ftp://example.com/")}, wantCode: "scheme_not_allowed", field: "url"},
		{name: "url no host", req: createSiteRequest{URL: ptr("https://")}, wantCode: "invalid_url", field: "url"},
		{name: "url too long", req: createSiteRequest{URL: ptr("https://example.com/" + strings.Repeat("a", 2049-20))}, wantCode: "too_long", field: "url"},

		// name: trimmed, 1–100 runes, no control characters.
		{name: "name empty", req: createSiteRequest{URL: ptr(okURL), Name: ptr("")}, wantCode: fieldCodeEmpty, field: "name"},
		{name: "name blank", req: createSiteRequest{URL: ptr(okURL), Name: ptr(" \t ")}, wantCode: fieldCodeEmpty, field: "name"},
		{name: "name 1 rune", req: createSiteRequest{URL: ptr(okURL), Name: ptr("a")}},
		{name: "name 100 runes", req: createSiteRequest{URL: ptr(okURL), Name: ptr(strings.Repeat("ж", 100))}},
		{name: "name 100 runes after trim", req: createSiteRequest{URL: ptr(okURL), Name: ptr("  " + strings.Repeat("a", 100) + "  ")}},
		{name: "name 101 runes", req: createSiteRequest{URL: ptr(okURL), Name: ptr(strings.Repeat("ж", 101))}, wantCode: fieldCodeTooLong, field: "name"},
		{name: "name tab inside", req: createSiteRequest{URL: ptr(okURL), Name: ptr("a\tb")}, wantCode: fieldCodeInvalidCharacters, field: "name"},
		{name: "name NUL", req: createSiteRequest{URL: ptr(okURL), Name: ptr("a\x00")}, wantCode: fieldCodeInvalidCharacters, field: "name"},
		{name: "name DEL", req: createSiteRequest{URL: ptr(okURL), Name: ptr("a\x7fb")}, wantCode: fieldCodeInvalidCharacters, field: "name"},
		{name: "name C1 control", req: createSiteRequest{URL: ptr(okURL), Name: ptr("a\u0085b")}, wantCode: fieldCodeInvalidCharacters, field: "name"},

		// interval_seconds: MIN_INTERVAL ≤ v ≤ MAX_INTERVAL.
		{name: "interval min-1", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(29)}, wantCode: fieldCodeOutOfRange, field: "interval_seconds"},
		{name: "interval min", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(30)}},
		{name: "interval max", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(3600)}},
		{name: "interval max+1", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(3601)}, wantCode: fieldCodeOutOfRange, field: "interval_seconds"},
		{name: "interval negative", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(-60)}, wantCode: fieldCodeOutOfRange, field: "interval_seconds"},

		// timeout_seconds: 1 ≤ v ≤ MAX_TIMEOUT.
		{name: "timeout 0", req: createSiteRequest{URL: ptr(okURL), TimeoutSeconds: ptr(0)}, wantCode: fieldCodeOutOfRange, field: "timeout_seconds"},
		{name: "timeout 1", req: createSiteRequest{URL: ptr(okURL), TimeoutSeconds: ptr(1)}},
		{name: "timeout max", req: createSiteRequest{URL: ptr(okURL), TimeoutSeconds: ptr(30)}},
		{name: "timeout max+1", req: createSiteRequest{URL: ptr(okURL), TimeoutSeconds: ptr(31)}, wantCode: fieldCodeOutOfRange, field: "timeout_seconds"},

		// Budget rule: timeout × (1 + R) + R × delay ≤ interval.
		{name: "budget no retries equal", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(30), TimeoutSeconds: ptr(30)}},
		{name: "budget retries equal", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(30), TimeoutSeconds: ptr(14)}, lim: retrying},
		{
			name: "budget retries exceeded by 1s", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(30), TimeoutSeconds: ptr(15)},
			lim: retrying, wantCode: fieldCodeTimeoutBudgetExceeded, field: "timeout_seconds",
		},
		{
			name: "budget uses default timeout", req: createSiteRequest{URL: ptr(okURL), IntervalSeconds: ptr(30)},
			lim: threeRetries, wantCode: fieldCodeTimeoutBudgetExceeded, field: "timeout_seconds",
		},
		{
			name: "budget uses default interval", req: createSiteRequest{URL: ptr(okURL), TimeoutSeconds: ptr(30)},
			lim: retrying, wantCode: fieldCodeTimeoutBudgetExceeded, field: "timeout_seconds",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lim := tt.lim
			if lim == (Limits{}) {
				lim = testLimits
			}
			_, errs := validateCreate(t.Context(), tt.req, lim, publicHosts())
			if tt.wantCode == "" {
				if errs != nil {
					t.Fatalf("errs = %v, want none", errs)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("errs = %v, want exactly %s:%s", fieldCodes(errs), tt.field, tt.wantCode)
			}
			if errs[0].Field != tt.field || errs[0].Code != tt.wantCode {
				t.Errorf("error = %s:%s, want %s:%s", errs[0].Field, errs[0].Code, tt.field, tt.wantCode)
			}
			if errs[0].Message == "" {
				t.Errorf("error message is empty")
			}
		})
	}
}

// SPEC §7.2: all field errors are reported together, sorted by field name.
func TestValidateCreateMultipleErrorsSorted(t *testing.T) {
	t.Parallel()
	req := createSiteRequest{
		URL:             ptr("ftp://example.com/"),
		Name:            ptr(""),
		IntervalSeconds: ptr(10),
		TimeoutSeconds:  ptr(99),
		Enabled:         ptr(true),
	}
	got, errs := validateCreate(t.Context(), req, testLimits, publicHosts())
	want := []string{
		"interval_seconds:" + fieldCodeOutOfRange,
		"name:" + fieldCodeEmpty,
		"timeout_seconds:" + fieldCodeOutOfRange,
		"url:scheme_not_allowed",
	}
	if g := fieldCodes(errs); !reflect.DeepEqual(g, want) {
		t.Errorf("errors = %v, want %v", g, want)
	}
	if got != (domain.NewSite{}) {
		t.Errorf("site = %+v, want zero value on error", got)
	}
}

// An invalid url leaves no default name and no extra error for name.
func TestValidateCreateInvalidURLNoNameError(t *testing.T) {
	t.Parallel()
	_, errs := validateCreate(t.Context(), createSiteRequest{URL: ptr("example.com")}, testLimits, publicHosts())
	if g := fieldCodes(errs); !reflect.DeepEqual(g, []string{"url:scheme_not_allowed"}) {
		t.Errorf("errors = %v", g)
	}
}

// The request decodes strictly through decodeJSON with the SPEC §7.4.2 keys.
func TestCreateSiteRequestDecoding(t *testing.T) {
	t.Parallel()
	body := `{ "url": "https://api.example.com/health", "name": "Example API", "interval_seconds": 60, "timeout_seconds": 10, "enabled": true }`
	var req createSiteRequest
	if err := decodeJSON(strings.NewReader(body), &req); err != nil {
		t.Fatalf("decodeJSON: %v", err)
	}
	if req.URL == nil || req.Name == nil || req.IntervalSeconds == nil || req.TimeoutSeconds == nil || req.Enabled == nil {
		t.Fatalf("decoded request has nil fields: %+v", req)
	}
	if err := decodeJSON(strings.NewReader(`{"url":"https://x/","extra":1}`), &req); err == nil {
		t.Error("unknown field accepted")
	}
}

// siteExampleJSON is the site object example of SPEC §7.4.1.
const siteExampleJSON = `{
  "id": 42,
  "name": "Example API",
  "url": "https://api.example.com/health",
  "interval_seconds": 60,
  "timeout_seconds": 10,
  "enabled": true,
  "status": "up",
  "flapping": false,
  "consecutive_failures": 0,
  "consecutive_successes": 17,
  "status_changed_at": "2026-12-06T11:43:10.512Z",
  "last_check": {
    "id": 90211,
    "checked_at": "2026-12-06T12:00:01.004Z",
    "success": true,
    "status_code": 200,
    "response_time_ms": 132,
    "error_kind": null,
    "error": null,
    "attempts": 1
  },
  "next_check_at": "2026-12-06T12:01:01.004Z",
  "created_at": "2026-12-01T09:00:00.000Z",
  "updated_at": "2026-12-01T09:00:00.000Z"
}`

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

// exampleSite is the domain site behind the SPEC §7.4.1 example. Times carry
// microseconds and a non-UTC zone to prove truncation and UTC rendering.
func exampleSite(t *testing.T) domain.Site {
	t.Helper()
	changed := mustTime(t, "2026-12-06T13:43:10.512999+02:00")
	streak := mustTime(t, "2026-12-06T11:00:00Z")
	lastChecked := mustTime(t, "2026-12-06T12:00:01.004Z")
	return domain.Site{
		ID:                   42,
		Name:                 "Example API",
		URL:                  "https://api.example.com/health",
		IntervalSeconds:      60,
		TimeoutSeconds:       10,
		Enabled:              true,
		Status:               domain.StatusUp,
		ConsecutiveSuccesses: 17,
		StreakStartedAt:      &streak,
		StatusChangedAt:      &changed,
		LastCheckedAt:        &lastChecked,
		NextCheckAt:          mustTime(t, "2026-12-06T12:01:01.004321Z"),
		CreatedAt:            mustTime(t, "2026-12-01T09:00:00Z"),
		UpdatedAt:            mustTime(t, "2026-12-01T09:00:00.000999Z"),
		LastCheck: &domain.Check{
			ID:             90211,
			SiteID:         42,
			CheckedAt:      mustTime(t, "2026-12-06T12:00:01.004Z"),
			Success:        true,
			StatusCode:     ptr(200),
			ResponseTimeMS: ptr(132),
			Attempts:       1,
		},
	}
}

// decodeAny marshals v and decodes the result into a generic value.
func decodeAny(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}
	return out
}

func parseAny(t *testing.T, s string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// SPEC §7.4.1: the view equals the documented example (decoded comparison).
func TestSiteViewMatchesSpecExample(t *testing.T) {
	t.Parallel()
	s := exampleSite(t)
	got := decodeAny(t, newSiteView(&s))
	want := parseAny(t, siteExampleJSON)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("site view mismatch\n got: %v\nwant: %v", got, want)
	}
}

// FR-5 AC2 / §7.4.1: last_check and other absent values are null, never omitted.
func TestSiteViewNulls(t *testing.T) {
	t.Parallel()
	s := exampleSite(t)
	s.LastCheck = nil
	s.StatusChangedAt = nil
	s.Status = domain.StatusUnknown
	s.ConsecutiveSuccesses = 0

	want := parseAny(t, siteExampleJSON).(map[string]any)
	want["last_check"] = nil
	want["status_changed_at"] = nil
	want["status"] = "unknown"
	want["consecutive_successes"] = float64(0)

	got := decodeAny(t, newSiteView(&s))
	if !reflect.DeepEqual(got, any(want)) {
		t.Errorf("site view mismatch\n got: %v\nwant: %v", got, want)
	}
}

// A failed check renders every nullable field; a missing response renders null.
func TestCheckViewFailure(t *testing.T) {
	t.Parallel()
	kind := domain.ErrorKindTimeout
	tests := []struct {
		name  string
		check domain.Check
		want  string
	}{
		{
			name: "timeout without response",
			check: domain.Check{
				ID: 7, CheckedAt: mustTime(t, "2026-12-06T12:00:00.123456Z"), ErrorKind: &kind,
				Error: ptr("deadline exceeded after 10s"), Attempts: 2,
			},
			want: `{"id":7,"checked_at":"2026-12-06T12:00:00.123Z","success":false,"status_code":null,
				"response_time_ms":null,"error_kind":"timeout","error":"deadline exceeded after 10s","attempts":2}`,
		},
		{
			name: "http status",
			check: domain.Check{
				ID: 8, CheckedAt: mustTime(t, "2026-12-06T12:00:00Z"), StatusCode: ptr(503),
				ResponseTimeMS: ptr(0), ErrorKind: ptr(domain.ErrorKindHTTPStatus), Error: ptr("HTTP 503"), Attempts: 1,
			},
			want: `{"id":8,"checked_at":"2026-12-06T12:00:00.000Z","success":false,"status_code":503,
				"response_time_ms":0,"error_kind":"http_status","error":"HTTP 503","attempts":1}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := decodeAny(t, newCheckView(&tt.check))
			if want := parseAny(t, tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("check view mismatch\n got: %v\nwant: %v", got, want)
			}
		})
	}
}

// FR-12 / SPEC §7.4.2 through the handler: with CHECK_RETRIES=1 and
// CHECK_RETRY_DELAY=2s, 15 × 2 + 2 = 32 s > 30 s is rejected with 422, and
// 14 × 2 + 2 = 30 s is accepted. The repository is not called on rejection.
func TestCreateSiteBudgetRuleWithRetries(t *testing.T) {
	t.Parallel()
	lim := testLimits
	lim.Retries = 1
	lim.RetryDelay = 2 * time.Second

	newHandler := func(repo SiteRepository) http.Handler {
		var logs bytes.Buffer
		return New(Deps{
			Sites:    repo,
			Clock:    clock.NewFake(testNow),
			Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
			Limits:   lim,
			Resolver: newFakeResolver(),
		})
	}

	t.Run("exceeded", func(t *testing.T) {
		t.Parallel()
		repo := &fakeSites{}
		rec := serve(newHandler(repo), http.MethodPost, "/api/v1/sites",
			`{"url":"https://example.com/","interval_seconds":30,"timeout_seconds":15}`)
		m := assertProblem(t, rec, http.StatusUnprocessableEntity, CodeValidationFailed)
		errs, _ := m["errors"].([]any)
		if len(errs) != 1 {
			t.Fatalf("errors = %v, want one field error", m["errors"])
		}
		fe, _ := errs[0].(map[string]any)
		if fe["field"] != "timeout_seconds" || fe["code"] != fieldCodeTimeoutBudgetExceeded {
			t.Errorf("field error = %v, want timeout_seconds/%s", fe, fieldCodeTimeoutBudgetExceeded)
		}
		if len(repo.createCalls) != 0 {
			t.Errorf("CreateSite called %d times, want 0", len(repo.createCalls))
		}
	})

	t.Run("fits", func(t *testing.T) {
		t.Parallel()
		repo := &fakeSites{create: func(ns domain.NewSite) (domain.Site, error) { return storedSite(1, ns), nil }}
		rec := serve(newHandler(repo), http.MethodPost, "/api/v1/sites",
			`{"url":"https://example.com/","interval_seconds":30,"timeout_seconds":14}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body.String())
		}
	})
}
