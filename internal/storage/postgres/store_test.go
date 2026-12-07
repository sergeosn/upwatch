package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

const testPassword = "s3cretpw"

// closedPortDSN returns a DSN for a local TCP port that nothing listens on,
// so every connection attempt is refused at once.
func closedPortDSN(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return fmt.Sprintf("postgres://u:%s@%s/db?sslmode=disable", testPassword, addr)
}

func TestConnectClosedPortGivesUpAfterTimeout(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	dsn := closedPortDSN(t)

	const timeout = 2 * time.Second
	start := time.Now()
	s, err := Connect(t.Context(), dsn, 5, timeout, logger)
	elapsed := time.Since(start)

	if err == nil {
		s.Close()
		t.Fatal("Connect succeeded, want error")
	}
	if elapsed < timeout-200*time.Millisecond || elapsed > timeout+2*time.Second {
		t.Errorf("Connect returned after %s, want about %s", elapsed, timeout)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
	}
	// One attempt per second: the first at 0 s, then at ~1 s and ~2 s.
	if n := strings.Count(logs.String(), "database not reachable"); n < 2 {
		t.Errorf("logged %d retry warnings, want at least 2:\n%s", n, logs.String())
	}
	for name, text := range map[string]string{"error": err.Error(), "logs": logs.String()} {
		if strings.Contains(text, testPassword) {
			t.Errorf("%s contain the DSN password: %s", name, text)
		}
	}
}

func TestConnectStopsWhenParentContextIsCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	s, err := Connect(ctx, closedPortDSN(t), 5, time.Minute, slog.New(slog.DiscardHandler))
	if err == nil {
		s.Close()
		t.Fatal("Connect succeeded, want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v does not wrap context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Connect took %s after cancellation", elapsed)
	}
}

func TestConnectRejectsBadInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		dsn      string
		maxConns int
		wantIs   error
	}{
		{"zero pool size", "postgres://u:p@127.0.0.1:1/db", 0, ErrInvalidPoolSize},
		{"negative pool size", "postgres://u:p@127.0.0.1:1/db", -1, ErrInvalidPoolSize},
		{"malformed dsn", "postgres://u:" + testPassword + "@127.0.0.1:notaport/db", 5, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			s, err := Connect(t.Context(), tt.dsn, tt.maxConns, time.Minute, slog.New(slog.DiscardHandler))
			if err == nil {
				s.Close()
				t.Fatal("Connect succeeded, want error")
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("error %v, want %v", err, tt.wantIs)
			}
			if strings.Contains(err.Error(), testPassword) {
				t.Errorf("error contains the DSN password: %v", err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Errorf("bad input took %s to reject; want no retries", elapsed)
			}
		})
	}
}

func TestMigrateUnreachableDatabase(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{MigrateUp, MigrateDown, MigrateStatus} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			err := Migrate(t.Context(), closedPortDSN(t), cmd, &out)
			if err == nil {
				t.Fatal("Migrate succeeded, want error")
			}
			if strings.Contains(err.Error(), testPassword) {
				t.Errorf("error contains the DSN password: %v", err)
			}
			if out.Len() != 0 {
				t.Errorf("wrote %q on failure, want nothing", out.String())
			}
		})
	}
}

func TestMigrateUnknownCommand(t *testing.T) {
	t.Parallel()

	err := Migrate(t.Context(), closedPortDSN(t), "redo", &bytes.Buffer{})
	if !errors.Is(err, ErrUnknownMigrateCommand) {
		t.Fatalf("error %v, want ErrUnknownMigrateCommand", err)
	}
}
