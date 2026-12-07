package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// fakeHistory is a HistoryRepository whose methods are set per test. It
// records the arguments of every call.
type fakeHistory struct {
	checks    func(siteID int64, from, to time.Time, p domain.Page) ([]domain.Check, error)
	incidents func(siteID int64, open *bool, p domain.Page) ([]domain.Incident, error)
	uptime    func(siteID int64, from, to, now time.Time) (domain.UptimeStats, error)

	mu            sync.Mutex
	checkCalls    []checksCall
	incidentCalls []incidentsCall
	uptimeCalls   []uptimeCall
}

type uptimeCall struct {
	siteID        int64
	from, to, now time.Time
}

type checksCall struct {
	siteID   int64
	from, to time.Time
	page     domain.Page
}

type incidentsCall struct {
	siteID int64
	open   *bool
	page   domain.Page
}

func (f *fakeHistory) ListChecks(_ context.Context, siteID int64, from, to time.Time, p domain.Page) ([]domain.Check, error) {
	f.mu.Lock()
	f.checkCalls = append(f.checkCalls, checksCall{siteID: siteID, from: from, to: to, page: p})
	f.mu.Unlock()
	if f.checks == nil {
		return nil, errors.New("unexpected ListChecks call")
	}
	return f.checks(siteID, from, to, p)
}

func (f *fakeHistory) ListIncidents(_ context.Context, siteID int64, open *bool, p domain.Page) ([]domain.Incident, error) {
	f.mu.Lock()
	f.incidentCalls = append(f.incidentCalls, incidentsCall{siteID: siteID, open: open, page: p})
	f.mu.Unlock()
	if f.incidents == nil {
		return nil, errors.New("unexpected ListIncidents call")
	}
	return f.incidents(siteID, open, p)
}

func (f *fakeHistory) Uptime(_ context.Context, siteID int64, from, to, now time.Time) (domain.UptimeStats, error) {
	f.mu.Lock()
	f.uptimeCalls = append(f.uptimeCalls, uptimeCall{siteID: siteID, from: from, to: to, now: now})
	f.mu.Unlock()
	if f.uptime == nil {
		return domain.UptimeStats{}, errors.New("unexpected Uptime call")
	}
	return f.uptime(siteID, from, to, now)
}

// calls returns the number of ListChecks + Uptime calls and of ListIncidents
// calls.
func (f *fakeHistory) calls() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.checkCalls) + len(f.uptimeCalls), len(f.incidentCalls)
}

// newHistoryHandler returns the API handler with only the history endpoints
// over repo and a fake clock at testNow; logs go to logs.
func newHistoryHandler(repo HistoryRepository, logs *bytes.Buffer) http.Handler {
	return New(Deps{
		History: repo,
		Clock:   clock.NewFake(testNow),
		Logger:  slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  testLimits,
	})
}

// historyKey is the (time, id) sort key of a history row.
type historyKey struct {
	t  time.Time
	id int64
}

// keysetPage applies the DESC keyset contract of the history repository to
// keys sorted DESC: rows strictly after p.After, at most p.Limit of them.
func keysetPage(keys []historyKey, p domain.Page) []historyKey {
	var out []historyKey
	for _, k := range keys {
		if p.After != nil {
			a := *p.After
			if !k.t.Before(a.T) && (!k.t.Equal(a.T) || k.id >= a.ID) {
				continue
			}
		}
		if len(out) == p.Limit {
			break
		}
		out = append(out, k)
	}
	return out
}

// descKeys returns n keys sorted DESC; every two keys share a time, so ids
// break the ties.
func descKeys(n int) []historyKey {
	keys := make([]historyKey, n)
	for i := range keys {
		keys[i] = historyKey{t: testNow.Add(-time.Duration(i/2) * time.Second), id: int64(n - i)}
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].t.Equal(keys[j].t) {
			return keys[i].t.After(keys[j].t)
		}
		return keys[i].id > keys[j].id
	})
	return keys
}

