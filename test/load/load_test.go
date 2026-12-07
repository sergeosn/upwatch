//go:build load

// Package load is the load test of SPEC §13.4: it proves NFR-1 (capacity),
// NFR-2 (resource usage) and NFR-3 (API latency). The application runs as a
// subprocess so that its RSS and CPU are measured alone (PLAN R-15).
//
// Run it with `make loadtest`; LOAD_DURATION shortens the NFR-1 window for
// dry runs. PostgreSQL and the binary are prepared on first use, so the
// report helper tests run without Docker.
package load

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

// NFR-1 / NFR-2 scenario and thresholds.
const (
	siteCount     = 1000
	checkInterval = 60 * time.Second
	workerCount   = 50
	dbMaxConns    = 10
	stubLatency   = 200 * time.Millisecond

	maxLagP99   = 2.0               // seconds
	maxRSSBytes = 150 * 1024 * 1024 // 150 MiB
	maxCPUCores = 0.5

	// scrapeEvery is how often /metrics is read during the window to track
	// the peak number of DB connections.
	scrapeEvery = 5 * time.Second
)

const (
	startTimeout   = time.Minute
	stopTimeout    = 20 * time.Second
	requestTimeout = 10 * time.Second
	pollInterval   = 50 * time.Millisecond
)

// shared holds the PostgreSQL container and the binary, prepared once.
var shared struct {
	once sync.Once
	db   *pgtest.DB
	dir  string
	bin  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if shared.db != nil {
		if err := shared.db.Terminate(context.Background()); err != nil {
			fmt.Fprintf(os.Stderr, "load: %v\n", err)
		}
	}
	if shared.dir != "" {
		_ = os.RemoveAll(shared.dir)
	}
	os.Exit(code)
}

// setup starts PostgreSQL and builds the upwatch binary (without -race, so
// that measurements reflect a release build) on first use.
func setup(t *testing.T) (*pgtest.DB, string) {
	t.Helper()
	shared.once.Do(func() {
		dir, err := os.MkdirTemp("", "upwatch-load-")
		if err != nil {
			shared.err = fmt.Errorf("temp dir: %w", err)
			return
		}
		shared.dir = dir
		shared.bin = filepath.Join(dir, "upwatch")
		build := exec.CommandContext(context.Background(), "go", "build", "-trimpath", "-o", shared.bin, "github.com/sergeosn/upwatch/cmd/upwatch") //nolint:gosec // G204: fixed command, path from MkdirTemp.
		if out, err := build.CombinedOutput(); err != nil {
			shared.err = fmt.Errorf("build upwatch: %w\n%s", err, out)
			return
		}
		if shared.db, err = pgtest.Start(context.Background()); err != nil {
			shared.err = fmt.Errorf("%w (the load test needs Docker)", err)
		}
	})
	if shared.err != nil {
		t.Fatalf("load setup: %v", shared.err)
	}
	shared.db.Reset(t)
	return shared.db, shared.bin
}

// appEnv is the NFR-1 configuration as UPWATCH_* variables. It goes through
// config.Load, so every value is within the SPEC §11 ranges.
func appEnv(dsn string) []string {
	vars := map[string]string{
		"DATABASE_URL":       dsn,
		"HTTP_ADDR":          "127.0.0.1:0",
		"SSRF_ALLOW_PRIVATE": "true",
		"WORKER_COUNT":       strconv.Itoa(workerCount),
		"DB_MAX_CONNS":       strconv.Itoa(dbMaxConns),
		"MAX_SITES":          strconv.Itoa(siteCount),
		"SHUTDOWN_TIMEOUT":   "10s",
	}
	env := make([]string, 0, len(vars)+1)
	for k, v := range vars {
		env = append(env, "UPWATCH_"+k+"="+v)
	}
	// Keep PATH etc. out: the binary needs nothing else, and a developer's
	// own UPWATCH_* variables must not leak into the measurement.
	return append(env, "TZ=UTC")
}

