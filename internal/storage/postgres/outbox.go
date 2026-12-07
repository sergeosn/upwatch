package postgres

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/notify"
)

// Store is the dispatcher's outbox.
var _ notify.Outbox = (*Store)(nil)

// maxLastErrorBytes is the size limit of notifications.last_error (SPEC §6.4).
const maxLastErrorBytes = 512

// WithNextPending implements notify.Outbox (SPEC §5.2, §9.2) in one
// transaction:
//
//  1. lock the pending notification with the smallest id
//     (FOR UPDATE SKIP LOCKED, so a row another caller holds is skipped);
//     when there is none, commit and return (false, nil);
//  2. call fn with it;
//  3. write fn's Outcome: state, next_attempt_at, last_error (truncated to
//     512 bytes on a UTF-8 boundary; empty means NULL), attempts + 1 when
//     Outcome.Attempted, and sent_at = Outcome.NextAttemptAt when the state
//     is sent;
//  4. commit and return (true, nil).
//
// An error from fn, an invalid Outcome.State or a database error rolls the
// transaction back, leaving the row as it was, and is returned. The row lock
// is held while fn runs (SPEC §9.2).
func (s *Store) WithNextPending(
	ctx context.Context,
	fn func(n domain.Notification) (notify.Outcome, error),
) (ok bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("next pending notification: begin: %w", err)
	}
	defer func() {
		// After a successful commit Rollback is a no-op returning ErrTxClosed.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	n, found, err := lockNextPending(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("next pending notification: %w", err)
	}
	if !found {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("next pending notification: commit: %w", err)
		}
		return false, nil
	}

	out, err := fn(n)
	if err != nil {
		return false, fmt.Errorf("handle notification %d: %w", n.ID, err)
	}
	if err := applyOutcome(ctx, tx, n.ID, out); err != nil {
		return false, fmt.Errorf("handle notification %d: %w", n.ID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("handle notification %d: commit: %w", n.ID, err)
	}
	return true, nil
}

// lockNextPending selects and locks the oldest pending notification not locked
// by another transaction. found is false when there is none.
func lockNextPending(ctx context.Context, tx pgx.Tx) (n domain.Notification, found bool, err error) {
	var kind, state string
	err = tx.QueryRow(ctx,
		`SELECT id, site_id, incident_id, kind, message, state, attempts, next_attempt_at,
		        last_error, created_at, sent_at
		 FROM notifications
		 WHERE state = 'pending'
		 ORDER BY id
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED`).
		Scan(&n.ID, &n.SiteID, &n.IncidentID, &kind, &n.Message, &state, &n.Attempts,
			&n.NextAttemptAt, &n.LastError, &n.CreatedAt, &n.SentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Notification{}, false, nil
	}
	if err != nil {
		return domain.Notification{}, false, fmt.Errorf("lock oldest pending notification: %w", err)
	}
	n.Kind, n.State = domain.NotificationKind(kind), domain.NotificationState(state)
	n.NextAttemptAt, n.CreatedAt = n.NextAttemptAt.UTC(), n.CreatedAt.UTC()
	return n, true, nil
}

// applyOutcome writes out to the notification id.
func applyOutcome(ctx context.Context, tx pgx.Tx, id int64, out notify.Outcome) error {
	switch domain.NotificationState(out.State) {
	case domain.NotificationPending, domain.NotificationSent, domain.NotificationFailed:
	default:
		return fmt.Errorf("invalid outcome state %q", out.State)
	}
	var lastError *string
	if out.LastError != "" {
		e := truncateUTF8(out.LastError, maxLastErrorBytes)
		lastError = &e
	}
	attempted := 0
	if out.Attempted {
		attempted = 1
	}
	if _, err := tx.Exec(ctx,
		`UPDATE notifications
		 SET state = $2::text,
		     attempts = attempts + $3,
		     next_attempt_at = $4,
		     last_error = $5,
		     sent_at = CASE WHEN $2::text = 'sent' THEN $4 ELSE sent_at END
		 WHERE id = $1`,
		id, out.State, attempted, out.NextAttemptAt, lastError); err != nil {
		return fmt.Errorf("write outcome: %w", err)
	}
	return nil
}

// truncateUTF8 returns the longest prefix of s of at most limit bytes that does
// not split a UTF-8 sequence.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
