package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/notify"
	"github.com/sergeosn/upwatch/internal/scheduler"
)

var _ scheduler.ResultProcessor = (*Processor)(nil)

// fakeStore is a ResultStore that hands a fixed site to eval, the way the
// Postgres store does inside its transaction.
type fakeStore struct {
	site        *domain.Site // nil = site missing or disabled
	transitions int          // passed to eval as transitionsInWindow
	err         error        // returned instead of calling eval

	calls       int
	gotResult   domain.CheckResult
	gotWindow   time.Duration
	gotDecision Decision
	gotMessage  string
}

func (s *fakeStore) RecordResult(_ context.Context, r domain.CheckResult, flapWindow time.Duration,
	eval func(site domain.Site, transitionsInWindow int) (Decision, string),
) (bool, error) {
	s.calls++
	s.gotResult = r
	s.gotWindow = flapWindow
	if s.err != nil {
		return false, s.err
	}
	if s.site == nil {
		return false, nil
	}
	s.gotDecision, s.gotMessage = eval(*s.site, s.transitions)
	return true, nil
}

// fakeRenderer records Render calls and returns "<kind> message", or err.
type fakeRenderer struct {
	err   error
	calls []renderCall
}

type renderCall struct {
	kind domain.NotificationKind
	data notify.MessageData
}

func (f *fakeRenderer) render(kind domain.NotificationKind, d notify.MessageData) (string, error) {
	f.calls = append(f.calls, renderCall{kind: kind, data: d})
	if f.err != nil {
		return "", f.err
	}
	return string(kind) + " message", nil
}

func newTestProcessor(t *testing.T, store ResultStore) (*Processor, *bytes.Buffer) {
	t.Helper()
	return newTestProcessorWith(t, store, Policy{FailureThreshold: 3, RecoveryThreshold: 2}, (&fakeRenderer{}).render)
}

