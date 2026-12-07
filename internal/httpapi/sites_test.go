package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// testNow is the fake clock's time in site handler tests.
var testNow = time.Date(2026, 12, 6, 12, 0, 0, 123456000, time.UTC)

// errDB stands for an unexpected repository failure; its text must never
// reach a response.
var errDB = errors.New("pq: connection refused (password=secret)")

// fakeSites is a SiteRepository whose methods are set per test. It records
// the arguments of every call.
type fakeSites struct {
	create func(domain.NewSite) (domain.Site, error)
	get    func(int64) (domain.Site, error)
	list   func(domain.SiteFilter, domain.Page) ([]domain.Site, error)
	update func(int64, domain.SiteUpdate) (domain.Site, error)
	del    func(int64) error

	mu          sync.Mutex
	createCalls []createCall
	listCalls   []listCall
	getCalls    []int64
	updateCalls []updateCall
	deleteCalls []int64
}

type updateCall struct {
	id     int64
	update domain.SiteUpdate
	now    time.Time
}

type createCall struct {
	site     domain.NewSite
	maxSites int
	now      time.Time
}

type listCall struct {
	filter domain.SiteFilter
	page   domain.Page
}

func (f *fakeSites) CreateSite(_ context.Context, s domain.NewSite, maxSites int, now time.Time) (domain.Site, error) {
	f.mu.Lock()
	f.createCalls = append(f.createCalls, createCall{site: s, maxSites: maxSites, now: now})
	f.mu.Unlock()
	if f.create == nil {
		return domain.Site{}, errors.New("unexpected CreateSite call")
	}
	return f.create(s)
}

func (f *fakeSites) GetSite(_ context.Context, id int64) (domain.Site, error) {
	f.mu.Lock()
	f.getCalls = append(f.getCalls, id)
	f.mu.Unlock()
	if f.get == nil {
		return domain.Site{}, errors.New("unexpected GetSite call")
	}
	return f.get(id)
}

func (f *fakeSites) ListSites(_ context.Context, fl domain.SiteFilter, p domain.Page) ([]domain.Site, error) {
	f.mu.Lock()
	f.listCalls = append(f.listCalls, listCall{filter: fl, page: p})
	f.mu.Unlock()
	if f.list == nil {
		return nil, errors.New("unexpected ListSites call")
	}
	return f.list(fl, p)
}

func (f *fakeSites) UpdateSite(_ context.Context, id int64, u domain.SiteUpdate, now time.Time) (domain.Site, error) {
	f.mu.Lock()
	f.updateCalls = append(f.updateCalls, updateCall{id: id, update: u, now: now})
	f.mu.Unlock()
	if f.update == nil {
		return domain.Site{}, errors.New("unexpected UpdateSite call")
	}
	return f.update(id, u)
}

func (f *fakeSites) DeleteSite(_ context.Context, id int64) error {
	f.mu.Lock()
	f.deleteCalls = append(f.deleteCalls, id)
	f.mu.Unlock()
	if f.del == nil {
		return errors.New("unexpected DeleteSite call")
	}
	return f.del(id)
}

// errNoSuchHost is the fake resolver's answer for a host it does not know.
var errNoSuchHost = errors.New("lookup: no such host")

// fakeResolver answers LookupNetIP from a fixed table; unknown hosts fail
// with errNoSuchHost. A host listed in hang blocks until ctx is done.
// Looked-up hosts are recorded.
type fakeResolver struct {
	addrs map[string][]string
	hang  map[string]bool

	mu      sync.Mutex
	lookups []string
}

func (f *fakeResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	f.lookups = append(f.lookups, network+" "+host)
	f.mu.Unlock()
	if f.hang[host] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	raw, ok := f.addrs[host]
	if !ok {
		return nil, errNoSuchHost
	}
	out := make([]netip.Addr, 0, len(raw))
	for _, a := range raw {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}

func (f *fakeResolver) lookupCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lookups...)
}

// newFakeResolver knows the public names used by the tests plus names that
// resolve to blocked, mixed and no addresses.
func newFakeResolver() *fakeResolver {
	return &fakeResolver{
		addrs: map[string][]string{
			"example.com":     {"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"},
			"api.example.com": {"93.184.216.34"},
			"localhost":       {"127.0.0.1", "::1"},
			"internal.test":   {"10.0.0.5"},
			"mixed.test":      {"93.184.216.34", "10.0.0.5"},
			"mapped.test":     {"::ffff:127.0.0.1"},
			"empty.test":      {},
		},
		hang: map[string]bool{"slow.test": true},
	}
}

// publicHosts is the host check used by tests that are not about FR-3: the
// fake resolver with the guard on.
func publicHosts() hostChecker {
	return hostChecker{resolver: newFakeResolver()}
}