// logBuffer keeps the first and the last 64 KiB of the process output: the
// head holds the "started" line, the tail the latest errors. The INFO access
// log of the latency test would otherwise grow to many megabytes.
type logBuffer struct {
	mu   sync.Mutex
	head []byte
	tail []byte
}

const logKeep = 64 * 1024

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := logKeep - len(b.head); room > 0 {
		b.head = append(b.head, p[:min(room, len(p))]...)
	}
	b.tail = append(b.tail, p...)
	if over := len(b.tail) - logKeep; over > 0 {
		b.tail = append(b.tail[:0], b.tail[over:]...)
	}
	return len(p), nil
}

func (b *logBuffer) Head() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.head)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return "--- first 64 KiB ---\n" + string(b.head) + "\n--- last 64 KiB ---\n" + string(b.tail)
}

// process is the upwatch binary running as a child process.
type process struct {
	cmd  *exec.Cmd
	base string // http://host:port
	logs *logBuffer
	done chan struct{}
	err  error // result of cmd.Wait, valid after done is closed
}

// startApp runs `upwatch serve` with env, waits until it logs its listen
// address and /readyz answers 200, and registers a cleanup that stops it
// gracefully and prints its logs when the test failed.
func startApp(t *testing.T, bin string, env []string) *process {
	t.Helper()
	logs := &logBuffer{}
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), bin, "serve") //nolint:gosec // G204: binary built by setup.
	cmd.Env = env
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start upwatch: %v", err)
	}
	p := &process{cmd: cmd, logs: logs, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		p.stop(t)
		if t.Failed() {
			t.Logf("upwatch pid %d logs:\n%s", cmd.Process.Pid, logs.String())
		}
	})

	var addr string
	waitFor(t, startTimeout, func() bool {
		select {
		case <-p.done:
			t.Fatalf("upwatch exited before start: %v\n%s", p.err, logs.String())
		default:
		}
		addr = startedAddr(logs.Head())
		return addr != ""
	})
	p.base = "http://" + addr
	client := newHTTPClient(1)
	waitFor(t, startTimeout, func() bool {
		code, _, err := get(t.Context(), client, p.base+"/readyz")
		return err == nil && code == http.StatusOK
	})
	return p
}

// startedAddr returns the addr field of the JSON log line msg="started".
func startedAddr(logs string) string {
	for line := range strings.Lines(logs) {
		var l struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "started" && l.Addr != "" {
			return l.Addr
		}
	}
	return ""
}

// stop sends SIGTERM and waits for a clean exit, killing the process after
// stopTimeout. A process that already exited is left alone.
func (p *process) stop(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		if p.err != nil {
			t.Errorf("upwatch exited with %v after SIGTERM, want exit 0", p.err)
		}
	case <-time.After(stopTimeout):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Errorf("upwatch did not stop within %v after SIGTERM", stopTimeout)
	}
}

// scrape reads and parses /metrics.
func (p *process) scrape(ctx context.Context, client *http.Client) ([]sample, error) {
	code, body, err := get(ctx, client, p.base+"/metrics")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("GET /metrics: status %d", code)
	}
	return parseMetrics(bytes.NewReader(body))
}

// peakRSS returns the peak resident set size of the process (VmHWM). It is
// read from /proc and therefore only available on Linux.
func (p *process) peakRSS() (int64, error) {
	if runtime.GOOS != "linux" {
		return 0, fmt.Errorf("/proc is not available on %s", runtime.GOOS)
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", p.cmd.Process.Pid))
	if err != nil {
		return 0, fmt.Errorf("open status: %w", err)
	}
	defer func() { _ = f.Close() }()
	return procStatusBytes(f, "VmHWM")
}

// newHTTPClient returns a client that keeps up to conns connections alive.
func newHTTPClient(conns int) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = conns
	tr.MaxIdleConnsPerHost = conns
	return &http.Client{Transport: tr, Timeout: requestTimeout}
}

// get performs a GET and returns the status code and the whole body.
func get(ctx context.Context, client *http.Client, url string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, nil, fmt.Errorf("new request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w", url, err)
	}
	return resp.StatusCode, body, nil
}

