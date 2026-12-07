//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

var testDB *pgtest.DB

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, &testDB)) }

// waitFor polls cond until it holds or timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		<-tick.C
	}
}

// blockingTarget answers each request only after release is closed, so a
// check stays in flight while the test drives the shutdown.
type blockingTarget struct {
	hit     chan struct{} // closed when the first request arrives
	hitOnce sync.Once
	release chan struct{}
	relOnce sync.Once
	server  *httptest.Server
}

func newBlockingTarget(t *testing.T) *blockingTarget {
	t.Helper()
	b := &blockingTarget{hit: make(chan struct{}), release: make(chan struct{})}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.hitOnce.Do(func() { close(b.hit) })
		select {
		case <-b.release:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		b.unblock()
		b.server.Close()
	})
	return b
}

func (b *blockingTarget) unblock() { b.relOnce.Do(func() { close(b.release) }) }

// SPEC §12.1–12.2, FR-33 AC1/AC3, NFR-17: the service starts against a real
// database and becomes ready; on cancellation /readyz turns 503 at once, the
// in-flight check finishes and is stored, and Run returns nil within
// SHUTDOWN_TIMEOUT, logging "shutting down" then "stopped".
func TestRunStartReadyShutdown(t *testing.T) {
	testDB.Reset(t)
	target := newBlockingTarget(t)

	cfg := config.Defaults()
	cfg.DatabaseURL = testDB.DSN()
	cfg.MigrateOnStart = true
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.MinInterval = time.Second
	cfg.SchedulerTick = 50 * time.Millisecond
	cfg.ShutdownTimeout = 10 * time.Second
	cfg.SSRFAllowPrivate = true // the target runs on 127.0.0.1

	var logs syncBuffer
	addrs := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, cfg, testInfo, WithLogWriter(&logs),
			WithStartedHook(func(a net.Addr) { addrs <- a }))
	}()

	var base string
	select {
	case a := <-addrs:
		base = "http://" + a.String()
	case err := <-errc:
		t.Fatalf("Run returned early: %v\n%s", err, logs.String())
	case <-time.After(time.Minute):
		t.Fatalf("service did not start\n%s", logs.String())
	}
	waitFor(t, 5*time.Second, "/readyz 200", func() bool { return httpGet(t, base+"/readyz") == http.StatusOK })

	body := fmt.Sprintf(`{"url":%q,"interval_seconds":60,"timeout_seconds":10}`, target.server.URL+"/")
	if code := httpPost(t, base+"/api/v1/sites", body); code != http.StatusCreated {
		t.Fatalf("POST /api/v1/sites = %d, want 201", code)
	}
	select {
	case <-target.hit:
	case <-time.After(10 * time.Second):
		t.Fatalf("site was never checked\n%s", logs.String())
	}

	// The check is now in flight; start the shutdown.
	cancelled := time.Now()
	cancel()
	waitFor(t, time.Second, "/readyz 503 after cancel", func() bool {
		return httpGet(t, base+"/readyz") == http.StatusServiceUnavailable
	})
	target.unblock()

	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run = %v, want nil\n%s", err, logs.String())
		}
	case <-time.After(cfg.ShutdownTimeout + 5*time.Second):
		t.Fatalf("Run did not return after cancel\n%s", logs.String())
	}
	if elapsed := time.Since(cancelled); elapsed > cfg.ShutdownTimeout {
		t.Errorf("shutdown took %v, want ≤ %v (NFR-17)", elapsed, cfg.ShutdownTimeout)
	}

	out := logs.String()
	last := -1
	for _, msg := range []string{"started", "shutting down", "stopped"} {
		i := strings.Index(out, `"msg":"`+msg+`"`)
		if i < 0 || i < last {
			t.Errorf("log %q missing or out of order:\n%s", msg, out)
		}
		last = i
	}
	if strings.Contains(out, `"level":"ERROR"`) {
		t.Errorf("unexpected ERROR log:\n%s", out)
	}

	// FR-33 AC3: the check that finished during shutdown is stored.
	conn, err := pgx.Connect(t.Context(), testDB.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM checks WHERE site_id = 1 AND success`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("stored successful checks = %d, want 1", n)
	}
}

func httpPost(t *testing.T, url, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// FR-14 AC3, T-34: a check of an httptest server on 127.0.0.1 succeeds with
// SSRF_ALLOW_PRIVATE=true and fails with blocked_address (no connection made)
// when it is false. The WARN line appears only when the flag is true. The site
// is inserted directly so the test does not depend on registration checks.
func TestRunSSRFAllowPrivate(t *testing.T) {
	tests := []struct {
		allowPrivate bool
		wantSuccess  bool
		wantKind     *string
		wantConns    int32
	}{
		{allowPrivate: true, wantSuccess: true, wantConns: 1},
		{allowPrivate: false, wantSuccess: false, wantKind: ptr("blocked_address"), wantConns: 0},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("allow_private=%t", tt.allowPrivate), func(t *testing.T) {
			testDB.Reset(t)

			var conns atomic.Int32
			target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			target.Config.ConnState = func(_ net.Conn, s http.ConnState) {
				if s == http.StateNew {
					conns.Add(1)
				}
			}
			target.Start()
			t.Cleanup(target.Close)

			cfg := config.Defaults()
			cfg.DatabaseURL = testDB.DSN()
			cfg.MigrateOnStart = true
			cfg.HTTPAddr = "127.0.0.1:0"
			cfg.SchedulerTick = 50 * time.Millisecond
			cfg.ShutdownTimeout = 10 * time.Second
			cfg.SSRFAllowPrivate = tt.allowPrivate

			var logs syncBuffer
			started := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			errc := make(chan error, 1)
			go func() {
				errc <- Run(ctx, cfg, testInfo, WithLogWriter(&logs),
					WithStartedHook(func(net.Addr) { close(started) }))
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-errc:
					if err != nil {
						t.Errorf("Run = %v, want nil", err)
					}
				case <-time.After(cfg.ShutdownTimeout + 5*time.Second):
					t.Error("Run did not return after cancel")
				}
				if t.Failed() {
					t.Logf("service logs:\n%s", logs.String())
				}
			})
			select {
			case <-started:
			case err := <-errc:
				t.Fatalf("Run returned early: %v", err)
			case <-time.After(time.Minute):
				t.Fatal("service did not start")
			}

			conn, err := pgx.Connect(t.Context(), testDB.DSN())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
			now := time.Now().UTC().Truncate(time.Microsecond)
			if _, err := conn.Exec(t.Context(),
				`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
				 VALUES ('target', $1, 60, 5, $2, $2, $2)`, target.URL+"/", now); err != nil {
				t.Fatal(err)
			}

			var (
				success bool
				kind    *string
			)
			waitFor(t, 10*time.Second, "the first check", func() bool {
				err := conn.QueryRow(t.Context(),
					`SELECT success, error_kind FROM checks WHERE site_id = 1 ORDER BY id LIMIT 1`).Scan(&success, &kind)
				return err == nil
			})
			if success != tt.wantSuccess || !equalPtr(kind, tt.wantKind) {
				t.Errorf("check success=%t error_kind=%v, want success=%t error_kind=%v",
					success, deref(kind), tt.wantSuccess, deref(tt.wantKind))
			}
			if n := conns.Load(); n != tt.wantConns {
				t.Errorf("target connections = %d, want %d", n, tt.wantConns)
			}

			warned := strings.Contains(logs.String(), `"level":"WARN","msg":"SSRF guard disabled`)
			if warned != tt.allowPrivate {
				t.Errorf("SSRF WARN logged = %t, want %t\n%s", warned, tt.allowPrivate, logs.String())
			}
		})
	}
}

