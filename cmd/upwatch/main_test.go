package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/app"
	"github.com/sergeosn/upwatch/internal/config"
)

const (
	secretPassword = "s3cretpw"
	unreachableDSN = "postgres://u:" + secretPassword + "@127.0.0.1:1/db?sslmode=disable"
)

// syncBuffer is a goroutine-safe bytes.Buffer.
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

// envOf returns a LookupEnv over m.
func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// harness is a cli whose side effects are recorded instead of performed.
type harness struct {
	cli
	stdout, stderr syncBuffer
	sigs           chan os.Signal
	exited         chan int
}

func newHarness(env map[string]string) *harness {
	h := &harness{sigs: make(chan os.Signal, 2), exited: make(chan int, 1)}
	h.cli = cli{
		stdout:    &h.stdout,
		stderr:    &h.stderr,
		lookupEnv: envOf(env),
		runApp: func(context.Context, config.Config, app.BuildInfo, ...app.Option) error {
			return errors.New("runApp not set by the test")
		},
		signals: func() (<-chan os.Signal, func()) { return h.sigs, func() {} },
		exit:    func(code int) { h.exited <- code },
	}
	return h
}

// validEnv is the minimal valid configuration.
func validEnv() map[string]string {
	return map[string]string{"UPWATCH_DATABASE_URL": unreachableDSN}
}

// FR-35 AC2: version prints one line matching the spec's regex and exits 0.
func TestVersion(t *testing.T) {
	t.Parallel()
	h := newHarness(nil) // needs no configuration (DATABASE_URL unset)
	if code := h.run(t.Context(), []string{"version"}); code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, h.stderr.String())
	}
	re := regexp.MustCompile(`^upwatch \S+ \(commit \S+, built \S+, go1\.\d+(\.\d+)?\)$`)
	out := h.stdout.String()
	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("output is not exactly one line: %q", out)
	}
	if line := strings.TrimSuffix(out, "\n"); !re.MatchString(line) {
		t.Errorf("version line %q does not match %s", line, re)
	}
	if !strings.HasPrefix(out, "upwatch "+version+" (commit "+commit+", built "+date+", ") {
		t.Errorf("version line %q does not carry the build variables", out)
	}
}

// shortAPIToken is a 31-character API_TOKEN, one short of the minimum
// (FR-29 AC2).
const shortAPIToken = "0123456789abcdef0123456789abcde"

// FR-35 AC1, FR-31 AC1–AC3: usage and configuration errors exit 2 with a
// message on stderr.
func TestUsageAndConfigErrors(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	unknownKey := filepath.Join(t.TempDir(), "unknown.yaml")
	if err := os.WriteFile(unknownKey, []byte("no_such_key: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantStderr []string
	}{
		{"unknown command", []string{"nope"}, validEnv(), []string{`unknown command "nope"`, "Usage:"}},
		{"serve without DATABASE_URL", []string{"serve"}, nil, []string{"invalid configuration", "DATABASE_URL"}},
		{"no args without DATABASE_URL", nil, nil, []string{"DATABASE_URL"}},
		{"invalid value", []string{"serve"}, map[string]string{
			"UPWATCH_DATABASE_URL": unreachableDSN, "UPWATCH_WORKER_COUNT": "0",
		}, []string{"WORKER_COUNT"}},
		{"API_TOKEN too short", []string{"serve"}, map[string]string{
			"UPWATCH_DATABASE_URL": unreachableDSN, "UPWATCH_API_TOKEN": shortAPIToken,
		}, []string{"API_TOKEN", "at least 32 characters"}},
		{"missing -config file", []string{"serve", "-config", missing}, validEnv(), []string{"missing.yaml"}},
		{"missing UPWATCH_CONFIG_FILE", []string{"healthcheck"}, map[string]string{
			"UPWATCH_DATABASE_URL": unreachableDSN, "UPWATCH_CONFIG_FILE": missing,
		}, []string{"missing.yaml"}},
		{"unknown YAML key", []string{"serve", "-config", unknownKey}, validEnv(), []string{"no_such_key"}},
		{"bad flag", []string{"serve", "-nope"}, validEnv(), []string{"-nope"}},
		{"serve extra argument", []string{"serve", "extra"}, validEnv(), []string{`unexpected argument "extra"`}},
		{"healthcheck extra argument", []string{"healthcheck", "x"}, validEnv(), []string{`unexpected argument "x"`}},
		{"version extra argument", []string{"version", "x"}, nil, []string{`unexpected argument "x"`}},
		{"migrate without subcommand", []string{"migrate"}, validEnv(), []string{"missing subcommand"}},
		{"migrate unknown subcommand", []string{"migrate", "sideways"}, validEnv(), []string{`unknown subcommand "sideways"`}},
		{"migrate extra argument", []string{"migrate", "up", "x"}, validEnv(), []string{`unexpected argument "x"`}},
		{"migrate bad flag after subcommand", []string{"migrate", "up", "-nope"}, validEnv(), []string{"-nope"}},
		{"migrate without DATABASE_URL", []string{"migrate", "status"}, nil, []string{"DATABASE_URL"}},
		{"migrate missing config after subcommand", []string{"migrate", "status", "-config", missing}, validEnv(), []string{"missing.yaml"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(tt.env)
			h.runApp = func(context.Context, config.Config, app.BuildInfo, ...app.Option) error {
				t.Error("runApp called despite a usage or configuration error")
				return nil
			}
			if code := h.run(t.Context(), tt.args); code != exitUsage {
				t.Errorf("exit code = %d, want 2", code)
			}
			stderr := h.stderr.String()
			for _, want := range tt.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q:\n%s", want, stderr)
				}
			}
			if strings.Contains(stderr, secretPassword) {
				t.Errorf("stderr contains the password:\n%s", stderr)
			}
			if strings.Contains(stderr, shortAPIToken) {
				t.Errorf("stderr contains the API token:\n%s", stderr)
			}
			if h.stdout.String() != "" {
				t.Errorf("stdout = %q, want empty", h.stdout.String())
			}
		})
	}
}

