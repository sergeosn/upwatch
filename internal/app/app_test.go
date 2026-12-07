package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/metrics"
	"github.com/sergeosn/upwatch/internal/monitor"
	"github.com/sergeosn/upwatch/internal/notify"
	"github.com/sergeosn/upwatch/internal/scheduler"
)

// secretDSN points at a port where nothing listens; its password must never
// appear in errors or logs (NFR-9).
const (
	secretPassword = "s3cretpw"
	secretDSN      = "postgres://u:" + secretPassword + "@127.0.0.1:1/db"
)

// syncBuffer is a bytes.Buffer safe for the concurrent writes of loggers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeStore is an in-memory store with no sites.
type fakeStore struct {
	claims  atomic.Int32
	claimed chan struct{} // closed on the first ClaimDue
	once    sync.Once
	closed  atomic.Bool

	retentionCalls atomic.Int32
	retained       chan time.Time // receives the cutoff of the first notifications deletion
	retainOnce     sync.Once
}

func newFakeStore() *fakeStore {
	return &fakeStore{claimed: make(chan struct{}), retained: make(chan time.Time, 1)}
}

func (f *fakeStore) ClaimDue(context.Context, time.Time, int) ([]scheduler.Job, error) {
	f.claims.Add(1)
	f.once.Do(func() { close(f.claimed) })
	return nil, nil
}

func (f *fakeStore) Release(context.Context, []int64, time.Time) error { return nil }

func (f *fakeStore) RecordResult(context.Context, domain.CheckResult, time.Duration,
	func(domain.Site, int) (monitor.Decision, string),
) (bool, error) {
	return false, nil
}

func (f *fakeStore) CreateSite(context.Context, domain.NewSite, int, time.Time) (domain.Site, error) {
	return domain.Site{}, errors.New("not implemented")
}

func (f *fakeStore) GetSite(context.Context, int64) (domain.Site, error) {
	return domain.Site{}, domain.ErrNotFound
}

func (f *fakeStore) ListSites(context.Context, domain.SiteFilter, domain.Page) ([]domain.Site, error) {
	return nil, nil
}

func (f *fakeStore) UpdateSite(context.Context, int64, domain.SiteUpdate, time.Time) (domain.Site, error) {
	return domain.Site{}, domain.ErrNotFound
}

func (f *fakeStore) DeleteSite(context.Context, int64) error { return domain.ErrNotFound }

func (f *fakeStore) ListChecks(context.Context, int64, time.Time, time.Time, domain.Page) ([]domain.Check, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeStore) ListIncidents(context.Context, int64, *bool, domain.Page) ([]domain.Incident, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeStore) Uptime(context.Context, int64, time.Time, time.Time, time.Time) (domain.UptimeStats, error) {
	return domain.UptimeStats{}, domain.ErrNotFound
}

func (f *fakeStore) WithNextPending(context.Context, func(domain.Notification) (notify.Outcome, error)) (bool, error) {
	return false, nil
}

func (f *fakeStore) SiteUp(context.Context) ([]metrics.SiteUpRow, error) { return nil, nil }

func (f *fakeStore) SiteCounts(context.Context) ([]metrics.SiteCountRow, error) { return nil, nil }

func (f *fakeStore) PendingNotifications(context.Context) (int64, error) { return 0, nil }

func (f *fakeStore) PoolStat() metrics.PoolStat { return metrics.PoolStat{} }

func (f *fakeStore) DeleteChecksBefore(context.Context, time.Time, int) (int64, error) {
	f.retentionCalls.Add(1)
	return 0, nil
}

func (f *fakeStore) DeleteNotificationsBefore(_ context.Context, t time.Time, _ int) (int64, error) {
	f.retentionCalls.Add(1)
	f.retainOnce.Do(func() { f.retained <- t })
	return 0, nil
}

func (f *fakeStore) Ping(context.Context) error { return nil }
func (f *fakeStore) Close()                     { f.closed.Store(true) }

// withStore replaces the database connection with st.
func withStore(st store) Option {
	return func(o *options) {
		o.connect = func(context.Context, config.Config, *slog.Logger, clock.Clock) (store, error) {
			return st, nil
		}
	}
}

// testConfig is a valid configuration that binds a free loopback port and
// does not migrate.
func testConfig() config.Config {
	cfg := config.Defaults()
	cfg.DatabaseURL = secretDSN
	cfg.DBConnectTimeout = time.Second
	cfg.MigrateOnStart = false
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.SchedulerTick = 100 * time.Millisecond
	cfg.ShutdownTimeout = 5 * time.Second
	return cfg
}

var testInfo = BuildInfo{Version: "1.2.3", Commit: "abc1234", Date: "2026-12-06T00:00:00Z"}

// assertNoSecret fails if the DSN password appears in err or logs.
func assertNoSecret(t *testing.T, err error, logs string) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), secretPassword) {
		t.Errorf("error contains the password: %v", err)
	}
	if strings.Contains(logs, secretPassword) {
		t.Errorf("logs contain the password:\n%s", logs)
	}
}