// newSitesHandler returns the API handler over repo with a fake clock and the
// fake resolver (SSRF guard on); logs go to logs.
func newSitesHandler(repo SiteRepository, logs *bytes.Buffer) http.Handler {
	return newSitesHandlerWith(repo, logs, newFakeResolver(), false)
}

// newSitesHandlerWith is newSitesHandler with an explicit resolver and
// SSRF_ALLOW_PRIVATE value.
func newSitesHandlerWith(repo SiteRepository, logs *bytes.Buffer, r Resolver, allowPrivate bool) http.Handler {
	return New(Deps{
		Sites:        repo,
		Clock:        clock.NewFake(testNow),
		Logger:       slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:       testLimits,
		Resolver:     r,
		AllowPrivate: allowPrivate,
	})
}

func serve(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequestWithContext(context.Background(), method, target, nil)
	} else {
		r = httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body))
	}
	if body != "" || method == http.MethodPost || method == http.MethodPatch {
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// storedSite is a site as the repository returns it after creation.
func storedSite(id int64, ns domain.NewSite) domain.Site {
	return domain.Site{
		ID:              id,
		Name:            ns.Name,
		URL:             ns.URL,
		IntervalSeconds: ns.IntervalSeconds,
		TimeoutSeconds:  ns.TimeoutSeconds,
		Enabled:         ns.Enabled,
		Status:          domain.StatusUnknown,
		NextCheckAt:     testNow,
		CreatedAt:       testNow,
		UpdatedAt:       testNow,
	}
}

// decodeJSONBody checks the success content type and decodes into a map.
func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", ct, contentTypeJSON)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q is not a JSON object: %v", rec.Body.String(), err)
	}
	return m
}

// assertInternalError checks a 500 that does not leak errDB and was logged.
func assertInternalError(t *testing.T, rec *httptest.ResponseRecorder, logs *bytes.Buffer) {
	t.Helper()
	m := assertProblem(t, rec, http.StatusInternalServerError, CodeInternalError)
	if m["detail"] != internalErrorDetail {
		t.Errorf("detail = %v, want %q", m["detail"], internalErrorDetail)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("response leaks the repository error: %s", rec.Body.String())
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "connection refused") {
		t.Errorf("error not logged at ERROR: %q", logs.String())
	}
}

