//go:build e2e

package e2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/config"
)

// e2eAPIToken is the API_TOKEN of the auth scenario: 32 characters, the
// shortest accepted value (FR-29 AC2).
const e2eAPIToken = "e2e-api-token-0123456789abcdefgh" //nolint:gosec // G101: fake token for tests.

// rawResponse is what get returns: the status code, headers and body.
type rawResponse struct {
	Code   int
	Header http.Header
	Body   string
}

// get sends GET path to the service with the given Authorization header
// (none when empty) and returns the response.
func (c *apiClient) get(path, authorization string) rawResponse {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		c.t.Fatalf("build GET %s: %v", path, err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("GET %s: read body: %v", path, err)
	}
	return rawResponse{Code: resp.StatusCode, Header: resp.Header, Body: string(b)}
}

// metricLines returns the sample lines of a /metrics scrape whose name
// starts with prefix, keyed by name and labels.
func metricLines(t *testing.T, scrape, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for line := range strings.Lines(scrape) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			t.Fatalf("malformed metric line %q", line)
		}
		out[line[:i]] = line[i+1:]
	}
	return out
}

// E2E-2 Stage 4 part (SPEC §13.3), FR-28: after the outage scenario
// (target → 500, later → 200) /metrics counts exactly one transition to down.
// Two transitions reach up: unknown → up (a transition without a
// notification, FR-19 AC1) and the recovery down → up.
func TestE2E2Stage4Metrics(t *testing.T) {
	svc := startApp(t, nil)
	tg := newTarget(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitStatus(t, svc, s.ID, "up")

	tg.SetStatus(http.StatusInternalServerError)
	waitStatus(t, svc, s.ID, "down")
	tg.SetStatus(http.StatusOK)
	waitStatus(t, svc, s.ID, "up")

	resp := svc.api.get("/metrics", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200: %s", resp.Code, resp.Body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("GET /metrics Content-Type = %q, want Prometheus text format", ct)
	}
	got := metricLines(t, resp.Body, "upwatch_state_transitions_total")
	want := map[string]string{
		`upwatch_state_transitions_total{to="down"}`: "1",
		`upwatch_state_transitions_total{to="up"}`:   "2",
	}
	for series, v := range want {
		if got[series] != v {
			t.Errorf("%s = %q, want %s (scrape lines: %v)", series, got[series], v, got)
		}
	}
	if site := metricLines(t, resp.Body, "upwatch_site_up{"); len(site) != 1 {
		t.Errorf("upwatch_site_up series = %v, want exactly one for site %d", site, s.ID)
	}
}

// FR-29 AC1, FR-27 AC3: with API_TOKEN set, /api/v1 answers 401 with
// "WWW-Authenticate: Bearer" to a missing or wrong token and 200 to the
// right one; /healthz, /readyz and /metrics stay open.
func TestE2EAPIAuth(t *testing.T) {
	svc := startApp(t, func(c *config.Config) { c.APIToken = e2eAPIToken })
	const sites = "/api/v1/sites"

	for name, auth := range map[string]string{
		"missing":      "",
		"wrong token":  "Bearer " + strings.Repeat("x", len(e2eAPIToken)),
		"wrong scheme": "Basic " + e2eAPIToken,
	} {
		resp := svc.api.get(sites, auth)
		if resp.Code != http.StatusUnauthorized {
			t.Errorf("%s: GET %s = %d, want 401: %s", name, sites, resp.Code, resp.Body)
			continue
		}
		if h := resp.Header.Get("WWW-Authenticate"); h != "Bearer" {
			t.Errorf("%s: WWW-Authenticate = %q, want Bearer", name, h)
		}
		var p problemBody
		svc.api.decodeJSON([]byte(resp.Body), &p)
		if p.Code != "unauthorized" {
			t.Errorf("%s: problem code = %q, want unauthorized", name, p.Code)
		}
		if strings.Contains(resp.Body, e2eAPIToken) {
			t.Errorf("%s: problem body contains the API token", name)
		}
	}

	if resp := svc.api.get(sites, "Bearer "+e2eAPIToken); resp.Code != http.StatusOK {
		t.Errorf("GET %s with the right token = %d, want 200: %s", sites, resp.Code, resp.Body)
	}

	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		// /readyz turns 200 once startup has finished; the started hook may
		// fire a moment earlier.
		waitFor(t, 5*time.Second, func() bool { return svc.api.get(path, "").Code == http.StatusOK })
	}

	if strings.Contains(svc.logs.String(), e2eAPIToken) {
		t.Error("service logs contain the API token")
	}
}
