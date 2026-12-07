package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/storage/postgres"
)

// Option customizes Run.
type Option func(*options)

// route is an extra HTTP route added with WithHandler.
type route struct {
	pattern string
	handler http.Handler
}

// connectFunc opens the storage. Run uses connectPostgres; package tests
// replace it to run without a database.
type connectFunc func(ctx context.Context, cfg config.Config, logger *slog.Logger, clk clock.Clock) (store, error)

type options struct {
	logWriter io.Writer
	routes    []route
	started   func(net.Addr)
	clock     clock.Clock
	connect   connectFunc
}

func defaultOptions() options {
	return options{
		logWriter: os.Stdout,
		clock:     clock.Real(),
		connect:   connectPostgres,
	}
}

// WithLogWriter sends log lines to w instead of standard output.
func WithLogWriter(w io.Writer) Option {
	return func(o *options) {
		if w != nil {
			o.logWriter = w
		}
	}
}

// WithHandler serves h at pattern (http.ServeMux syntax) next to the API.
// It exists for tests, e.g. a slow route for graceful-shutdown checks
// (FR-33 AC2).
func WithHandler(pattern string, h http.Handler) Option {
	return func(o *options) { o.routes = append(o.routes, route{pattern: pattern, handler: h}) }
}

// WithStartedHook calls fn with the bound HTTP address once the service is
// ready. Useful with HTTP_ADDR port 0.
func WithStartedHook(fn func(net.Addr)) Option {
	return func(o *options) { o.started = fn }
}

// WithClock sets the time source of every component instead of the system
// clock.
func WithClock(c clock.Clock) Option {
	return func(o *options) {
		if c != nil {
			o.clock = c
		}
	}
}

// connectPostgres connects to cfg.DatabaseURL with retries (SPEC §12.1 step 3).
func connectPostgres(ctx context.Context, cfg config.Config, logger *slog.Logger, clk clock.Clock) (store, error) {
	s, err := postgres.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBConnectTimeout, logger,
		postgres.WithClock(clk))
	if err != nil {
		// A nil *Store in a non-nil store interface would hide the failure.
		return nil, err
	}
	return s, nil
}
