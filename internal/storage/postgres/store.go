// Package postgres implements the storage interfaces on PostgreSQL (SPEC §5.1, §6).
// It is the only package that imports pgx.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sergeosn/upwatch/internal/clock"
)

// connectRetryInterval is the pause between connection attempts (SPEC §12.1 step 3).
const connectRetryInterval = time.Second

// ErrInvalidPoolSize is returned by Connect when maxConns is not positive.
var ErrInvalidPoolSize = errors.New("invalid pool size")

// Store is the PostgreSQL-backed storage. It is safe for concurrent use.
type Store struct {
	pool  *pgxpool.Pool
	clock clock.Clock
}

// Option customizes a Store built by Connect.
type Option func(*Store)

// WithClock sets the time source used for every timestamp the store writes.
// The default is clock.Real().
func WithClock(c clock.Clock) Option {
	return func(s *Store) { s.clock = c }
}

// Connect opens a connection pool to dsn with at most maxConns connections and
// pings it, retrying every second until connectTimeout has elapsed (SPEC §12.1
// step 3). Errors never contain the DSN password.
func Connect(
	ctx context.Context,
	dsn string,
	maxConns int,
	connectTimeout time.Duration,
	logger *slog.Logger,
	opts ...Option,
) (*Store, error) {
	if maxConns < 1 || maxConns > math.MaxInt32 {
		return nil, fmt.Errorf("%w: max connections %d", ErrInvalidPoolSize, maxConns)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// pgconn redacts the password in parse errors.
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = int32(maxConns)

	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	var lastErr error
	for attempt := 1; ; attempt++ {
		pool, err := tryConnect(ctx, cfg)
		if err == nil {
			s := &Store{pool: pool, clock: clock.Real()}
			for _, o := range opts {
				o(s)
			}
			return s, nil
		}
		if lastErr == nil || ctx.Err() == nil {
			lastErr = err
		}
		logger.WarnContext(ctx, "database not reachable, retrying",
			slog.Int("attempt", attempt), slog.String("error", lastErr.Error()))

		timer := time.NewTimer(connectRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("connect to database: gave up after %s and %d attempts: %w",
				connectTimeout, attempt, errors.Join(lastErr, ctx.Err()))
		case <-timer.C:
		}
	}
}

// tryConnect makes one attempt to build a pool and ping the server.
func tryConnect(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}

// Ping checks that the database answers (used by /readyz, FR-27).
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}

// Close releases every pooled connection. It blocks until all acquired
// connections are returned.
func (s *Store) Close() { s.pool.Close() }