func newTestProcessorWith(t *testing.T, store ResultStore, policy Policy, render RenderFunc) (*Processor, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	p, err := NewProcessor(ProcessorConfig{
		Store:  store,
		Policy: policy,
		Render: render,
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatalf("NewProcessor: %v", err)
	}
	return p, &logs
}

func logLines(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// findLog returns the only log line with the given level and message.
func findLog(t *testing.T, lines []map[string]any, level, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, l := range lines {
		if l["level"] == level && l["msg"] == msg {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly 1 %s %q log line, got %d in %v", level, msg, len(found), lines)
	}
	return found[0]
}

func assertAttrs(t *testing.T, line map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		got, ok := line[k]
		if !ok {
			t.Errorf("log line %v: missing %q", line, k)
			continue
		}
		if !reflect.DeepEqual(got, v) {
			t.Errorf("log line attr %q = %#v, want %#v", k, got, v)
		}
	}
}

func TestProcessorProcess(t *testing.T) {
	t.Parallel()

	streak := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	changed := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 6, 10, 0, 0, 123000, time.UTC)

	fail := domain.CheckResult{
		SiteID: 7, CheckedAt: now, StatusCode: 500, ResponseTime: 1500 * time.Millisecond,
		ErrorKind: domain.ErrorKindHTTPStatus, Error: "500 Internal Server Error", Attempts: 1,
	}
	timeout := domain.CheckResult{
		SiteID: 7, CheckedAt: now, ResponseTime: -1,
		ErrorKind: domain.ErrorKindTimeout, Error: "timeout", Attempts: 1,
	}
	ok := domain.CheckResult{
		SiteID: 7, CheckedAt: now, Success: true, StatusCode: 200, ResponseTime: 42 * time.Millisecond, Attempts: 1,
	}

	tests := []struct {
		name       string
		site       domain.Site
		result     domain.CheckResult
		want       Decision
		wantMsg    string
		wantCheck  map[string]any
		transition map[string]any // nil = no INFO line expected
	}{
		{
			name: "up site third failure transitions to down",
			site: domain.Site{
				ID: 7, Name: "example", Enabled: true, Status: domain.StatusUp,
				ConsecutiveFailures: 2, StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 3,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition: &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
				OpenIncident: &IncidentOpen{
					StartedAt: streak, Cause: "http_status: 500 Internal Server Error",
				},
				Notification: kindPtr(domain.NotificationDown),
			},
			wantMsg: "down message",
			wantCheck: map[string]any{
				"site_id": float64(7), "success": false, "status_code": float64(500),
				"response_time_ms": float64(1500), "error_kind": "http_status",
			},
			transition: map[string]any{"site_id": float64(7), "from": "up", "to": "down"},
		},
		{
			name: "down site first success keeps status",
			site: domain.Site{
				ID: 7, Enabled: true, Status: domain.StatusDown, Flapping: true,
				ConsecutiveFailures: 5, StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{Next: SiteState{
				Status: domain.StatusDown, ConsecutiveSuccesses: 1, Flapping: true,
				StreakStartedAt: &now, StatusChangedAt: &changed,
			}},
			wantCheck: map[string]any{
				"site_id": float64(7), "success": true, "status_code": float64(200),
				"response_time_ms": float64(42), "error_kind": "",
			},
		},
		{
			name:   "unknown site first failure, response time not measured",
			site:   domain.Site{ID: 7, Enabled: true, Status: domain.StatusUnknown},
			result: timeout,
			want: Decision{Next: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 1, StreakStartedAt: &now,
			}},
			wantCheck: map[string]any{
				"site_id": float64(7), "success": false, "status_code": float64(0),
				"response_time_ms": nil, "error_kind": "timeout",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{site: &tt.site, transitions: 4}
			p, logs := newTestProcessor(t, store)

			if err := p.Process(context.Background(), tt.result); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if store.calls != 1 {
				t.Fatalf("RecordResult calls = %d, want 1", store.calls)
			}
			if !reflect.DeepEqual(store.gotResult, tt.result) {
				t.Errorf("RecordResult result = %+v, want %+v", store.gotResult, tt.result)
			}
			if store.gotWindow != 0 {
				t.Errorf("flapWindow = %v, want 0 with flap detection off", store.gotWindow)
			}
			if !reflect.DeepEqual(store.gotDecision, tt.want) {
				t.Errorf("decision = %+v, want %+v", store.gotDecision, tt.want)
			}
			if store.gotMessage != tt.wantMsg {
				t.Errorf("message = %q, want %q", store.gotMessage, tt.wantMsg)
			}

			lines := logLines(t, logs)
			assertAttrs(t, findLog(t, lines, "DEBUG", "check result"), tt.wantCheck)
			if tt.transition == nil {
				for _, l := range lines {
					if l["level"] == "INFO" {
						t.Errorf("unexpected INFO line without transition: %v", l)
					}
				}
				return
			}
			assertAttrs(t, findLog(t, lines, "INFO", "status changed"), tt.transition)
		})
	}
}

func TestProcessorProcessDiscarded(t *testing.T) {
	t.Parallel()

	store := &fakeStore{} // site missing or disabled
	p, logs := newTestProcessor(t, store)

	r := domain.CheckResult{SiteID: 9, CheckedAt: time.Now().UTC(), Success: true, StatusCode: 200}
	if err := p.Process(context.Background(), r); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if store.calls != 1 {
		t.Fatalf("RecordResult calls = %d, want 1", store.calls)
	}

	lines := logLines(t, logs)
	assertAttrs(t, findLog(t, lines, "DEBUG", "result discarded"), map[string]any{"site_id": float64(9)})
	if len(lines) != 1 {
		t.Errorf("want only the discard line, got %v", lines)
	}
}

func TestProcessorProcessStoreError(t *testing.T) {
	t.Parallel()

	storeErr := errors.New("connection reset")
	store := &fakeStore{err: storeErr}
	p, logs := newTestProcessor(t, store)

	err := p.Process(context.Background(), domain.CheckResult{SiteID: 3, CheckedAt: time.Now().UTC()})
	if !errors.Is(err, storeErr) {
		t.Fatalf("Process error = %v, want wrapping %v", err, storeErr)
	}

	lines := logLines(t, logs)
	assertAttrs(t, findLog(t, lines, "ERROR", "recording check result failed"),
		map[string]any{"site_id": float64(3), "error": "connection reset"})
	if len(lines) != 1 {
		t.Errorf("want only the error line, got %v", lines)
	}
}

func TestNewProcessor(t *testing.T) {
	t.Parallel()

	valid := Policy{FailureThreshold: 1, RecoveryThreshold: 1}
	render := (&fakeRenderer{}).render
	tests := []struct {
		name    string
		cfg     ProcessorConfig
		wantErr string
	}{
		{name: "valid without logger", cfg: ProcessorConfig{Store: &fakeStore{}, Policy: valid, Render: render}},
		{name: "missing store", cfg: ProcessorConfig{Policy: valid, Render: render}, wantErr: "result store"},
		{name: "missing renderer", cfg: ProcessorConfig{Store: &fakeStore{}, Policy: valid}, wantErr: "renderer"},
		{
			name: "flap detection on",
			cfg: ProcessorConfig{Store: &fakeStore{}, Render: render, Policy: Policy{
				FailureThreshold: 1, RecoveryThreshold: 1, FlapThreshold: 2, FlapWindow: time.Minute,
			}},
		},
		{
			name: "flap threshold without window",
			cfg: ProcessorConfig{Store: &fakeStore{}, Render: render, Policy: Policy{
				FailureThreshold: 1, RecoveryThreshold: 1, FlapThreshold: 2,
			}},
			wantErr: "flap detection",
		},
		{
			name: "negative flap threshold",
			cfg: ProcessorConfig{Store: &fakeStore{}, Render: render, Policy: Policy{
				FailureThreshold: 1, RecoveryThreshold: 1, FlapThreshold: -1,
			}},
			wantErr: "flap detection",
		},
		{
			name:    "zero failure threshold",
			cfg:     ProcessorConfig{Store: &fakeStore{}, Policy: Policy{RecoveryThreshold: 1}, Render: render},
			wantErr: "thresholds",
		},
		{
			name:    "zero recovery threshold",
			cfg:     ProcessorConfig{Store: &fakeStore{}, Policy: Policy{FailureThreshold: 1}, Render: render},
			wantErr: "thresholds",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := NewProcessor(tt.cfg)
			if tt.wantErr == "" {
				if err != nil || p == nil {
					t.Fatalf("NewProcessor = %v, %v; want processor", p, err)
				}
				// The default logger must be usable.
				if err := p.Process(context.Background(), domain.CheckResult{SiteID: 1}); err != nil {
					t.Fatalf("Process: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewProcessor error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// FR-19: the processor renders the decided notification inside the store's
// transaction from the site, the result and the decision (SPEC §9.3).
func TestProcessorRendersNotification(t *testing.T) {
	t.Parallel()

	failStart := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	incidentStart := time.Date(2026, 12, 6, 8, 58, 0, 0, time.UTC)
	changed := time.Date(2026, 12, 6, 9, 2, 0, 0, time.UTC)
	okStart := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	window := 30 * time.Minute

	fail := domain.CheckResult{
		SiteID: 7, CheckedAt: now, StatusCode: 503, ResponseTime: time.Second,
		ErrorKind: domain.ErrorKindHTTPStatus, Error: "503 Service Unavailable", Attempts: 1,
	}
	ok := domain.CheckResult{SiteID: 7, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
	base := domain.Site{ID: 7, Name: "Example", URL: "https://example.com/health", Enabled: true}

	tests := []struct {
		name        string
		policy      Policy
		site        func(domain.Site) domain.Site
		result      domain.CheckResult
		transitions int
		wantWindow  time.Duration
		wantKind    domain.NotificationKind
		wantData    notify.MessageData
	}{
		{
			name:   "down",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 2},
			site: func(s domain.Site) domain.Site {
				s.Status, s.ConsecutiveFailures, s.StreakStartedAt = domain.StatusUp, 2, &failStart
				return s
			},
			result:   fail,
			wantKind: domain.NotificationDown,
			wantData: notify.MessageData{
				Name: "Example", URL: "https://example.com/health", StartedAt: failStart,
				ErrorKind: domain.ErrorKindHTTPStatus, Error: "503 Service Unavailable",
				ConsecutiveFailures: 3, Transitions: 1, Status: domain.StatusDown,
			},
		},
		{
			name:   "up uses the open incident's start",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 2},
			site: func(s domain.Site) domain.Site {
				s.Status, s.ConsecutiveSuccesses, s.StreakStartedAt = domain.StatusDown, 1, &okStart
				s.StatusChangedAt, s.OpenIncidentStartedAt = &changed, &incidentStart
				return s
			},
			result:   ok,
			wantKind: domain.NotificationUp,
			wantData: notify.MessageData{
				Name: "Example", URL: "https://example.com/health",
				StartedAt: incidentStart, ResolvedAt: okStart, Transitions: 1, Status: domain.StatusUp,
			},
		},
		{
			name:   "up without an open incident has zero downtime",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 2},
			site: func(s domain.Site) domain.Site {
				s.Status, s.ConsecutiveSuccesses, s.StreakStartedAt = domain.StatusDown, 1, &okStart
				return s
			},
			result:   ok,
			wantKind: domain.NotificationUp,
			wantData: notify.MessageData{
				Name: "Example", URL: "https://example.com/health",
				StartedAt: okStart, ResolvedAt: okStart, Transitions: 1, Status: domain.StatusUp,
			},
		},
		{
			name:   "flapping_start counts this transition",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 2, FlapThreshold: 4, FlapWindow: window},
			site: func(s domain.Site) domain.Site {
				s.Status, s.ConsecutiveSuccesses, s.StreakStartedAt = domain.StatusDown, 1, &okStart
				s.OpenIncidentStartedAt = &incidentStart
				return s
			},
			result:      ok,
			transitions: 3,
			wantWindow:  window,
			wantKind:    domain.NotificationFlappingStart,
			wantData: notify.MessageData{
				Name: "Example", URL: "https://example.com/health",
				StartedAt: incidentStart, ResolvedAt: okStart,
				Transitions: 4, FlapWindow: window, Status: domain.StatusUp,
			},
		},
		{
			name:   "flapping_end reports the current status",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 2, FlapThreshold: 4, FlapWindow: window},
			site: func(s domain.Site) domain.Site {
				s.Status, s.ConsecutiveFailures, s.Flapping = domain.StatusDown, 5, true
				s.StreakStartedAt, s.StatusChangedAt = &failStart, &changed
				return s
			},
			result:     fail,
			wantWindow: window,
			wantKind:   domain.NotificationFlappingEnd,
			wantData: notify.MessageData{
				Name: "Example", URL: "https://example.com/health",
				ErrorKind: domain.ErrorKindHTTPStatus, Error: "503 Service Unavailable",
				ConsecutiveFailures: 6, Transitions: 1, FlapWindow: window, Status: domain.StatusDown,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			site := tt.site(base)
			store := &fakeStore{site: &site, transitions: tt.transitions}
			r := &fakeRenderer{}
			p, _ := newTestProcessorWith(t, store, tt.policy, r.render)

			if err := p.Process(context.Background(), tt.result); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if store.gotWindow != tt.wantWindow {
				t.Errorf("flapWindow = %v, want %v", store.gotWindow, tt.wantWindow)
			}
			if len(r.calls) != 1 {
				t.Fatalf("Render calls = %d, want 1", len(r.calls))
			}
			if r.calls[0].kind != tt.wantKind {
				t.Errorf("Render kind = %s, want %s", r.calls[0].kind, tt.wantKind)
			}
			if !reflect.DeepEqual(r.calls[0].data, tt.wantData) {
				t.Errorf("Render data = %+v, want %+v", r.calls[0].data, tt.wantData)
			}
			if want := string(tt.wantKind) + " message"; store.gotMessage != want {
				t.Errorf("message = %q, want %q", store.gotMessage, want)
			}
		})
	}
}

// A check without a notification does not call the renderer.
func TestProcessorSkipsRenderWithoutNotification(t *testing.T) {
	t.Parallel()

	site := domain.Site{ID: 7, Enabled: true, Status: domain.StatusUnknown}
	store := &fakeStore{site: &site}
	r := &fakeRenderer{}
	p, _ := newTestProcessorWith(t, store, Policy{FailureThreshold: 3, RecoveryThreshold: 2}, r.render)

	ok := domain.CheckResult{SiteID: 7, CheckedAt: time.Now().UTC(), Success: true, StatusCode: 200}
	if err := p.Process(context.Background(), ok); err != nil { // unknown → up: no notification
		t.Fatalf("Process: %v", err)
	}
	if len(r.calls) != 0 || store.gotMessage != "" {
		t.Errorf("Render calls = %d, message = %q; want none", len(r.calls), store.gotMessage)
	}
}

// A render error hands the store an empty message (which rolls back) and is
// returned and logged.
func TestProcessorRenderError(t *testing.T) {
	t.Parallel()

	streak := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	site := domain.Site{
		ID: 7, Enabled: true, Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &streak,
	}
	store := &fakeStore{site: &site}
	renderErr := errors.New("template broke")
	r := &fakeRenderer{err: renderErr}
	p, logs := newTestProcessorWith(t, store, Policy{FailureThreshold: 3, RecoveryThreshold: 2}, r.render)

	fail := domain.CheckResult{
		SiteID: 7, CheckedAt: streak.Add(2 * time.Minute), ResponseTime: -1,
		ErrorKind: domain.ErrorKindTimeout, Error: "timeout", Attempts: 1,
	}
	err := p.Process(context.Background(), fail)
	if !errors.Is(err, renderErr) {
		t.Fatalf("Process error = %v, want wrapping %v", err, renderErr)
	}
	if store.gotMessage != "" {
		t.Errorf("message = %q, want empty so the store rolls back", store.gotMessage)
	}
	lines := logLines(t, logs)
	line := findLog(t, lines, "ERROR", "recording check result failed")
	if msg, _ := line["error"].(string); !strings.Contains(msg, "render down notification") {
		t.Errorf("error attr = %q, want the render failure", msg)
	}
	for _, l := range lines {
		if l["level"] == "INFO" {
			t.Errorf("unexpected INFO line after a failed render: %v", l)
		}
	}
}