func TestHelp(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"serve", "-h"}, {"version", "-h"}} {
		h := newHarness(nil)
		if code := h.run(t.Context(), args); code != exitOK {
			t.Errorf("%v: exit code = %d, want 0", args, code)
		}
	}
	h := newHarness(nil)
	h.run(t.Context(), []string{"help"})
	if !strings.Contains(h.stdout.String(), "Usage:") {
		t.Errorf("help output lacks usage:\n%s", h.stdout.String())
	}
}

// serve passes the loaded configuration and build info to app.Run and maps
// its result to the exit code (FR-33 AC5); no arguments means serve.
func TestServeExitCodes(t *testing.T) {
	t.Parallel()
	cfgFile := filepath.Join(t.TempDir(), "upwatch.yaml")
	if err := os.WriteFile(cfgFile, []byte("worker_count: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		args     []string
		runErr   error
		wantCode int
	}{
		{"no args", nil, nil, exitOK},
		{"serve", []string{"serve"}, nil, exitOK},
		{"serve with -config", []string{"serve", "-config", cfgFile}, nil, exitOK},
		{"run fails", []string{"serve"}, app.ErrShutdownTimeout, exitFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(validEnv())
			var got config.Config
			var gotInfo app.BuildInfo
			h.runApp = func(_ context.Context, cfg config.Config, info app.BuildInfo, _ ...app.Option) error {
				got, gotInfo = cfg, info
				return tt.runErr
			}
			if code := h.run(t.Context(), tt.args); code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d; stderr:\n%s", code, tt.wantCode, h.stderr.String())
			}
			if got.DatabaseURL != unreachableDSN {
				t.Errorf("DatabaseURL = %q, want the env value", got.DatabaseURL)
			}
			if gotInfo != (app.BuildInfo{Version: version, Commit: commit, Date: date}) {
				t.Errorf("BuildInfo = %+v", gotInfo)
			}
			if len(tt.args) > 1 && got.WorkerCount != 7 {
				t.Errorf("WorkerCount = %d, want 7 from the -config file", got.WorkerCount)
			}
			if tt.runErr != nil && !strings.Contains(h.stderr.String(), tt.runErr.Error()) {
				t.Errorf("stderr lacks the Run error:\n%s", h.stderr.String())
			}
		})
	}
}

// SPEC §12.2: the first signal cancels the run context (graceful shutdown);
// Run returning nil afterwards exits 0.
func TestServeFirstSignalStartsShutdown(t *testing.T) {
	t.Parallel()
	h := newHarness(validEnv())
	h.runApp = func(ctx context.Context, _ config.Config, _ app.BuildInfo, _ ...app.Option) error {
		h.sigs <- syscall.SIGTERM
		<-ctx.Done()
		return nil
	}
	if code := h.run(t.Context(), []string{"serve"}); code != exitOK {
		t.Fatalf("exit code = %d, want 0", code)
	}
	select {
	case code := <-h.exited:
		t.Errorf("exit(%d) called after a single signal", code)
	default:
	}
}

