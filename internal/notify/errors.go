package notify

import (
	"context"
	"fmt"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// Notifier delivers a rendered notification (SPEC §5.2).
type Notifier interface {
	// Send delivers text. It returns nil on success, a *PermanentError for
	// non-retryable failures, a *RetryAfterError when the server asks to wait,
	// or any other error for retryable failures.
	Send(ctx context.Context, text string) error
}

// PermanentError is a non-retryable delivery failure (SPEC §9.2: HTTP 400, 401,
// 403, 404). Its Error text is stored as notifications.last_error.
type PermanentError struct {
	Status      int    // HTTP status code
	Description string // the API's error description
}

// Error returns "telegram <code>: <description>" (SPEC §9.2).
func (e *PermanentError) Error() string {
	return fmt.Sprintf("telegram %d: %s", e.Status, e.Description)
}

// RetryAfterError asks the dispatcher to retry no earlier than After
// (SPEC §9.2: HTTP 429 with parameters.retry_after).
type RetryAfterError struct {
	After time.Duration
}

// Error returns "telegram 429: retry after <duration>".
func (e *RetryAfterError) Error() string {
	return fmt.Sprintf("telegram 429: retry after %s", e.After)
}

// meta is the notification metadata the dispatcher attaches to the Send context
// (PLAN S-2), so that Send keeps its normative signature.
type meta struct {
	kind   domain.NotificationKind
	siteID int64
}

type metaKey struct{}

// WithMeta returns a copy of ctx carrying the kind and site of the notification
// being sent. The log notifier reads it (FR-23 AC1).
func WithMeta(ctx context.Context, kind domain.NotificationKind, siteID int64) context.Context {
	return context.WithValue(ctx, metaKey{}, meta{kind: kind, siteID: siteID})
}

// metaFrom returns the metadata attached by WithMeta; ok is false if there is none.
func metaFrom(ctx context.Context) (m meta, ok bool) {
	m, ok = ctx.Value(metaKey{}).(meta)
	return m, ok
}