// followPages requests target and then every next_cursor, and returns the
// page sizes; it fails on a duplicate id.
func followPages(t *testing.T, h http.Handler, target string) []int {
	t.Helper()
	seen := map[int64]bool{}
	var sizes []int
	next := target
	for range 10 {
		rec := serve(h, http.MethodGet, next, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d (body %s)", next, rec.Code, rec.Body.String())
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
			return sizes
		}
		next = target + "&cursor=" + nc.(string)
	}
	t.Fatal("pagination did not terminate")
	return nil
}

// --- checks -----------------------------------------------------------------

// FR-24 AC1: from/to defaults and explicit values reach the repository in
// UTC; the site id comes from the path.
func TestListChecksRange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		query    string
		from, to time.Time
	}{
		{name: "defaults", query: "", from: testNow.Add(-24 * time.Hour), to: testNow},
		{
			name:  "both given, offset converted to UTC",
			query: "?from=2026-12-06T10:00:00%2B02:00&to=2026-12-06T09:30:00.5Z",
			from:  time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC),
			to:    time.Date(2026, 12, 6, 9, 30, 0, 500_000_000, time.UTC),
		},
		{
			name: "only from: to = now", query: "?from=2026-12-06T11:00:00Z",
			from: time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC), to: testNow,
		},
		{
			name: "only to: from = to - 24h", query: "?to=2026-12-01T00:00:00Z",
			from: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), to: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{checks: func(int64, time.Time, time.Time, domain.Page) ([]domain.Check, error) {
				return nil, nil
			}}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/checks"+tt.query, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			if len(repo.checkCalls) != 1 {
				t.Fatalf("ListChecks calls = %d, want 1", len(repo.checkCalls))
			}
			c := repo.checkCalls[0]
			if c.siteID != 42 {
				t.Errorf("site id = %d, want 42", c.siteID)
			}
			if !c.from.Equal(tt.from) || !c.to.Equal(tt.to) || c.from.Location() != time.UTC || c.to.Location() != time.UTC {
				t.Errorf("range = [%v, %v), want [%v, %v) in UTC", c.from, c.to, tt.from, tt.to)
			}
			if c.page.Limit != defaultLimit+1 || c.page.After != nil {
				t.Errorf("page = %+v, want limit %d and no cursor", c.page, defaultLimit+1)
			}
			m := decodeJSONBody(t, rec)
			if items, ok := m["items"].([]any); !ok || len(items) != 0 {
				t.Errorf("items = %#v, want []", m["items"])
			}
			if m["next_cursor"] != nil {
				t.Errorf("next_cursor = %v, want null", m["next_cursor"])
			}
		})
	}
}

// The check items follow SPEC §7.4.6, including nulls of a check without a
// response.
func TestListChecksResponseShape(t *testing.T) {
	t.Parallel()
	kind, timeout := domain.ErrorKindHTTPStatus, domain.ErrorKindTimeout
	rows := []domain.Check{
		{
			ID: 90211, SiteID: 42, CheckedAt: time.Date(2026, 12, 6, 12, 0, 1, 4_000_000, time.UTC),
			StatusCode: ptr(503), ResponseTimeMS: ptr(87), ErrorKind: &kind, Error: ptr("unexpected status 503"), Attempts: 2,
		},
		{
			ID: 90210, SiteID: 42, CheckedAt: time.Date(2026, 12, 6, 11, 59, 1, 0, time.UTC),
			ErrorKind: &timeout, Error: ptr("deadline exceeded"), Attempts: 1,
		},
	}
	repo := &fakeHistory{checks: func(int64, time.Time, time.Time, domain.Page) ([]domain.Check, error) { return rows, nil }}
	rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/checks?limit=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
	}
	got := decodeAny(t, decodeJSONBody(t, rec))
	want := parseAny(t, `{
	  "items": [
	    {
	      "id": 90211,
	      "checked_at": "2026-12-06T12:00:01.004Z",
	      "success": false,
	      "status_code": 503,
	      "response_time_ms": 87,
	      "error_kind": "http_status",
	      "error": "unexpected status 503",
	      "attempts": 2
	    }
	  ],
	  "next_cursor": "`+encodeCursor(cursorKey{Time: rows[0].CheckedAt, ID: 90211})+`"
	}`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("body =\n%v\nwant\n%v", got, want)
	}

	rec = serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/checks", "")
	items := decodeJSONBody(t, rec)["items"].([]any)
	second := items[1].(map[string]any)
	for _, k := range []string{"status_code", "response_time_ms"} {
		if v, ok := second[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %t), want null", k, v, ok)
		}
	}
}