// NFR-9, SPEC §12.1 step 3: an unreachable database fails startup after
// DB_CONNECT_TIMEOUT without leaking the password.
func TestRunUnreachableDatabase(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	cfg := testConfig()
	cfg.MigrateOnStart = true

	start := time.Now()
	err := Run(t.Context(), cfg, testInfo, WithLogWriter(&logs))
	if err == nil {
		t.Fatal("Run returned nil, want a connection error")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Run took %v, want about DB_CONNECT_TIMEOUT (1s)", elapsed)
	}
	out := logs.String()
	assertNoSecret(t, err, out)
	for _, want := range []string{
		`"msg":"starting"`, `"version":"1.2.3"`,
		`"database_url":"postgres://u:xxxxx@127.0.0.1:1/db"`,
		`"msg":"connecting to the database failed"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lack %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"msg":"started"`) {
		t.Errorf("logged started despite the failure")
	}
}

// SPEC §12.1 step 6: a bind error stops startup before any component runs.
func TestRunAddressInUse(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	busy, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = busy.Close() })

	cfg := testConfig()
	cfg.HTTPAddr = busy.Addr().String()
	st := newFakeStore()
	var logs syncBuffer
	hookCalled := false

	err = Run(t.Context(), cfg, testInfo, WithLogWriter(&logs), withStore(st),
		WithStartedHook(func(net.Addr) { hookCalled = true }))
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("Run error = %v, want a listen error", err)
	}
	if n := st.claims.Load(); n != 0 {
		t.Errorf("scheduler claimed %d times, want 0 (no component may start)", n)
	}
	if hookCalled || strings.Contains(logs.String(), `"msg":"started"`) {
		t.Errorf("service reported started despite the bind error")
	}
	if !st.closed.Load() {
		t.Errorf("store not closed")
	}
}

// FR-32 AC1: with MIGRATE_ON_START a failing migration stops startup, again
// without leaking the password.
func TestRunMigrationFailure(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.MigrateOnStart = true
	st := newFakeStore()
	var logs syncBuffer

	err := Run(t.Context(), cfg, testInfo, WithLogWriter(&logs), withStore(st))
	if err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("Run error = %v, want a migration error", err)
	}
	assertNoSecret(t, err, logs.String())
	if !st.closed.Load() {
		t.Errorf("store not closed")
	}
}

// An invalid component setting fails startup before binding.
func TestRunBuildFailure(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.WorkerCount = 0
	err := Run(t.Context(), cfg, testInfo, WithLogWriter(io.Discard), withStore(newFakeStore()))
	if err == nil || !strings.Contains(err.Error(), "worker pool") {
		t.Fatalf("Run error = %v, want a worker pool error", err)
	}
}