// FR-23 AC1, FR-20, SPEC §12.1: with TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID
// unset, Run starts the dispatcher with the log notifier: a pending
// notification inserted directly is marked sent (attempts 1, sent_at set)
// and one INFO line msg="notification" with kind, site_id and text is
// logged by component=notifier.
func TestRunDeliversPendingNotificationToLog(t *testing.T) {
	testDB.Reset(t)

	cfg := config.Defaults()
	cfg.DatabaseURL = testDB.DSN()
	cfg.MigrateOnStart = true
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.NotifyPollInterval = 100 * time.Millisecond
	cfg.ShutdownTimeout = 10 * time.Second
	if cfg.TelegramEnabled() {
		t.Fatal("defaults enable Telegram; want the log notifier")
	}

	var logs syncBuffer
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, cfg, testInfo, WithLogWriter(&logs),
			WithStartedHook(func(net.Addr) { close(started) }))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
		case <-time.After(cfg.ShutdownTimeout + 5*time.Second):
			t.Error("Run did not return after cancel")
		}
		if t.Failed() {
			t.Logf("service logs:\n%s", logs.String())
		}
	})
	select {
	case <-started:
	case err := <-errc:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("service did not start")
	}

	conn, err := pgx.Connect(t.Context(), testDB.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()

	// A disabled site, so no check runs and only the inserted row exists.
	now := time.Now().UTC().Truncate(time.Microsecond)
	const text = "🔴 <b>DOWN</b> · target"
	var siteID, id int64
	if err := conn.QueryRow(t.Context(),
		`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, enabled, next_check_at, created_at, updated_at)
		 VALUES ('target', 'https://example.com/', 60, 5, false, $1, $1, $1) RETURNING id`, now).Scan(&siteID); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(t.Context(),
		`INSERT INTO notifications (site_id, kind, message, state, next_attempt_at, created_at)
		 VALUES ($1, 'down', $2, 'pending', $3, $3) RETURNING id`, siteID, text, now).Scan(&id); err != nil {
		t.Fatal(err)
	}

	var (
		state    string
		attempts int
		sentAt   *time.Time
	)
	waitFor(t, 10*time.Second, "the notification to be sent", func() bool {
		err := conn.QueryRow(t.Context(),
			`SELECT state, attempts, sent_at FROM notifications WHERE id = $1`, id).Scan(&state, &attempts, &sentAt)
		return err == nil && state == "sent"
	})
	if attempts != 1 || sentAt == nil {
		t.Errorf("stored attempts=%d sent_at=%v, want 1 and a time", attempts, sentAt)
	}

	var line map[string]any
	waitFor(t, 5*time.Second, `the "notification" log line`, func() bool {
		for _, l := range strings.Split(logs.String(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "notification" {
				line = m
				return true
			}
		}
		return false
	})
	want := map[string]any{
		"level": "INFO", "component": "notifier", "kind": "down",
		"site_id": float64(siteID), "text": text,
	}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("notification log %s = %v, want %v (line %v)", k, line[k], v, line)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// httpGetBody returns the status and body of GET url.
func httpGetBody(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, string(b)
}

// metricTypes are every metric of SPEC §10 with its type.
var metricTypes = map[string]string{
	"upwatch_build_info":                    "gauge",
	"upwatch_checks_total":                  "counter",
	"upwatch_check_duration_seconds":        "histogram",
	"upwatch_check_attempts_total":          "counter",
	"upwatch_state_transitions_total":       "counter",
	"upwatch_site_up":                       "gauge",
	"upwatch_sites":                         "gauge",
	"upwatch_scheduler_lag_seconds":         "histogram",
	"upwatch_scheduler_claimed_total":       "counter",
	"upwatch_scheduler_skipped_ticks_total": "counter",
	"upwatch_workers_busy":                  "gauge",
	"upwatch_workers_total":                 "gauge",
	"upwatch_result_store_errors_total":     "counter",
	"upwatch_notifications_created_total":   "counter",
	"upwatch_notifications_send_total":      "counter",
	"upwatch_notifications_pending":         "gauge",
	"upwatch_retention_deleted_total":       "counter",
	"upwatch_http_requests_total":           "counter",
	"upwatch_http_request_duration_seconds": "histogram",
	"upwatch_db_pool_conns":                 "gauge",
}

// FR-28 AC1, NFR-12, FR-27 AC3: after one successful check, an
// unauthenticated scrape of /metrics shows
// upwatch_checks_total{error_kind="none",result="success"} 1, and every metric
// of SPEC §10 is present with its type, with components and the DB collector
// wired to the served registry.
func TestRunServesMetrics(t *testing.T) {
	testDB.Reset(t)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	cfg := config.Defaults()
	cfg.DatabaseURL = testDB.DSN()
	cfg.MigrateOnStart = true
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.SchedulerTick = 50 * time.Millisecond
	cfg.ShutdownTimeout = 10 * time.Second
	cfg.SSRFAllowPrivate = true // the target runs on 127.0.0.1

	var logs syncBuffer
	addrs := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, cfg, testInfo, WithLogWriter(&logs),
			WithStartedHook(func(a net.Addr) { addrs <- a }))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
		case <-time.After(cfg.ShutdownTimeout + 5*time.Second):
			t.Error("Run did not return after cancel")
		}
		if t.Failed() {
			t.Logf("service logs:\n%s", logs.String())
		}
	})
	var base string
	select {
	case a := <-addrs:
		base = "http://" + a.String()
	case err := <-errc:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("service did not start")
	}

	conn, err := pgx.Connect(t.Context(), testDB.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	// Inserted directly, with a long interval, so exactly one check runs.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := conn.Exec(t.Context(),
		`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
		 VALUES ('target', $1, 3600, 5, $2, $2, $2)`, target.URL+"/", now); err != nil {
		t.Fatal(err)
	}

	const successLine = `upwatch_checks_total{error_kind="none",result="success"} 1`
	var scrape string
	waitFor(t, 10*time.Second, "a scrape showing the check, the site gauge and an earlier request", func() bool {
		code, body := httpGetBody(t, base+"/metrics")
		if code != http.StatusOK {
			return false
		}
		scrape = body
		return strings.Contains(body, successLine+"\n") &&
			strings.Contains(body, `upwatch_site_up{site_id="1"} 1`) &&
			strings.Contains(body, `route="GET /metrics"`)
	})

	for name, typ := range metricTypes {
		if !strings.Contains(scrape, "# TYPE "+name+" "+typ+"\n") {
			t.Errorf("scrape lacks %s of type %s", name, typ)
		}
	}
	for _, want := range []string{
		`upwatch_build_info{commit="` + testInfo.Commit + `"`,
		`upwatch_workers_total ` + strconv.Itoa(cfg.WorkerCount) + "\n",
		`upwatch_sites{enabled="true",status="up"} 1`,
		`upwatch_check_attempts_total 1` + "\n",
		`upwatch_state_transitions_total{to="up"} 1`,
	} {
		if !strings.Contains(scrape, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("scrape:\n%s", scrape)
	}
}
