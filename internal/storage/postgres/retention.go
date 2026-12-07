package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/sergeosn/upwatch/internal/retention"
)

// Store is the retention job's store.
var _ retention.Store = (*Store)(nil)

// DeleteChecksBefore implements retention.Store (FR-30): it deletes at most
// batch checks with checked_at < t in one transaction and returns how many
// were deleted.
func (s *Store) DeleteChecksBefore(ctx context.Context, t time.Time, batch int) (int64, error) {
	n, err := s.deleteBatch(ctx,
		`DELETE FROM checks
		 WHERE id IN (SELECT id FROM checks WHERE checked_at < $1 LIMIT $2)`, t, batch)
	if err != nil {
		return 0, fmt.Errorf("delete checks before %s: %w", t.Format(time.RFC3339), err)
	}
	return n, nil
}

// DeleteNotificationsBefore implements retention.Store (FR-30): it deletes at
// most batch notifications in state sent or failed with created_at < t in one
// transaction and returns how many were deleted. Pending notifications are
// never deleted.
func (s *Store) DeleteNotificationsBefore(ctx context.Context, t time.Time, batch int) (int64, error) {
	n, err := s.deleteBatch(ctx,
		`DELETE FROM notifications
		 WHERE id IN (SELECT id FROM notifications
		              WHERE state <> 'pending' AND created_at < $1 LIMIT $2)`, t, batch)
	if err != nil {
		return 0, fmt.Errorf("delete notifications before %s: %w", t.Format(time.RFC3339), err)
	}
	return n, nil
}

// deleteBatch runs one DELETE statement with arguments (t, batch) in its own
// transaction and returns the number of rows it affected. A non-positive batch
// deletes nothing.
func (s *Store) deleteBatch(ctx context.Context, sql string, t time.Time, batch int) (int64, error) {
	if batch <= 0 {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() {
		// After a successful commit Rollback is a no-op returning ErrTxClosed.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	tag, err := tx.Exec(ctx, sql, t, batch)
	if err != nil {
		return 0, fmt.Errorf("delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return tag.RowsAffected(), nil
}