// FR-1 AC1: a valid request returns 201, Location and the site body with
// status unknown; the repository receives the validated, defaulted site.
func TestCreateSiteSuccess(t *testing.T) {
	t.Parallel()
	repo := &fakeSites{create: func(ns domain.NewSite) (domain.Site, error) { return storedSite(42, ns), nil }}
	var logs bytes.Buffer
	rec := serve(newSitesHandler(repo, &logs), http.MethodPost, "/api/v1/sites",
		`{"url":"HTTPS://Example.COM:443/health#x","interval_seconds":120}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/sites/42" {
		t.Errorf("Location = %q, want /api/v1/sites/42", loc)
	}
	m := decodeJSONBody(t, rec)
	want := map[string]any{
		"id": float64(42), "name": "example.com", "url": "https://example.com/health",
		"interval_seconds": float64(120), "timeout_seconds": float64(10), "enabled": true,
		"status": "unknown", "flapping": false, "consecutive_failures": float64(0),
		"consecutive_successes": float64(0), "status_changed_at": nil, "last_check": nil,
		"next_check_at": "2026-12-06T12:00:00.123Z", "created_at": "2026-12-06T12:00:00.123Z",
		"updated_at": "2026-12-06T12:00:00.123Z",
	}
	assertMapEqual(t, m, want)

	if len(repo.createCalls) != 1 {
		t.Fatalf("CreateSite calls = %d, want 1", len(repo.createCalls))
	}
	c := repo.createCalls[0]
	wantSite := domain.NewSite{
		Name: "example.com", URL: "https://example.com/health",
		IntervalSeconds: 120, TimeoutSeconds: 10, Enabled: true,
	}
	if c.site != wantSite {
		t.Errorf("CreateSite site = %+v, want %+v", c.site, wantSite)
	}
	if c.maxSites != testLimits.MaxSites {
		t.Errorf("CreateSite maxSites = %d, want MAX_SITES %d", c.maxSites, testLimits.MaxSites)
	}
	if !c.now.Equal(testNow) {
		t.Errorf("CreateSite now = %v, want clock time %v", c.now, testNow)
	}
}

// FR-1 AC4, SPEC §7.2: the errors POST can return.
func TestCreateSiteErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       string
		createErr  error
		wantStatus int
		wantCode   string
		wantRepo   bool // CreateSite is reached
	}{
		{
			name: "duplicate URL", body: `{"url":"https://example.com"}`, createErr: domain.ErrAlreadyExists,
			wantStatus: http.StatusConflict, wantCode: CodeSiteAlreadyExists, wantRepo: true,
		},
		{
			name: "wrapped duplicate URL", body: `{"url":"https://example.com"}`,
			createErr:  fmt.Errorf("insert site: %w", domain.ErrAlreadyExists),
			wantStatus: http.StatusConflict, wantCode: CodeSiteAlreadyExists, wantRepo: true,
		},
		{
			name: "site limit reached", body: `{"url":"https://example.com"}`,
			createErr:  fmt.Errorf("create site: %w", domain.ErrLimitReached),
			wantStatus: http.StatusConflict, wantCode: CodeSiteLimitReached, wantRepo: true,
		},
		{
			name: "validation failure", body: `{"url":"ftp://example.com","interval_seconds":5}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: CodeValidationFailed,
		},
		{
			name: "missing url", body: `{}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: CodeValidationFailed,
		},
		{
			name: "malformed JSON", body: `{"url":`,
			wantStatus: http.StatusBadRequest, wantCode: CodeInvalidJSON,
		},
		{
			name: "unknown field", body: `{"url":"https://example.com","color":"red"}`,
			wantStatus: http.StatusBadRequest, wantCode: CodeInvalidJSON,
		},
		{
			name: "wrong type", body: `{"url":"https://example.com","enabled":"yes"}`,
			wantStatus: http.StatusBadRequest, wantCode: CodeInvalidJSON,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{create: func(domain.NewSite) (domain.Site, error) { return domain.Site{}, tt.createErr }}
			var logs bytes.Buffer
			rec := serve(newSitesHandler(repo, &logs), http.MethodPost, "/api/v1/sites", tt.body)
			assertProblem(t, rec, tt.wantStatus, tt.wantCode)
			if got := len(repo.createCalls) == 1; got != tt.wantRepo {
				t.Errorf("CreateSite called = %v, want %v", got, tt.wantRepo)
			}
			if rec.Header().Get("Location") != "" {
				t.Errorf("Location set on an error response")
			}
		})
	}
}

// SPEC §7.2: field errors are reported together, sorted by field.
func TestCreateSiteValidationErrors(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	rec := serve(newSitesHandler(&fakeSites{}, &logs), http.MethodPost, "/api/v1/sites",
		`{"url":"ftp://example.com","name":"  ","interval_seconds":5}`)
	m := assertProblem(t, rec, http.StatusUnprocessableEntity, CodeValidationFailed)
	errs, _ := m["errors"].([]any)
	var got []string
	for _, e := range errs {
		fe, _ := e.(map[string]any)
		got = append(got, fmt.Sprint(fe["field"], ":", fe["code"]))
	}
	want := []string{"interval_seconds:out_of_range", "name:empty", "url:scheme_not_allowed"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("errors = %v, want %v", got, want)
	}
}

func TestCreateSiteRepositoryFailure(t *testing.T) {
	t.Parallel()
	repo := &fakeSites{create: func(domain.NewSite) (domain.Site, error) { return domain.Site{}, errDB }}
	var logs bytes.Buffer
	rec := serve(newSitesHandler(repo, &logs), http.MethodPost, "/api/v1/sites", `{"url":"https://example.com"}`)
	assertInternalError(t, rec, &logs)
}

// urlFieldError returns the code and message of the single field error of a
// 422 response, failing unless it is exactly one error on field url.
func urlFieldError(t *testing.T, rec *httptest.ResponseRecorder) (code, msg string) {
	t.Helper()
	m := assertProblem(t, rec, http.StatusUnprocessableEntity, CodeValidationFailed)
	errs, _ := m["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("errors = %v, want exactly one url error", m["errors"])
	}
	fe, _ := errs[0].(map[string]any)
	if fe["field"] != "url" {
		t.Fatalf("field = %v, want url", fe["field"])
	}
	code, _ = fe["code"].(string)
	msg, _ = fe["message"].(string)
	return code, msg
}

// FR-3 AC1–AC3: with the guard on, a URL whose host is or resolves to a
// blocked address is rejected with address_blocked, and one whose host does
// not resolve with unresolvable_host. The repository is never reached.
func TestCreateSiteSSRFGuard(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		url         string
		wantCode    string
		wantMessage string // substring
		wantLookup  string // "" = no resolution expected
	}{
		// AC3: the named hosts of the spec.
		{name: "localhost", url: "http://localhost/", wantCode: "address_blocked", wantMessage: "127.0.0.1", wantLookup: "ip localhost"},
		{name: "IPv4 loopback", url: "http://127.0.0.1:8080/", wantCode: "address_blocked", wantMessage: "127.0.0.1"},
		{name: "IPv6 loopback", url: "http://[::1]/", wantCode: "address_blocked", wantMessage: "::1"},
		{name: "metadata", url: "http://169.254.169.254/latest/", wantCode: "address_blocked", wantMessage: "169.254.169.254"},
		{name: "private", url: "https://10.0.0.1/", wantCode: "address_blocked", wantMessage: "10.0.0.1"},
		{name: "IPv4-mapped loopback", url: "http://[::ffff:127.0.0.1]/", wantCode: "address_blocked", wantMessage: "127.0.0.1"},
		{name: "unspecified", url: "http://0.0.0.0/", wantCode: "address_blocked", wantMessage: "0.0.0.0"},
		// AC2: names.
		{name: "name to private", url: "https://internal.test/", wantCode: "address_blocked", wantMessage: "10.0.0.5", wantLookup: "ip internal.test"},
		{name: "any address blocked", url: "https://mixed.test/", wantCode: "address_blocked", wantMessage: "10.0.0.5", wantLookup: "ip mixed.test"},
		{name: "name to mapped loopback", url: "https://mapped.test/", wantCode: "address_blocked", wantMessage: "127.0.0.1", wantLookup: "ip mapped.test"},
		{name: "unknown name", url: "https://nowhere.test/", wantCode: "unresolvable_host", wantLookup: "ip nowhere.test"},
		{name: "no addresses", url: "https://empty.test/", wantCode: "unresolvable_host", wantLookup: "ip empty.test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{}
			res := newFakeResolver()
			var logs bytes.Buffer
			rec := serve(newSitesHandlerWith(repo, &logs, res, false), http.MethodPost, "/api/v1/sites",
				`{"url":"`+tt.url+`"}`)
			code, msg := urlFieldError(t, rec)
			if code != tt.wantCode {
				t.Errorf("code = %q, want %q", code, tt.wantCode)
			}
			if !strings.Contains(msg, tt.wantMessage) {
				t.Errorf("message = %q, want it to contain %q", msg, tt.wantMessage)
			}
			var wantLookups []string
			if tt.wantLookup != "" {
				wantLookups = []string{tt.wantLookup}
			}
			if got := res.lookupCalls(); strings.Join(got, ",") != strings.Join(wantLookups, ",") {
				t.Errorf("lookups = %v, want %v", got, wantLookups)
			}
			if len(repo.createCalls) != 0 {
				t.Errorf("CreateSite called for a rejected URL")
			}
		})
	}
}

// FR-3 AC2: resolution is bounded by a 3 s timeout, after which the host is
// unresolvable. The fake blocks until the check's deadline; synctest's fake
// clock makes that instant and lets the test assert the exact bound.
func TestCreateSiteResolveTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		start := time.Now()
		rec := serve(newSitesHandlerWith(&fakeSites{}, &logs, newFakeResolver(), false), http.MethodPost,
			"/api/v1/sites", `{"url":"https://slow.test/"}`)
		if code, _ := urlFieldError(t, rec); code != "unresolvable_host" {
			t.Errorf("code = %q, want unresolvable_host", code)
		}
		if d := time.Since(start); d != 3*time.Second {
			t.Errorf("resolution gave up after %v, want 3s", d)
		}
	})
}

// FR-3 AC4: with SSRF_ALLOW_PRIVATE the blocking is skipped, but a host that
// does not resolve is still rejected.
func TestCreateSiteAllowPrivate(t *testing.T) {
	t.Parallel()
	for _, u := range []string{"http://127.0.0.1:8080/", "http://localhost/", "https://mixed.test/", "http://[::1]/"} {
		t.Run("accepts "+u, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{create: func(ns domain.NewSite) (domain.Site, error) { return storedSite(1, ns), nil }}
			var logs bytes.Buffer
			rec := serve(newSitesHandlerWith(repo, &logs, newFakeResolver(), true), http.MethodPost,
				"/api/v1/sites", `{"url":"`+u+`"}`)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body.String())
			}
			if len(repo.createCalls) != 1 {
				t.Errorf("CreateSite calls = %d, want 1", len(repo.createCalls))
			}
		})
	}
	for _, u := range []string{"https://nowhere.test/", "https://empty.test/"} {
		t.Run("rejects "+u, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{}
			var logs bytes.Buffer
			rec := serve(newSitesHandlerWith(repo, &logs, newFakeResolver(), true), http.MethodPost,
				"/api/v1/sites", `{"url":"`+u+`"}`)
			if code, _ := urlFieldError(t, rec); code != "unresolvable_host" {
				t.Errorf("code = %q, want unresolvable_host", code)
			}
			if len(repo.createCalls) != 0 {
				t.Errorf("CreateSite called for a rejected URL")
			}
		})
	}
}

// Without a Resolver the check fails closed: host names are unresolvable,
// public IP literals still pass and blocked ones are still rejected.
func TestCreateSiteNilResolverFailsClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		url        string
		wantStatus int
		wantCode   string
	}{
		{url: "https://example.com/", wantStatus: http.StatusUnprocessableEntity, wantCode: "unresolvable_host"},
		{url: "https://93.184.216.34/", wantStatus: http.StatusCreated},
		{url: "https://10.0.0.1/", wantStatus: http.StatusUnprocessableEntity, wantCode: "address_blocked"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{create: func(ns domain.NewSite) (domain.Site, error) { return storedSite(1, ns), nil }}
			var logs bytes.Buffer
			rec := serve(newSitesHandlerWith(repo, &logs, nil, false), http.MethodPost,
				"/api/v1/sites", `{"url":"`+tt.url+`"}`)
			if tt.wantStatus == http.StatusCreated {
				if rec.Code != http.StatusCreated {
					t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body.String())
				}
				return
			}
			if code, _ := urlFieldError(t, rec); code != tt.wantCode {
				t.Errorf("code = %q, want %q", code, tt.wantCode)
			}
		})
	}
}

// SPEC §7.2: the url host error is reported together with the other field
// errors, and no resolution happens for a URL that does not normalize.
func TestCreateSiteHostErrorWithOtherErrors(t *testing.T) {
	t.Parallel()
	res := newFakeResolver()
	var logs bytes.Buffer
	h := newSitesHandlerWith(&fakeSites{}, &logs, res, false)

	rec := serve(h, http.MethodPost, "/api/v1/sites", `{"url":"http://10.0.0.1/","name":"  ","interval_seconds":5}`)
	m := assertProblem(t, rec, http.StatusUnprocessableEntity, CodeValidationFailed)
	var got []string
	errs, _ := m["errors"].([]any)
	for _, e := range errs {
		fe, _ := e.(map[string]any)
		got = append(got, fmt.Sprint(fe["field"], ":", fe["code"]))
	}
	want := []string{"interval_seconds:out_of_range", "name:empty", "url:address_blocked"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("errors = %v, want %v", got, want)
	}

	rec = serve(h, http.MethodPost, "/api/v1/sites", `{"url":"ftp://localhost/"}`)
	if code, _ := urlFieldError(t, rec); code != "scheme_not_allowed" {
		t.Errorf("code = %q, want scheme_not_allowed", code)
	}
	if calls := res.lookupCalls(); len(calls) != 0 {
		t.Errorf("lookups = %v, want none for URLs that are blocked literals or do not normalize", calls)
	}
}

// FR-5 AC2: an existing site → 200 with last_check null before the first
// check, and the check object afterwards.
func TestGetSiteSuccess(t *testing.T) {
	t.Parallel()
	code, ms := 200, 132
	tests := []struct {
		name          string
		lastCheck     *domain.Check
		wantLastCheck any
	}{
		{name: "before the first check", lastCheck: nil, wantLastCheck: nil},
		{
			name: "with a check",
			lastCheck: &domain.Check{
				ID: 90211, SiteID: 7, CheckedAt: time.Date(2026, 12, 6, 12, 0, 1, 4_000_000, time.UTC),
				Success: true, StatusCode: &code, ResponseTimeMS: &ms, Attempts: 1,
			},
			wantLastCheck: map[string]any{
				"id": float64(90211), "checked_at": "2026-12-06T12:00:01.004Z", "success": true,
				"status_code": float64(200), "response_time_ms": float64(132),
				"error_kind": nil, "error": nil, "attempts": float64(1),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{get: func(id int64) (domain.Site, error) {
				s := storedSite(id, domain.NewSite{Name: "x", URL: "https://x.test/", IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true})
				s.LastCheck = tt.lastCheck
				return s, nil
			}}
			var logs bytes.Buffer
			rec := serve(newSitesHandler(repo, &logs), http.MethodGet, "/api/v1/sites/7", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			m := decodeJSONBody(t, rec)
			if m["id"] != float64(7) {
				t.Errorf("id = %v, want 7", m["id"])
			}
			lc, ok := m["last_check"]
			if !ok {
				t.Fatalf("last_check omitted, want present")
			}
			if fmt.Sprint(lc) != fmt.Sprint(tt.wantLastCheck) {
				t.Errorf("last_check = %v, want %v", lc, tt.wantLastCheck)
			}
			if len(repo.getCalls) != 1 || repo.getCalls[0] != 7 {
				t.Errorf("GetSite calls = %v, want [7]", repo.getCalls)
			}
		})
	}
}

// FR-5 AC1: unknown id → 404; non-integer or non-positive id → 400; repository
// failures → 500.
func TestGetSiteErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		path       string
		getErr     error
		wantStatus int
		wantCode   string
		wantRepo   bool
	}{
		{
			name: "unknown id", path: "/api/v1/sites/99", getErr: domain.ErrNotFound,
			wantStatus: http.StatusNotFound, wantCode: CodeSiteNotFound, wantRepo: true,
		},
		{
			name: "wrapped not found", path: "/api/v1/sites/99", getErr: fmt.Errorf("get: %w", domain.ErrNotFound),
			wantStatus: http.StatusNotFound, wantCode: CodeSiteNotFound, wantRepo: true,
		},
		{name: "non-integer id", path: "/api/v1/sites/abc", wantStatus: http.StatusBadRequest, wantCode: CodeInvalidPathParam},
		{name: "zero id", path: "/api/v1/sites/0", wantStatus: http.StatusBadRequest, wantCode: CodeInvalidPathParam},
		{name: "negative id", path: "/api/v1/sites/-1", wantStatus: http.StatusBadRequest, wantCode: CodeInvalidPathParam},
		{
			name: "id overflows int64", path: "/api/v1/sites/9223372036854775808",
			wantStatus: http.StatusBadRequest, wantCode: CodeInvalidPathParam,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{get: func(int64) (domain.Site, error) { return domain.Site{}, tt.getErr }}
			var logs bytes.Buffer
			rec := serve(newSitesHandler(repo, &logs), http.MethodGet, tt.path, "")
			assertProblem(t, rec, tt.wantStatus, tt.wantCode)
			if got := len(repo.getCalls) == 1; got != tt.wantRepo {
				t.Errorf("GetSite called = %v, want %v", got, tt.wantRepo)
			}
		})
	}

	t.Run("repository failure", func(t *testing.T) {
		t.Parallel()
		repo := &fakeSites{get: func(int64) (domain.Site, error) { return domain.Site{}, errDB }}
		var logs bytes.Buffer
		rec := serve(newSitesHandler(repo, &logs), http.MethodGet, "/api/v1/sites/1", "")
		assertInternalError(t, rec, &logs)
	})
}

// sitesWithIDs returns minimal stored sites with the given ids.
func sitesWithIDs(ids ...int64) []domain.Site {
	out := make([]domain.Site, len(ids))
	for i, id := range ids {
		out[i] = storedSite(id, domain.NewSite{
			Name: "s", URL: fmt.Sprintf("https://s%d.test/", id),
			IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
		})
	}
	return out
}

// itemIDs returns the ids of a list response's items and its next_cursor.
func itemIDs(t *testing.T, rec *httptest.ResponseRecorder) ([]int64, any) {
	t.Helper()
	m := decodeJSONBody(t, rec)
	items, ok := m["items"].([]any)
	if !ok {
		t.Fatalf("items = %v, want an array", m["items"])
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		obj, _ := it.(map[string]any)
		id, _ := obj["id"].(float64)
		ids = append(ids, int64(id))
	}
	nc, ok := m["next_cursor"]
	if !ok {
		t.Fatalf("next_cursor omitted, want present")
	}
	return ids, nc
}

// SPEC §7.3: the repository is asked for limit+1 rows; next_cursor is set only
// when it returns them all, and points at the last item shown.
func TestListSitesPagination(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		query      string
		rows       []domain.Site
		wantLimit  int
		wantAfter  *domain.Cursor
		wantIDs    []int64
		wantCursor any // nil or the encoded cursor
	}{
		{
			name: "default limit, no more rows", query: "", rows: sitesWithIDs(1, 2, 3),
			wantLimit: defaultLimit + 1, wantIDs: []int64{1, 2, 3}, wantCursor: nil,
		},
		{
			name: "exactly limit rows means no more", query: "?limit=3", rows: sitesWithIDs(1, 2, 3),
			wantLimit: 4, wantIDs: []int64{1, 2, 3}, wantCursor: nil,
		},
		{
			name: "limit+1 rows means more", query: "?limit=2", rows: sitesWithIDs(1, 2, 3),
			wantLimit: 3, wantIDs: []int64{1, 2}, wantCursor: encodeCursor(cursorKey{ID: 2}),
		},
		{
			name: "cursor is passed as After", query: "?limit=2&cursor=" + encodeCursor(cursorKey{ID: 2}),
			rows: sitesWithIDs(3), wantLimit: 3, wantAfter: &domain.Cursor{ID: 2},
			wantIDs: []int64{3}, wantCursor: nil,
		},
		{
			name: "empty result", query: "", rows: nil,
			wantLimit: defaultLimit + 1, wantIDs: []int64{}, wantCursor: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{list: func(domain.SiteFilter, domain.Page) ([]domain.Site, error) { return tt.rows, nil }}
			var logs bytes.Buffer
			rec := serve(newSitesHandler(repo, &logs), http.MethodGet, "/api/v1/sites"+tt.query, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			ids, nc := itemIDs(t, rec)
			if fmt.Sprint(ids) != fmt.Sprint(tt.wantIDs) {
				t.Errorf("ids = %v, want %v", ids, tt.wantIDs)
			}
			if nc != tt.wantCursor {
				t.Errorf("next_cursor = %v, want %v", nc, tt.wantCursor)
			}
			if len(repo.listCalls) != 1 {
				t.Fatalf("ListSites calls = %d, want 1", len(repo.listCalls))
			}
			p := repo.listCalls[0].page
			if p.Limit != tt.wantLimit {
				t.Errorf("page limit = %d, want %d", p.Limit, tt.wantLimit)
			}
			if fmt.Sprint(p.After) != fmt.Sprint(tt.wantAfter) {
				t.Errorf("page after = %v, want %v", p.After, tt.wantAfter)
			}
		})
	}
}

// keysetSites is a fake ListSites over ids 1..n honouring the filter-free
// keyset contract (id > After.ID, ordered by id, at most Limit rows).
func keysetSites(n int64) func(domain.SiteFilter, domain.Page) ([]domain.Site, error) {
	return func(_ domain.SiteFilter, p domain.Page) ([]domain.Site, error) {
		start := int64(1)
		if p.After != nil {
			start = p.After.ID + 1
		}
		var ids []int64
		for id := start; id <= n && len(ids) < p.Limit; id++ {
			ids = append(ids, id)
		}
		return sitesWithIDs(ids...), nil
	}
}

// FR-4 AC2: 120 sites with limit=50 → pages of 50, 50, 20 following
// next_cursor, no duplicates, last next_cursor null.
func TestListSitesFollowsCursor(t *testing.T) {
	t.Parallel()
	h := newSitesHandler(&fakeSites{list: keysetSites(120)}, &bytes.Buffer{})

	seen := map[int64]bool{}
	var sizes []int
	target := "/api/v1/sites?limit=50"
	for range 10 {
		rec := serve(h, http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
		}
		ids, nc := itemIDs(t, rec)
		sizes = append(sizes, len(ids))
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("duplicate id %d", id)
			}
			seen[id] = true
		}
		if nc == nil {
			break
		}
		target = "/api/v1/sites?limit=50&cursor=" + nc.(string)
	}
	if fmt.Sprint(sizes) != "[50 50 20]" {
		t.Errorf("page sizes = %v, want [50 50 20]", sizes)
	}
	if len(seen) != 120 {
		t.Errorf("distinct ids = %d, want 120", len(seen))
	}
}

// FR-4 AC1: status and enabled filters reach the repository together.
func TestListSitesFilters(t *testing.T) {
	t.Parallel()
	up, down, unknown := domain.StatusUp, domain.StatusDown, domain.StatusUnknown
	yes, no := true, false
	tests := []struct {
		query string
		want  domain.SiteFilter
	}{
		{query: "", want: domain.SiteFilter{}},
		{query: "?status=up", want: domain.SiteFilter{Status: &up}},
		{query: "?status=down", want: domain.SiteFilter{Status: &down}},
		{query: "?status=unknown", want: domain.SiteFilter{Status: &unknown}},
		{query: "?enabled=true", want: domain.SiteFilter{Enabled: &yes}},
		{query: "?enabled=false&status=up", want: domain.SiteFilter{Status: &up, Enabled: &no}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{list: func(domain.SiteFilter, domain.Page) ([]domain.Site, error) { return nil, nil }}
			rec := serve(newSitesHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites"+tt.query, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
			}
			if len(repo.listCalls) != 1 {
				t.Fatalf("ListSites calls = %d, want 1", len(repo.listCalls))
			}
			got := repo.listCalls[0].filter
			if fmt.Sprint(deref(got.Status), deref(got.Enabled)) != fmt.Sprint(deref(tt.want.Status), deref(tt.want.Enabled)) {
				t.Errorf("filter = {%v %v}, want {%v %v}",
					deref(got.Status), deref(got.Enabled), deref(tt.want.Status), deref(tt.want.Enabled))
			}
		})
	}
}

// deref renders a pointer's value, or "<nil>".
func deref[T any](p *T) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprint(*p)
}

// FR-4 AC1, SPEC §7.3: bad query parameters never reach the repository.
func TestListSitesQueryErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		wantCode string
	}{
		{query: "?status=sideways", wantCode: CodeInvalidQueryParam},
		{query: "?status=UP", wantCode: CodeInvalidQueryParam},
		{query: "?enabled=yes", wantCode: CodeInvalidQueryParam},
		{query: "?enabled=1", wantCode: CodeInvalidQueryParam},
		{query: "?limit=0", wantCode: CodeInvalidQueryParam},
		{query: "?limit=201", wantCode: CodeInvalidQueryParam},
		{query: "?limit=abc", wantCode: CodeInvalidQueryParam},
		{query: "?status=up&status=down", wantCode: CodeInvalidQueryParam},
		{query: "?cursor=garbage!", wantCode: CodeInvalidCursor},
		{query: "?cursor=" + encodeCursor(cursorKey{Time: testNow, ID: 3}), wantCode: CodeInvalidCursor},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{}
			rec := serve(newSitesHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites"+tt.query, "")
			assertProblem(t, rec, http.StatusBadRequest, tt.wantCode)
			if len(repo.listCalls) != 0 {
				t.Errorf("ListSites called %d times, want 0", len(repo.listCalls))
			}
		})
	}
}

func TestListSitesRepositoryFailure(t *testing.T) {
	t.Parallel()
	repo := &fakeSites{list: func(domain.SiteFilter, domain.Page) ([]domain.Site, error) { return nil, errDB }}
	var logs bytes.Buffer
	rec := serve(newSitesHandler(repo, &logs), http.MethodGet, "/api/v1/sites", "")
	assertInternalError(t, rec, &logs)
}

// FR-8 AC1: DELETE answers 204 with an empty body, and 404 site_not_found
// once the site is gone.
func TestDeleteSite(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		deleted = map[int64]bool{}
	)
	repo := &fakeSites{del: func(id int64) error {
		mu.Lock()
		defer mu.Unlock()
		if id != 7 || deleted[id] {
			return fmt.Errorf("delete site %d: %w", id, domain.ErrNotFound)
		}
		deleted[id] = true
		return nil
	}}
	h := newSitesHandler(repo, &bytes.Buffer{})

	rec := serve(h, http.MethodDelete, "/api/v1/sites/7", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("first DELETE status = %d, want 204 (body %s)", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("first DELETE body = %q, want empty", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "" {
		t.Errorf("first DELETE Content-Type = %q, want none", ct)
	}

	rec = serve(h, http.MethodDelete, "/api/v1/sites/7", "")
	m := assertProblem(t, rec, http.StatusNotFound, CodeSiteNotFound)
	if m["detail"] != "Site 7 does not exist." {
		t.Errorf("detail = %v, want %q", m["detail"], "Site 7 does not exist.")
	}
	if got := repo.deleteCalls; len(got) != 2 || got[0] != 7 || got[1] != 7 {
		t.Errorf("DeleteSite calls = %v, want [7 7]", got)
	}
}

// FR-5 AC1 rules for the path id apply to DELETE; the repository is not reached.
func TestDeleteSiteInvalidID(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"abc", "0", "-1", "1.5", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			repo := &fakeSites{}
			rec := serve(newSitesHandler(repo, &bytes.Buffer{}), http.MethodDelete, "/api/v1/sites/"+id, "")
			assertProblem(t, rec, http.StatusBadRequest, CodeInvalidPathParam)
			if len(repo.deleteCalls) != 0 {
				t.Errorf("DeleteSite called for id %q", id)
			}
		})
	}
}

func TestDeleteSiteRepositoryFailure(t *testing.T) {
	t.Parallel()
	repo := &fakeSites{del: func(int64) error { return errDB }}
	var logs bytes.Buffer
	rec := serve(newSitesHandler(repo, &logs), http.MethodDelete, "/api/v1/sites/3", "")
	assertInternalError(t, rec, &logs)
}

// Site routes answer other methods with a JSON 405 and the Allow header; they
// are absent when no repository is configured.
func TestSiteRoutesRouting(t *testing.T) {
	t.Parallel()
	h := newSitesHandler(&fakeSites{}, &bytes.Buffer{})

	rec := serve(h, http.MethodPut, "/api/v1/sites/1", "")
	assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
		t.Errorf("Allow = %q, want it to contain GET", allow)
	}

	rec = serve(h, http.MethodDelete, "/api/v1/sites", "")
	assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodPost) {
		t.Errorf("Allow = %q, want it to contain POST", allow)
	}

	rec = serve(h, http.MethodGet, "/api/v1/sites/1/extra", "")
	assertProblem(t, rec, http.StatusNotFound, CodeRouteNotFound)

	rec = serve(New(Deps{}), http.MethodGet, "/api/v1/sites", "")
	assertProblem(t, rec, http.StatusNotFound, CodeRouteNotFound)
}

// assertMapEqual compares decoded JSON objects key by key, so a missing key
// (omitted instead of null) is reported.
func assertMapEqual(t *testing.T, got, want map[string]any) {
	t.Helper()
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("key %q missing", k)
			continue
		}
		if fmt.Sprint(g) != fmt.Sprint(w) {
			t.Errorf("%s = %v, want %v", k, g, w)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected key %q", k)
		}
	}
}