// SPEC §7.3: the cursor of a page names its last check, and passing it back
// reaches the repository as After with the same time and id.
func TestListChecksCursorRoundTrip(t *testing.T) {
	t.Parallel()
	last := domain.Check{ID: 7, CheckedAt: time.Date(2026, 12, 6, 11, 0, 0, 123456000, time.UTC), Attempts: 1}
	repo := &fakeHistory{checks: func(_ int64, _, _ time.Time, p domain.Page) ([]domain.Check, error) {
		if p.After == nil {
			return []domain.Check{{ID: 9, CheckedAt: testNow, Attempts: 1}, last, {ID: 5, CheckedAt: last.CheckedAt, Attempts: 1}}, nil
		}
		return nil, nil
	}}
	h := newHistoryHandler(repo, &bytes.Buffer{})
	rec := serve(h, http.MethodGet, "/api/v1/sites/1/checks?limit=2", "")
	ids, nc := itemIDs(t, rec)
	if fmt.Sprint(ids) != "[9 7]" || nc == nil {
		t.Fatalf("first page ids = %v, next_cursor = %v; want [9 7] and a cursor", ids, nc)
	}
	rec = serve(h, http.MethodGet, "/api/v1/sites/1/checks?limit=2&cursor="+url.QueryEscape(nc.(string)), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second page status = %d (body %s)", rec.Code, rec.Body.String())
	}
	after := repo.checkCalls[1].page.After
	if after == nil || after.ID != 7 || !after.T.Equal(last.CheckedAt) {
		t.Errorf("After = %+v, want {ID:7 T:%v}", after, last.CheckedAt)
	}
}

// FR-24 AC2: 250 checks with limit=100 → pages of 100, 100, 50 following
// next_cursor, no duplicates, ties on checked_at split by id.
func TestListChecksFollowsCursor(t *testing.T) {
	t.Parallel()
	keys := descKeys(250)
	repo := &fakeHistory{checks: func(siteID int64, _, _ time.Time, p domain.Page) ([]domain.Check, error) {
		var out []domain.Check
		for _, k := range keysetPage(keys, p) {
			out = append(out, domain.Check{ID: k.id, SiteID: siteID, CheckedAt: k.t, Success: true, Attempts: 1})
		}
		return out, nil
	}}
	sizes := followPages(t, newHistoryHandler(repo, &bytes.Buffer{}), "/api/v1/sites/1/checks?limit=100")
	if fmt.Sprint(sizes) != "[100 100 50]" {
		t.Errorf("page sizes = %v, want [100 100 50]", sizes)
	}
}

// FR-24 AC1, SPEC §7.3: bad query parameters never reach the repository.
func TestListChecksQueryErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		wantCode string
	}{
		{query: "?from=2026-12-06T12:00:00Z&to=2026-12-06T12:00:00Z", wantCode: CodeInvalidQueryParam},
		{query: "?from=2026-12-06T12:00:01Z&to=2026-12-06T12:00:00Z", wantCode: CodeInvalidQueryParam},
		{query: "?from=2026-12-07T00:00:00Z", wantCode: CodeInvalidQueryParam}, // after the default to = now
		{query: "?from=yesterday", wantCode: CodeInvalidQueryParam},
		{query: "?to=2026-12-06T12:00:00", wantCode: CodeInvalidQueryParam}, // no offset
		{query: "?from=2026-12-06T10:00:00Z&from=2026-12-06T11:00:00Z", wantCode: CodeInvalidQueryParam},
		{query: "?limit=0", wantCode: CodeInvalidQueryParam},
		{query: "?limit=201", wantCode: CodeInvalidQueryParam},
		{query: "?limit=x", wantCode: CodeInvalidQueryParam},
		{query: "?cursor=garbage!", wantCode: CodeInvalidCursor},
		{query: "?cursor=" + encodeCursor(cursorKey{ID: 3}), wantCode: CodeInvalidCursor}, // id-only key
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/1/checks"+tt.query, "")
			assertProblem(t, rec, http.StatusBadRequest, tt.wantCode)
			if n, _ := repo.calls(); n != 0 {
				t.Errorf("ListChecks called %d times, want 0", n)
			}
		})
	}
}