// SPEC §12.2: a second signal during shutdown exits 1 immediately.
func TestServeSecondSignalExits(t *testing.T) {
	t.Parallel()
	h := newHarness(validEnv())
	var exitCode int
	h.runApp = func(ctx context.Context, _ config.Config, _ app.BuildInfo, _ ...app.Option) error {
		h.sigs <- syscall.SIGINT
		<-ctx.Done() // shutdown in progress
		h.sigs <- syscall.SIGINT
		exitCode = <-h.exited // os.Exit would end the process here
		return nil
	}
	h.run(t.Context(), []string{"serve"})
	if exitCode != exitFailure {
		t.Errorf("exit code on second signal = %d, want 1", exitCode)
	}
	if !strings.Contains(h.stderr.String(), "exiting immediately") {
		t.Errorf("stderr lacks the immediate-exit message:\n%s", h.stderr.String())
	}
}

// A cancelled parent context also stops serve.
func TestServeParentContextCancelled(t *testing.T) {
	t.Parallel()
	h := newHarness(validEnv())
	ctx, cancel := context.WithCancel(t.Context())
	h.runApp = func(ctx context.Context, _ config.Config, _ app.BuildInfo, _ ...app.Option) error {
		cancel()
		<-ctx.Done()
		return nil
	}
	if code := h.run(ctx, nil); code != exitOK {
		t.Fatalf("exit code = %d, want 0", code)
	}
}

// listenerEnv returns a valid env with HTTP_ADDR on port.
func listenerEnv(port string) map[string]string {
	env := validEnv()
	env["UPWATCH_HTTP_ADDR"] = ":" + port
	return env
}

// startTarget serves h on a loopback port and returns the port.
func startTarget(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// freePort returns a loopback port with nothing listening on it.
func freePort(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// FR-35 AC3: healthcheck exits 0 on 200 from /healthz on the configured port,
// and 1 on another status, when nothing listens, or after 2 s.
func TestHealthcheck(t *testing.T) {
	t.Parallel()

	t.Run("healthy", func(t *testing.T) {
		t.Parallel()
		var path string
		port := startTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path = r.Method + " " + r.URL.Path
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		h := newHarness(listenerEnv(port))
		if code := h.run(t.Context(), []string{"healthcheck"}); code != exitOK {
			t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, h.stderr.String())
		}
		if path != "GET /healthz" {
			t.Errorf("request = %q, want GET /healthz", path)
		}
	})

	t.Run("unhealthy status", func(t *testing.T) {
		t.Parallel()
		port := startTarget(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		h := newHarness(listenerEnv(port))
		if code := h.run(t.Context(), []string{"healthcheck"}); code != exitFailure {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(h.stderr.String(), "status 503") {
			t.Errorf("stderr lacks the status:\n%s", h.stderr.String())
		}
	})

	t.Run("nothing listens", func(t *testing.T) {
		t.Parallel()
		h := newHarness(listenerEnv(freePort(t)))
		if code := h.run(t.Context(), []string{"healthcheck"}); code != exitFailure {
			t.Fatalf("exit code = %d, want 1", code)
		}
	})

	t.Run("slower than 2s", func(t *testing.T) {
		t.Parallel()
		port := startTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		h := newHarness(listenerEnv(port))
		start := time.Now()
		if code := h.run(t.Context(), []string{"healthcheck"}); code != exitFailure {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if elapsed := time.Since(start); elapsed < healthcheckTimeout || elapsed > healthcheckTimeout+time.Second {
			t.Errorf("healthcheck took %v, want about %v", elapsed, healthcheckTimeout)
		}
	})
}

// FR-35 AC4: migrate status with an unreachable database exits 1 after
// DB_CONNECT_TIMEOUT, without leaking the password (NFR-9).
func TestMigrateUnreachableDatabase(t *testing.T) {
	t.Parallel()
	env := validEnv()
	env["UPWATCH_DB_CONNECT_TIMEOUT"] = "1s"
	h := newHarness(env)
	start := time.Now()
	if code := h.run(t.Context(), []string{"migrate", "status"}); code != exitFailure {
		t.Fatalf("exit code = %d, want 1; stderr:\n%s", code, h.stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("migrate took %v, want about DB_CONNECT_TIMEOUT (1s)", elapsed)
	}
	stderr := h.stderr.String()
	if !strings.Contains(stderr, "migrate status") {
		t.Errorf("stderr lacks the failing command:\n%s", stderr)
	}
	if strings.Contains(stderr+h.stdout.String(), secretPassword) {
		t.Errorf("output contains the password:\n%s", stderr)
	}
}

// run wires the real process environment.
func TestRunWiresDefaults(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"version"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.HasPrefix(stdout.String(), "upwatch ") {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestOSSignals(t *testing.T) {
	t.Parallel()
	ch, stop := osSignals()
	defer stop()
	if ch == nil {
		t.Fatal("nil signal channel")
	}
}