// createSite registers a site through the API and fails the test unless the
// answer is 201.
func createSite(t *testing.T, client *http.Client, base, name, url string, interval time.Duration) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"name":             name,
		"url":              url,
		"interval_seconds": int(interval / time.Second),
	})
	if err != nil {
		t.Fatalf("marshal site: %v", err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/sites", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/sites: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/v1/sites %s: status %d: %s", url, resp.StatusCode, b)
	}
}

// newStub starts the NFR-1 target: every request is answered 200 after
// stubLatency (the simulated server time, not a test wait).
func newStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(stubLatency)
		defer timer.Stop()
		select {
		case <-timer.C:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// waitFor polls cond until it returns true; the test fails when timeout
// passes first.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", timeout)
		}
		select {
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatalf("test context done while waiting: %v", t.Context().Err())
		}
	}
}

// TestCapacity is the NFR-1 / NFR-2 scenario: 1000 sites at 60 s against a
// stub answering in 200 ms, WORKER_COUNT=50, for LOAD_DURATION.
//
// The sites are created evenly over one interval (the ramp), so that their
// next_check_at values are spread over the minute as they are in a service
// that has been running for a while; the measurement window starts after the
// ramp. Lag, CPU and checks per site are measured over the window only.
func TestCapacity(t *testing.T) {
	window, err := loadDuration(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	db, bin := setup(t)
	stub := newStub(t)
	p := startApp(t, bin, appEnv(db.DSN()))
	client := newHTTPClient(4)

	rampStart := time.Now()
	pace := time.NewTicker(checkInterval / siteCount)
	for i := range siteCount {
		createSite(t, client, p.base, fmt.Sprintf("load-%04d", i), fmt.Sprintf("%s/s/%d", stub.URL, i), checkInterval)
		if i < siteCount-1 {
			select {
			case <-pace.C:
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
		}
	}
	pace.Stop()
	ramp := time.Since(rampStart)

	before, err := p.scrape(t.Context(), client)
	if err != nil {
		t.Fatalf("scrape at window start: %v", err)
	}
	windowStart := time.Now().UTC()
	maxConns, connsSeen := 0.0, false
	track := func(s []sample) {
		if v, ok := metricValue(s, "upwatch_db_pool_conns", map[string]string{"state": "total"}); ok {
			maxConns, connsSeen = max(maxConns, v), true
		}
	}
	track(before)

	end := time.NewTimer(window)
	tick := time.NewTicker(scrapeEvery)
	for running := true; running; {
		select {
		case <-tick.C:
			s, err := p.scrape(t.Context(), client)
			if err != nil {
				t.Fatalf("scrape during window: %v", err)
			}
			track(s)
		case <-end.C:
			running = false
		case <-p.done:
			t.Fatalf("upwatch exited during the load test: %v", p.err)
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	tick.Stop()
	after, err := p.scrape(t.Context(), client)
	if err != nil {
		t.Fatalf("scrape at window end: %v", err)
	}
	windowEnd := time.Now().UTC()
	track(after)
	elapsed := windowEnd.Sub(windowStart)
	rss, rssErr := p.peakRSS()

	r := &report{title: "NFR-1 / NFR-2 capacity and resource usage"}
	r.note("scenario: %d sites, interval %v, WORKER_COUNT=%d, DB_MAX_CONNS=%d, stub answers 200 after %v",
		siteCount, checkInterval, workerCount, dbMaxConns, stubLatency)
	r.note("ramp (site creation): %v; window: %v (LOAD_DURATION=%v); host: %s/%s, %d CPUs",
		ramp.Round(time.Second), elapsed.Round(time.Second), window, runtime.GOOS, runtime.GOARCH, runtime.NumCPU())

	// NFR-1: scheduler lag p99 over the window.
	lagAfter, err := histogramBuckets(after, "upwatch_scheduler_lag_seconds")
	if err != nil {
		t.Fatalf("lag histogram: %v", err)
	}
	lagBefore, err := histogramBuckets(before, "upwatch_scheduler_lag_seconds")
	if err != nil {
		t.Fatalf("lag histogram: %v", err)
	}
	lag := subtractBuckets(lagAfter, lagBefore)
	if p99, err := bucketQuantile(0.99, lag); err != nil {
		r.add("scheduler lag p99", "no claims: "+err.Error(), fmt.Sprintf("≤ %.0f s", maxLagP99), false)
	} else {
		r.add("scheduler lag p99", fmt.Sprintf("%.3f s", p99), fmt.Sprintf("≤ %.0f s", maxLagP99), p99 <= maxLagP99)
	}

	// NFR-1: checks per site in the window, and failed checks in the whole run.
	minChecks, maxChecks, failed := checkCounts(t, db.DSN(), windowStart, windowEnd)
	lo, hi := checksPerSiteBounds(elapsed, checkInterval)
	r.add("checks per site (min / max)", fmt.Sprintf("%d / %d", minChecks, maxChecks), fmt.Sprintf("%d–%d", lo, hi),
		minChecks >= lo && maxChecks <= hi)
	r.add("checks with error_kind ≠ none", strconv.FormatInt(failed, 10), "0", failed == 0)
	if v, ok := metricValue(after, "upwatch_scheduler_skipped_ticks_total", nil); ok {
		r.note("scheduler skipped ticks (whole run): %.0f", v)
	}

	// NFR-2: peak RSS, average CPU, DB connections.
	if rssErr != nil {
		t.Logf("WARNING: peak RSS not measured: %v", rssErr)
		r.skip("peak RSS (VmHWM)", "≤ 150 MiB", "not measured: "+rssErr.Error())
	} else {
		r.add("peak RSS (VmHWM)", fmt.Sprintf("%.1f MiB", float64(rss)/(1024*1024)), "≤ 150 MiB", rss <= maxRSSBytes)
	}
	cpuBefore, ok1 := metricValue(before, "process_cpu_seconds_total", nil)
	cpuAfter, ok2 := metricValue(after, "process_cpu_seconds_total", nil)
	if ok1 && ok2 {
		cores := (cpuAfter - cpuBefore) / elapsed.Seconds()
		r.add("average CPU", fmt.Sprintf("%.3f cores", cores), fmt.Sprintf("≤ %.1f cores", maxCPUCores), cores <= maxCPUCores)
	} else {
		t.Logf("WARNING: process_cpu_seconds_total is not exposed on %s", runtime.GOOS)
		r.skip("average CPU", fmt.Sprintf("≤ %.1f cores", maxCPUCores), "process_cpu_seconds_total not exposed")
	}
	if connsSeen {
		r.add("max DB pool connections", fmt.Sprintf("%.0f", maxConns), fmt.Sprintf("≤ %d (DB_MAX_CONNS)", dbMaxConns),
			maxConns <= dbMaxConns)
	} else {
		r.add("max DB pool connections", "metric missing", fmt.Sprintf("≤ %d (DB_MAX_CONNS)", dbMaxConns), false)
	}

	t.Log(r.String())
	for _, f := range r.failures() {
		t.Errorf("%s = %s, limit %s", f.name, f.value, f.limit)
	}
}

// checkCounts returns the minimum and maximum number of checks per site
// stored in [from, to), and the number of failed checks of the whole run.
func checkCounts(t *testing.T, dsn string, from, to time.Time) (minChecks, maxChecks int, failed int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var sites int
	err = conn.QueryRow(ctx, `
		SELECT count(*), coalesce(min(n), 0), coalesce(max(n), 0)
		FROM (SELECT s.id, count(c.id) AS n
		      FROM sites s
		      LEFT JOIN checks c ON c.site_id = s.id AND c.checked_at >= $1 AND c.checked_at < $2
		      GROUP BY s.id) per_site`, from, to).Scan(&sites, &minChecks, &maxChecks)
	if err != nil {
		t.Fatalf("count checks per site: %v", err)
	}
	if sites != siteCount {
		t.Fatalf("%d sites in the database, want %d", sites, siteCount)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM checks WHERE NOT success`).Scan(&failed); err != nil {
		t.Fatalf("count failed checks: %v", err)
	}
	return minChecks, maxChecks, failed
}