// --- incidents --------------------------------------------------------------

// FR-26 AC1: the open filter reaches the repository; other values are 400.
func TestListIncidentsOpenFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query string
		want  string
	}{
		{query: "", want: "<nil>"},
		{query: "?open=true", want: "true"},
		{query: "?open=false", want: "false"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{incidents: func(int64, *bool, domain.Page) ([]domain.Incident, error) { return nil, nil }}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/incidents"+tt.query, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
			}
			c := repo.incidentCalls[0]
			if c.siteID != 42 || deref(c.open) != tt.want || c.page.Limit != defaultLimit+1 || c.page.After != nil {
				t.Errorf("call = {site %d open %s page %+v}, want {42 %s limit %d}",
					c.siteID, deref(c.open), c.page, tt.want, defaultLimit+1)
			}
		})
	}
}

// FR-26 AC2, SPEC §7.4.8: a resolved incident of 08:12:00 → 08:15:02 has
// duration_seconds 182; an open one has null resolved_at, duration and
// close_reason. A fractional duration is rounded down.
func TestListIncidentsResponseShape(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 12, 6, 8, 12, 0, 0, time.UTC)
	resolved := time.Date(2026, 12, 6, 8, 15, 2, 0, time.UTC)
	rows := []domain.Incident{
		{ID: 8, SiteID: 42, StartedAt: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC), Cause: "timeout: deadline exceeded"},
		{
			ID: 7, SiteID: 42, StartedAt: started, ResolvedAt: &resolved,
			Cause: "http_status: unexpected status 503", CloseReason: ptr(domain.CloseReasonRecovered),
		},
		{
			ID: 6, SiteID: 42, StartedAt: started.Add(-time.Hour), ResolvedAt: ptr(started.Add(-time.Hour + 1999*time.Millisecond)),
			Cause: "dns: no such host", CloseReason: ptr(domain.CloseReasonPaused),
		},
	}
	repo := &fakeHistory{incidents: func(int64, *bool, domain.Page) ([]domain.Incident, error) { return rows, nil }}
	rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/incidents", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
	}
	got := decodeAny(t, decodeJSONBody(t, rec))
	want := parseAny(t, `{
	  "items": [
	    {
	      "id": 8, "site_id": 42, "started_at": "2026-12-06T09:00:00.000Z", "resolved_at": null,
	      "duration_seconds": null, "cause": "timeout: deadline exceeded", "close_reason": null
	    },
	    {
	      "id": 7,
	      "site_id": 42,
	      "started_at": "2026-12-06T08:12:00.000Z",
	      "resolved_at": "2026-12-06T08:15:02.000Z",
	      "duration_seconds": 182,
	      "cause": "http_status: unexpected status 503",
	      "close_reason": "recovered"
	    },
	    {
	      "id": 6, "site_id": 42, "started_at": "2026-12-06T07:12:00.000Z", "resolved_at": "2026-12-06T07:12:01.999Z",
	      "duration_seconds": 1, "cause": "dns: no such host", "close_reason": "paused"
	    }
	  ],
	  "next_cursor": null
	}`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("body =\n%v\nwant\n%v", got, want)
	}
}

// FR-26 AC3: 7 incidents with limit=3 → pages of 3, 3, 1, no duplicates,
// last next_cursor null; the cursor carries started_at and id.
func TestListIncidentsFollowsCursor(t *testing.T) {
	t.Parallel()
	keys := descKeys(7)
	repo := &fakeHistory{incidents: func(siteID int64, _ *bool, p domain.Page) ([]domain.Incident, error) {
		var out []domain.Incident
		for _, k := range keysetPage(keys, p) {
			out = append(out, domain.Incident{ID: k.id, SiteID: siteID, StartedAt: k.t, Cause: "other: x"})
		}
		return out, nil
	}}
	sizes := followPages(t, newHistoryHandler(repo, &bytes.Buffer{}), "/api/v1/sites/1/incidents?limit=3")
	if fmt.Sprint(sizes) != "[3 3 1]" {
		t.Errorf("page sizes = %v, want [3 3 1]", sizes)
	}
	after := repo.incidentCalls[1].page.After
	if after == nil || after.ID != keys[2].id || !after.T.Equal(keys[2].t) {
		t.Errorf("second page After = %+v, want {ID:%d T:%v}", after, keys[2].id, keys[2].t)
	}
}