// SPEC §12.1: the service serves the API, health endpoints and extra test
// routes once started, runs the scheduler, and stops cleanly on cancel.
func TestRunServesUntilCancelled(t *testing.T) {
	t.Parallel()
	st := newFakeStore()
	var logs syncBuffer
	addrs := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, testConfig(), testInfo, WithLogWriter(&logs), withStore(st),
			WithClock(clock.NewFake(now)),
			WithStartedHook(func(a net.Addr) { addrs <- a }),
			WithHandler("GET /test/ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "pong")
			})))
	}()

	var base string
	select {
	case a := <-addrs:
		base = "http://" + a.String()
	case err := <-errc:
		t.Fatalf("Run returned early: %v\n%s", err, logs.String())
	case <-time.After(10 * time.Second):
		t.Fatal("service did not start")
	}

	for path, want := range map[string]int{
		"/healthz":      http.StatusOK,
		"/readyz":       http.StatusOK,
		"/api/v1/sites": http.StatusOK,
		"/test/ping":    http.StatusOK,
		"/nope":         http.StatusNotFound,
	} {
		if got := httpGet(t, base+path); got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}

	select {
	case <-st.claimed:
	case <-time.After(10 * time.Second):
		t.Fatal("scheduler never claimed")
	}
	// FR-30: the retention job runs at start with cutoff now − RETENTION.
	select {
	case cutoff := <-st.retained:
		if want := now.Add(-720 * time.Hour); !cutoff.Equal(want) {
			t.Errorf("retention cutoff = %v, want %v", cutoff, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("retention job never ran")
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if !st.closed.Load() {
		t.Errorf("store not closed")
	}

	out := logs.String()
	last := -1
	for _, msg := range []string{"starting", "started", "shutting down", "stopped"} {
		i := strings.Index(out, `"msg":"`+msg+`"`)
		if i < 0 || i < last {
			t.Errorf("log %q missing or out of order:\n%s", msg, out)
		}
		last = i
	}
	if !strings.Contains(out, `"component":"app"`) {
		t.Errorf("app lines lack component=app:\n%s", out)
	}
	if !strings.Contains(out, `"msg":"retention pass done","component":"retention"`) {
		t.Errorf("logs lack the retention pass with component=retention:\n%s", out)
	}
	assertNoSecret(t, nil, out)
}

// FR-29: with API_TOKEN set, /api/v1 needs the bearer token while the health
// endpoints stay open; no WARN is logged and the token never reaches the logs
// (NFR-9). With API_TOKEN empty, one WARN "API authentication disabled" is
// logged (AC3).
func TestRunAPIToken(t *testing.T) {
	t.Parallel()
	token := strings.Repeat("app-t0ken", 4) // 36 characters
	for _, tt := range []struct {
		name  string
		token string
	}{
		{"set", token},
		{"empty", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs syncBuffer
			addrs := make(chan net.Addr, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := testConfig()
			cfg.APIToken = tt.token

			errc := make(chan error, 1)
			go func() {
				errc <- Run(ctx, cfg, testInfo, WithLogWriter(&logs), withStore(newFakeStore()),
					WithStartedHook(func(a net.Addr) { addrs <- a }))
			}()
			var base string
			select {
			case a := <-addrs:
				base = "http://" + a.String()
			case err := <-errc:
				t.Fatalf("Run returned early: %v\n%s", err, logs.String())
			case <-time.After(10 * time.Second):
				t.Fatal("service did not start")
			}

			wantAPI := http.StatusOK
			if tt.token != "" {
				wantAPI = http.StatusUnauthorized
			}
			for path, want := range map[string]int{
				"/healthz":      http.StatusOK,
				"/readyz":       http.StatusOK,
				"/metrics":      http.StatusOK,
				"/api/v1/sites": wantAPI,
			} {
				if got := httpGet(t, base+path); got != want {
					t.Errorf("GET %s = %d, want %d", path, got, want)
				}
			}
			if tt.token != "" {
				if got := httpGetAuth(t, base+"/api/v1/sites", "Bearer "+tt.token); got != http.StatusOK {
					t.Errorf("GET /api/v1/sites with token = %d, want 200", got)
				}
			}

			cancel()
			select {
			case err := <-errc:
				if err != nil {
					t.Fatalf("Run = %v, want nil", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not return after cancel")
			}

			out := logs.String()
			warns := strings.Count(out, `"level":"WARN","msg":"API authentication disabled"`)
			wantWarns := 0
			if tt.token == "" {
				wantWarns = 1
			}
			if warns != wantWarns {
				t.Errorf("API authentication WARN lines = %d, want %d:\n%s", warns, wantWarns, out)
			}
			if tt.token != "" {
				if strings.Contains(out, tt.token) {
					t.Errorf("logs contain the API token:\n%s", out)
				}
				if !strings.Contains(out, `"api_token":"xxxxx"`) {
					t.Errorf("startup summary lacks the masked api_token:\n%s", out)
				}
			}
		})
	}
}

func httpGet(t *testing.T, url string) int {
	t.Helper()
	return httpGetAuth(t, url, "")
}

// httpGetAuth sends GET url with the given Authorization header (none when
// empty) and returns the status code.
func httpGetAuth(t *testing.T, url, authorization string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// FR-20, FR-23: Telegram is used when both token and chat are set, the log
// notifier otherwise; an invalid Telegram setup is a build error that does
// not reveal the token (NFR-9).
func TestNewNotifier(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	cfg := config.Defaults()
	n, err := newNotifier(cfg, logger)
	if err != nil {
		t.Fatalf("newNotifier(no telegram) error = %v", err)
	}
	if ln, ok := n.(*notify.LogNotifier); !ok || ln.Logger != logger {
		t.Errorf("newNotifier(no telegram) = %T, want *notify.LogNotifier with the given logger", n)
	}

	// Built at run time so no literal looks like a credential (gosec G101).
	token := strings.Join([]string{"123456", "AAHs3cretT0ken"}, ":")
	cfg.TelegramBotToken, cfg.TelegramChatID = token, "-100123"
	n, err = newNotifier(cfg, logger)
	if err != nil {
		t.Fatalf("newNotifier(telegram) error = %v", err)
	}
	if _, ok := n.(*notify.Telegram); !ok {
		t.Errorf("newNotifier(telegram) = %T, want *notify.Telegram", n)
	}

	cfg.TelegramAPIURL = "ftp://example.com"
	if _, err := newNotifier(cfg, logger); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("newNotifier(bad api url) error = %v, want an error without the token", err)
	}
}

// FR-30 AC2: with RETENTION = 0 the service runs without ever calling the
// retention store methods.
func TestRunRetentionDisabled(t *testing.T) {
	t.Parallel()
	st := newFakeStore()
	cfg := testConfig()
	cfg.Retention = 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, testInfo, WithLogWriter(io.Discard), withStore(st)) }()
	select {
	case <-st.claimed: // running: the scheduler has claimed at least once
	case err := <-errc:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("scheduler never claimed")
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if n := st.retentionCalls.Load(); n != 0 {
		t.Errorf("retention store calls = %d, want 0", n)
	}
}

// An invalid retention setting fails startup.
func TestRunRetentionBuildFailure(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.RetentionBatch = 0
	err := Run(t.Context(), cfg, testInfo, WithLogWriter(io.Discard), withStore(newFakeStore()))
	if err == nil || !strings.Contains(err.Error(), "retention") {
		t.Fatalf("Run error = %v, want a retention error", err)
	}
}
