// Package scheduler claims due sites and runs their checks on a fixed-size
// worker pool (SPEC §5.1, §8.2).
package scheduler

import (
	"context"
	"time"

	"github.com/sergeosn/upwatch/internal/checker"
	"github.com/sergeosn/upwatch/internal/domain"
)

// Job is one claimed site waiting to be checked (SPEC §5.2).
type Job struct {
	Target    checker.Target
	ClaimedAt time.Time
	DueAt     time.Time // previous next_check_at, for lag metric
}

// JobSource hands out due sites (SPEC §5.2).
type JobSource interface {
	// ClaimDue atomically selects up to limit due sites ordered by next_check_at,
	// sets next_check_at = now + interval, and returns them.
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]Job, error)
	// Release sets next_check_at = at for the given sites (unstarted jobs at shutdown).
	Release(ctx context.Context, siteIDs []int64, at time.Time) error
}

// ResultProcessor persists the result of a finished check (SPEC §5.2).
type ResultProcessor interface {
	Process(ctx context.Context, r domain.CheckResult) error
}

// Checker runs one check. It is satisfied by checker.Checker; declared here so
// the pool depends only on what it uses (consumer-side interface).
type Checker interface {
	Check(ctx context.Context, t checker.Target) (domain.CheckResult, error)
}