// FR-26 AC1, SPEC §7.3: bad query parameters never reach the repository.
func TestListIncidentsQueryErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		wantCode string
	}{
		{query: "?open=yes", wantCode: CodeInvalidQueryParam},
		{query: "?open=TRUE", wantCode: CodeInvalidQueryParam},
		{query: "?open=", wantCode: CodeInvalidQueryParam},
		{query: "?open=true&open=false", wantCode: CodeInvalidQueryParam},
		{query: "?limit=-1", wantCode: CodeInvalidQueryParam},
		{query: "?cursor=" + encodeCursor(cursorKey{ID: 3}), wantCode: CodeInvalidCursor},
		{query: "?cursor=e30", wantCode: CodeInvalidCursor}, // {}
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/1/incidents"+tt.query, "")
			assertProblem(t, rec, http.StatusBadRequest, tt.wantCode)
			if _, n := repo.calls(); n != 0 {
				t.Errorf("ListIncidents called %d times, want 0", n)
			}
		})
	}
}

// --- shared -----------------------------------------------------------------

// Every history endpoint: invalid id → 400 invalid_path_param, missing site → 404
// site_not_found, repository failure → 500 without leaking it.
func TestHistoryErrors(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"checks", "incidents", "uptime"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			failWith := func(err error) *fakeHistory {
				return &fakeHistory{
					checks:    func(int64, time.Time, time.Time, domain.Page) ([]domain.Check, error) { return nil, err },
					incidents: func(int64, *bool, domain.Page) ([]domain.Incident, error) { return nil, err },
					uptime: func(int64, time.Time, time.Time, time.Time) (domain.UptimeStats, error) {
						return domain.UptimeStats{}, err
					},
				}
			}

			for _, id := range []string{"0", "-1", "abc", "9223372036854775808"} {
				repo := failWith(nil)
				rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/"+id+"/"+path, "")
				assertProblem(t, rec, http.StatusBadRequest, CodeInvalidPathParam)
				if c, i := repo.calls(); c+i != 0 {
					t.Errorf("id %s: repository called", id)
				}
			}

			wrapped := fmt.Errorf("list: %w", domain.ErrNotFound)
			rec := serve(newHistoryHandler(failWith(wrapped), &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/77/"+path, "")
			m := assertProblem(t, rec, http.StatusNotFound, CodeSiteNotFound)
			if m["detail"] != "Site 77 does not exist." {
				t.Errorf("detail = %v", m["detail"])
			}

			var logs bytes.Buffer
			rec = serve(newHistoryHandler(failWith(errDB), &logs), http.MethodGet, "/api/v1/sites/1/"+path, "")
			assertInternalError(t, rec, &logs)
		})
	}
}

// Without a HistoryRepository the history paths are not routed; with one,
// other methods are 405 with an Allow header.
func TestHistoryRouting(t *testing.T) {
	t.Parallel()
	noHistory := New(Deps{Sites: &fakeSites{}, Clock: clock.NewFake(testNow), Limits: testLimits})
	for _, path := range []string{"/api/v1/sites/1/checks", "/api/v1/sites/1/incidents", "/api/v1/sites/1/uptime"} {
		assertProblem(t, serve(noHistory, http.MethodGet, path, ""), http.StatusNotFound, CodeRouteNotFound)

		rec := serve(newHistoryHandler(&fakeHistory{}, &bytes.Buffer{}), http.MethodPost, path, "{}")
		assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
		if allow := rec.Header().Get("Allow"); allow == "" {
			t.Errorf("%s: Allow header missing", path)
		}
	}
}
