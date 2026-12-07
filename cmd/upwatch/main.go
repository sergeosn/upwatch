// Command upwatch is a self-hosted website uptime monitor.
//
// Usage:
//
//	upwatch [serve] [-config file]                  run the service (default)
//	upwatch migrate [-config file] up|down|status   run database migrations and exit
//	upwatch healthcheck [-config file]              probe /healthz on the local HTTP_ADDR port
//	upwatch version                                 print version information
//
// Exit codes: 0 success, 1 runtime failure, 2 usage or configuration error
// (SPEC FR-31, FR-33, FR-35).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/sergeosn/upwatch/internal/app"
	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/storage/postgres"
)

// Build information, set by the Makefile and the Dockerfile with
// -ldflags "-X main.version=… -X main.commit=… -X main.date=…".
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Exit codes (SPEC FR-31, FR-35).
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// healthcheckTimeout bounds the healthcheck request (FR-35 AC3).
const healthcheckTimeout = 2 * time.Second

const usage = `Usage:
  upwatch [serve] [-config file]                  run the service (default)
  upwatch migrate [-config file] up|down|status   run database migrations and exit
  upwatch healthcheck [-config file]              GET /healthz on the HTTP_ADDR port; exit 0 on 200
  upwatch version                                 print version information

The configuration file may also be given with UPWATCH_CONFIG_FILE; every
setting can be overridden with an UPWATCH_<NAME> environment variable.
`

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command in args and returns the process exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := cli{
		stdout:    stdout,
		stderr:    stderr,
		lookupEnv: os.LookupEnv,
		runApp:    app.Run,
		signals:   osSignals,
		exit:      os.Exit,
	}
	return c.run(ctx, args)
}

// cli holds the process environment of a command; tests replace parts of it.
type cli struct {
	stdout, stderr io.Writer
	lookupEnv      func(string) (string, bool)
	// runApp runs the service (app.Run).
	runApp func(ctx context.Context, cfg config.Config, info app.BuildInfo, opts ...app.Option) error
	// signals subscribes to SIGINT and SIGTERM; the returned func unsubscribes.
	signals func() (<-chan os.Signal, func())
	// exit terminates the process (os.Exit).
	exit func(code int)
}

func (c cli) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.serve(ctx, nil)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "serve":
		return c.serve(ctx, rest)
	case "migrate":
		return c.migrate(ctx, rest)
	case "healthcheck":
		return c.healthcheck(ctx, rest)
	case "version":
		return c.version(rest)
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(c.stdout, usage)
		return exitOK
	default:
		return c.usageError(fmt.Sprintf("unknown command %q", cmd))
	}
}

// usageError prints msg and the usage text to stderr and returns exitUsage.
func (c cli) usageError(msg string) int {
	_, _ = fmt.Fprintf(c.stderr, "upwatch: %s\n\n%s", msg, usage)
	return exitUsage
}

// flagSet returns a FlagSet for cmd with the -config flag.
func (c cli) flagSet(cmd string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("upwatch "+cmd, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	file := fs.String("config", "", "YAML configuration `file` (default $"+config.ConfigFileEnv+")")
	return fs, file
}

// parse parses args into fs. It returns false and the exit code when the
// command must stop: 0 for -h, 2 for a bad flag (already reported by fs).
func parse(fs *flag.FlagSet, args []string) (code int, ok bool) {
	err := fs.Parse(args)
	switch {
	case err == nil:
		return exitOK, true
	case errors.Is(err, flag.ErrHelp):
		return exitOK, false
	default:
		return exitUsage, false
	}
}

// loadConfig loads and validates the configuration (FR-31). On failure it
// reports the error on stderr; the caller exits with exitUsage.
func (c cli) loadConfig(file string) (config.Config, bool) {
	cfg, err := config.Load(config.LoadOptions{File: file, LookupEnv: c.lookupEnv})
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "upwatch: %v\n", err)
		return config.Config{}, false
	}
	return cfg, true
}

// commonConfig parses the flags of a command without positional arguments
// and loads the configuration.
func (c cli) commonConfig(cmd string, args []string) (config.Config, int, bool) {
	fs, file := c.flagSet(cmd)
	if code, ok := parse(fs, args); !ok {
		return config.Config{}, code, false
	}
	if fs.NArg() > 0 {
		return config.Config{}, c.usageError(fmt.Sprintf("%s: unexpected argument %q", cmd, fs.Arg(0))), false
	}
	cfg, ok := c.loadConfig(*file)
	if !ok {
		return config.Config{}, exitUsage, false
	}
	return cfg, exitOK, true
}

