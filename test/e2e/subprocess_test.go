//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

// upwatchBin is the binary built once by TestMain for the subprocess
// scenarios (E2E-4). It is set before any test runs and never changed.
var upwatchBin string

// mainE2E builds the upwatch binary into a temporary directory, then runs
// the tests against a shared PostgreSQL container.
func mainE2E(m *testing.M) int {
	dir, err := os.MkdirTemp("", "upwatch-e2e-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: temp dir: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	upwatchBin = filepath.Join(dir, "upwatch")
	build := exec.CommandContext(context.Background(), "go", "build", "-o", upwatchBin, "github.com/sergeosn/upwatch/cmd/upwatch") //nolint:gosec // G204: fixed command, path from MkdirTemp.
	build.Stdout = os.Stderr
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: build upwatch: %v\n", err)
		return 1
	}
	return pgtest.Main(m, &testDB)
}

// process is one upwatch binary running as a child process.
type process struct {
	cmd  *exec.Cmd
	api  *apiClient
	logs *syncBuffer
	done chan struct{} // closed when the process has exited
	err  error         // result of cmd.Wait, valid after done is closed
}

// subprocessEnv is the environment of an E2E-4 process: the common e2e
// configuration of SPEC §13.3 as UPWATCH_* variables. Unlike the in-process
// harness it goes through config.Load, so every value is within the §11
// ranges (PLAN S-1).
func subprocessEnv(tgm *fakeTelegram) []string {
	vars := map[string]string{
		"DATABASE_URL":         testDB.DSN(),
		"HTTP_ADDR":            "127.0.0.1:0",
		"SSRF_ALLOW_PRIVATE":   "true",
		"MIN_INTERVAL":         "1s",
		"DEFAULT_TIMEOUT":      "1s",
		"CHECK_RETRIES":        "0",
		"FAILURE_THRESHOLD":    "3",
		"RECOVERY_THRESHOLD":   "2",
		"FLAP_THRESHOLD":       "0",
		"TELEGRAM_API_URL":     tgm.URL(),
		"TELEGRAM_BOT_TOKEN":   fakeTelegramToken,
		"TELEGRAM_CHAT_ID":     fakeTelegramChatID,
		"NOTIFY_POLL_INTERVAL": "100ms",
		"NOTIFY_BACKOFF_BASE":  "100ms",
		"NOTIFY_BACKOFF_MAX":   "1s",
		"SHUTDOWN_TIMEOUT":     "5s",
	}
	env := make([]string, 0, len(vars))
	for k, v := range vars {
		env = append(env, "UPWATCH_"+k+"="+v)
	}
	return env
}

// startProcess runs `upwatch serve` with env, waits until it logs its
// listen address and /readyz answers 200, and registers a cleanup that
// stops it (SIGTERM, then SIGKILL) and prints its logs when the test fails.
func startProcess(t *testing.T, env []string) *process {
	t.Helper()
	logs := &syncBuffer{}
	// Not tied to the test context: the cleanup stops the process itself,
	// gracefully, after the test context is already done.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), upwatchBin, "serve") //nolint:gosec // G204: binary built by TestMain.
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
		p.terminate(t)
		if t.Failed() {
			t.Logf("upwatch pid %d logs:\n%s", cmd.Process.Pid, logs.String())
		}
	})

	var addr string
	waitFor(t, startTimeout, func() bool {
		select {
		case <-p.done:
			t.Fatalf("upwatch exited before start: %v", p.err)
		default:
		}
		addr = startedAddr(logs.String())
		return addr != ""
	})
	p.api = &apiClient{t: t, base: "http://" + addr}
	waitFor(t, startTimeout, func() bool {
		code, _ := p.api.do(http.MethodGet, "/readyz", nil)
		return code == http.StatusOK
	})
	return p
}

// startedAddr returns the addr field of the JSON log line msg="started", or
// "" when the process has not logged it yet.
func startedAddr(logs string) string {
	sc := bufio.NewScanner(strings.NewReader(logs))
	for sc.Scan() {
		var line struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if json.Unmarshal(sc.Bytes(), &line) == nil && line.Msg == "started" && line.Addr != "" {
			return line.Addr
		}
	}
	return ""
}

// kill sends SIGKILL, as a crash would, and waits until the process is gone.
func (p *process) kill(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL upwatch: %v", err)
	}
	select {
	case <-p.done:
	case <-time.After(stopTimeout):
		t.Fatalf("upwatch did not exit within %v after SIGKILL", stopTimeout)
	}
}

// terminate stops a still running process gracefully, falling back to
// SIGKILL after stopTimeout. A process that already exited is left alone.
func (p *process) terminate(t *testing.T) {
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
