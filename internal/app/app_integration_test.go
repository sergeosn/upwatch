//go:build integration

package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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