// serve runs the service until SIGINT/SIGTERM (SPEC §12). The first signal
// starts the graceful shutdown; a second one exits 1 at once. It returns 0
// after a clean shutdown and 1 when Run fails or the deadline is exceeded
// (FR-33 AC5).
func (c cli) serve(ctx context.Context, args []string) int {
	cfg, code, ok := c.commonConfig("serve", args)
	if !ok {
		return code
	}

	sigs, unsubscribe := c.signals()
	defer unsubscribe()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go c.watchSignals(sigs, cancel, done)

	if err := c.runApp(runCtx, cfg, buildInfo()); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "upwatch: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// watchSignals cancels the run on the first signal and exits the process
// with code 1 on the second (SPEC §12.2). It returns when done is closed.
func (c cli) watchSignals(sigs <-chan os.Signal, cancel context.CancelFunc, done <-chan struct{}) {
	select {
	case <-sigs:
		cancel()
	case <-done:
		return
	}
	select {
	case sig := <-sigs:
		_, _ = fmt.Fprintf(c.stderr, "upwatch: received %v during shutdown, exiting immediately\n", sig)
		c.exit(exitFailure)
	case <-done:
	}
}

// osSignals subscribes to SIGINT and SIGTERM.
func osSignals() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	return ch, func() { signal.Stop(ch) }
}

// migrate runs "migrate up|down|status" (FR-32 AC2). Flags may come before or
// after the subcommand. It waits for the database like serve does
// (DB_CONNECT_TIMEOUT) and exits 1 when it stays unreachable (FR-35 AC4).
func (c cli) migrate(ctx context.Context, args []string) int {
	fs, file := c.flagSet("migrate")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() == 0 {
		return c.usageError("migrate: missing subcommand (want up, down or status)")
	}
	command := fs.Arg(0)
	switch command {
	case postgres.MigrateUp, postgres.MigrateDown, postgres.MigrateStatus:
	default:
		return c.usageError(fmt.Sprintf("migrate: unknown subcommand %q (want up, down or status)", command))
	}
	if code, ok := parse(fs, fs.Args()[1:]); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return c.usageError(fmt.Sprintf("migrate: unexpected argument %q", fs.Arg(0)))
	}
	cfg, ok := c.loadConfig(*file)
	if !ok {
		return exitUsage
	}

	logger := app.NewLogger(c.stderr, cfg.LogLevel, cfg.LogFormat).With("component", "migrate")
	st, err := postgres.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBConnectTimeout, logger)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "upwatch: migrate %s: %v\n", command, err)
		return exitFailure
	}
	st.Close()

	if err := postgres.Migrate(ctx, cfg.DatabaseURL, command, c.stdout); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "upwatch: migrate %s: %v\n", command, err)
		return exitFailure
	}
	return exitOK
}

// healthcheck calls GET /healthz on 127.0.0.1 at the port of HTTP_ADDR with a
// 2 s timeout and exits 0 only on 200 (FR-35 AC3). It is the Docker
// HEALTHCHECK.
func (c cli) healthcheck(ctx context.Context, args []string) int {
	cfg, code, ok := c.commonConfig("healthcheck", args)
	if !ok {
		return code
	}
	_, port, err := net.SplitHostPort(cfg.HTTPAddr)
	if err != nil { // unreachable: Load validates host:port
		_, _ = fmt.Fprintf(c.stderr, "upwatch: healthcheck: HTTP_ADDR %q: %v\n", cfg.HTTPAddr, err)
		return exitUsage
	}
	if err := probe(ctx, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", healthcheckTimeout); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "upwatch: healthcheck: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// probe returns nil when url answers 200 within timeout.
func probe(ctx context.Context, url string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	// A dedicated transport: no proxy from the environment, no shared state.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return err // *url.Error already names the method and URL
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d, want 200", url, resp.StatusCode)
	}
	return nil
}

// version prints the build line of FR-35 AC2.
func (c cli) version(args []string) int {
	fs := flag.NewFlagSet("upwatch version", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return c.usageError(fmt.Sprintf("version: unexpected argument %q", fs.Arg(0)))
	}
	_, _ = fmt.Fprintf(c.stdout, "upwatch %s (commit %s, built %s, %s)\n", version, commit, date, runtime.Version())
	return exitOK
}

func buildInfo() app.BuildInfo {
	return app.BuildInfo{Version: version, Commit: commit, Date: date}
}
