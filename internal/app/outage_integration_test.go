//go:build integration

package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

// outageTick is the scheduler tick of the outage test: short, so the outage
// spans many ticks.
const outageTick = 100 * time.Millisecond

// startOutageDB runs a PostgreSQL container of its own, because the test
// stops it: the package's shared container must stay up for other tests.
func startOutageDB(t *testing.T) *tcpostgres.PostgresContainer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, err := tcpostgres.Run(ctx, pgtest.Image,
		tcpostgres.WithDatabase("upwatch"),
		tcpostgres.WithUsername("upwatch"),
		tcpostgres.WithPassword("upwatch"),
		tcpostgres.BasicWaitStrategies(),
	)
	t.Cleanup(func() {
		if c != nil {
			if err := testcontainers.TerminateContainer(c); err != nil {
				t.Errorf("terminate outage container: %v", err)
			}
		}
	})
	if err != nil {
		t.Fatalf("start outage container: %v", err)
	}
	return c
}

// logLine is the part of a JSON log line the outage test looks at.
type logLine struct {
	Level     string `json:"level"`
	Component string `json:"component"`
	Msg       string `json:"msg"`
}

// errorLines returns the ERROR lines of component in the JSON log output.
func errorLines(out, component string) []string {
	var lines []string
	for l := range strings.SplitSeq(out, "\n") {
		var ll logLine
		if json.Unmarshal([]byte(l), &ll) == nil && ll.Level == "ERROR" && ll.Component == component {
			lines = append(lines, l)
		}
	}
	return lines
}

// NFR-6, S-5: the app reaches PostgreSQL through a TCP proxy that dials the
// container's current mapped port for each connection. The container is
// stopped and started again. During the outage the process keeps running,
// /readyz is 503, each scheduler tick logs at most one ERROR line, and no
// check is stored; after the restart checks resume within 10 s and /readyz is
// 200 again, without restarting the app.
func TestRunSurvivesDatabaseOutage(t *testing.T) {
	db := startOutageDB(t)
	proxy := newTCPProxy(t, func(ctx context.Context) (string, error) {
		return db.PortEndpoint(ctx, "5432/tcp", "")
	})

	dsn, err := db.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = proxy.Addr()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	cfg := config.Defaults()
	cfg.DatabaseURL = u.String()
	cfg.MigrateOnStart = true
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.MinInterval = time.Second
	cfg.SchedulerTick = outageTick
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
	running := func(when string) {
		t.Helper()
		select {
		case err := <-errc:
			t.Fatalf("Run returned %s: %v", when, err)
		default:
		}
	}
	readyz := func() int { return httpGet(t, base+"/readyz") }

	// countChecks counts the checks stored after since. The test talks to
	// the container directly, not through the proxy.
	countChecks := func(since time.Time) (int, error) {
		qctx, qcancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer qcancel()
		conn, err := pgx.Connect(qctx, dsn)
		if err != nil {
			return 0, err
		}
		defer func() { _ = conn.Close(context.WithoutCancel(qctx)) }()
		var n int
		err = conn.QueryRow(qctx, `SELECT count(*) FROM checks WHERE checked_at > $1`, since).Scan(&n)
		return n, err
	}

	// Before the outage: ready, and the site gets checked.
	waitFor(t, 10*time.Second, "/readyz 200 before the outage", func() bool { return readyz() == http.StatusOK })
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := conn.Exec(t.Context(),
		`INSERT INTO sites (name, url, interval_seconds, timeout_seconds, next_check_at, created_at, updated_at)
		 VALUES ('target', $1, 1, 5, $2, $2, $2)`, target.URL+"/", now); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(t.Context())
	waitFor(t, 10*time.Second, "a check before the outage", func() bool {
		n, err := countChecks(time.Time{})
		return err == nil && n > 0
	})

	// Outage.
	logOffset := len(logs.String())
	outageStart := time.Now()
	stopTimeout := 10 * time.Second
	if err := db.Stop(t.Context(), &stopTimeout); err != nil {
		t.Fatalf("stop container: %v", err)
	}
	stopped := time.Now().UTC()

	waitFor(t, 5*time.Second, "/readyz 503 during the outage", func() bool {
		return readyz() == http.StatusServiceUnavailable
	})
	// Let the outage span several failed ticks; each must be logged.
	const failedTicks = 10
	waitFor(t, 30*time.Second, "failed scheduler ticks to be logged", func() bool {
		return len(errorLines(logs.String()[logOffset:], componentScheduler)) >= failedTicks
	})
	running("during the outage")
	if code := readyz(); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz during the outage = %d, want 503", code)
	}
	// Each tick logs at most one line: never more scheduler ERROR lines than
	// ticks since the outage began (+1 for a tick in progress).
	elapsed := time.Since(outageStart)
	schedErrs := errorLines(logs.String()[logOffset:], componentScheduler)
	if maxLines := int(elapsed/outageTick) + 1; len(schedErrs) > maxLines {
		t.Errorf("%d scheduler ERROR lines in %v, want ≤ %d (one per tick)", len(schedErrs), elapsed, maxLines)
	}
	for _, l := range schedErrs {
		if !strings.Contains(l, `"msg":"claiming due sites failed"`) {
			t.Errorf("unexpected scheduler ERROR line during the outage: %s", l)
		}
	}

	// Recovery.
	restarting := time.Now().UTC()
	if err := db.Start(t.Context()); err != nil {
		t.Fatalf("start container: %v", err)
	}
	restarted := time.Now()
	dsn, err = db.ConnectionString(t.Context(), "sslmode=disable") // the port changed
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "checks to resume after the restart", func() bool {
		n, err := countChecks(restarting)
		return err == nil && n > 0
	})
	if d := time.Since(restarted); d > 10*time.Second {
		t.Errorf("checks resumed %v after the restart, want ≤ 10s", d)
	}
	waitFor(t, 10*time.Second, "/readyz 200 after the restart", func() bool { return readyz() == http.StatusOK })
	running("after the outage")

	// No check was stored while the database was down.
	qctx, qcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer qcancel()
	c2, err := pgx.Connect(qctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close(context.WithoutCancel(qctx)) }()
	var during int
	if err := c2.QueryRow(qctx,
		`SELECT count(*) FROM checks WHERE checked_at > $1 AND checked_at < $2`, stopped, restarting).Scan(&during); err != nil {
		t.Fatal(err)
	}
	if during != 0 {
		t.Errorf("%d checks stored with checked_at during the outage, want 0", during)
	}
}
