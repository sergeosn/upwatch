package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/monitor"
)

// RecordResult stores one check result and the site state it causes in a
// single transaction (SPEC §8.5, FR-15 AC2):
//
//  1. lock the site row (SELECT … FOR UPDATE); a missing or disabled site
//     rolls back and returns (false, nil), so a result for a site deleted or
//     paused after it was claimed is discarded (FR-7 AC4);
//  2. call eval with the locked site;
//  3. insert the checks row (checked_at = r.CheckedAt, FR-15 AC1);
//  4. update the site with the decision's next state,
//     last_checked_at = r.CheckedAt and updated_at = the store clock;
//  5. close the site's open incident (decision.CloseIncident, FR-17 AC2);
//  6. open a new incident (decision.OpenIncident, FR-17 AC1).
//
// The site passed to eval has no LastCheck. Any error rolls the transaction
// back and is returned; the site state then stays as it was. A second open
// incident for one site violates incidents_one_open_per_site (FR-17 AC3) and
// is returned as such an error.
//
// Not yet implemented: transitionsInWindow is always 0 and flapWindow is
// ignored (flapping), the eval message is ignored and no notification is
// written (Stage 3).
func (s *Store) RecordResult(
	ctx context.Context,
	r domain.CheckResult,
	flapWindow time.Duration,
	eval func(site domain.Site, transitionsInWindow int) (monitor.Decision, string),
) (applied bool, err error) {
	_ = flapWindow // transitions in the window are counted from Stage 3.

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("record result for site %d: begin: %w", r.SiteID, err)
	}
	defer func() {
		// After a successful commit Rollback is a no-op returning ErrTxClosed.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	site, found, err := lockSite(ctx, tx, r.SiteID)
	if err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	if !found || !site.Enabled {
		return false, nil
	}

	decision, _ := eval(site, 0) // the message is stored with notifications (Stage 3).

	if err := insertCheckRow(ctx, tx, r); err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	if err := updateSiteState(ctx, tx, r, decision.Next, s.clock.Now()); err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	if err := applyIncident(ctx, tx, r.SiteID, decision); err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("record result for site %d: commit: %w", r.SiteID, err)
	}
	return true, nil
}

// lockSite selects the site row FOR UPDATE. found is false when it does not exist.
func lockSite(ctx context.Context, tx pgx.Tx, id int64) (site domain.Site, found bool, err error) {
	var status string
	err = tx.QueryRow(ctx,
		`SELECT `+siteColumns+` FROM sites s WHERE s.id = $1 FOR UPDATE`, id).
		Scan(siteDest(&site, &status)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Site{}, false, nil
	}
	if err != nil {
		return domain.Site{}, false, fmt.Errorf("lock site: %w", err)
	}
	site.Status = domain.Status(status)
	normalizeSiteTimes(&site)
	return site, true, nil
}

// insertCheckRow inserts the checks row of r. Unmeasured values are stored as
// NULL: status_code 0, negative response time, empty error kind and error.
func insertCheckRow(ctx context.Context, tx pgx.Tx, r domain.CheckResult) error {
	var (
		statusCode *int
		respMS     *int64
		errKind    *string
		errText    *string
	)
	if r.StatusCode != 0 {
		statusCode = &r.StatusCode
	}
	if r.ResponseTime >= 0 {
		ms := r.ResponseTime.Milliseconds()
		respMS = &ms
	}
	if r.ErrorKind != "" {
		k := string(r.ErrorKind)
		errKind = &k
	}
	if r.Error != "" {
		errText = &r.Error
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO checks (site_id, checked_at, success, status_code, response_time_ms, error_kind, error, attempts)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		r.SiteID, r.CheckedAt, r.Success, statusCode, respMS, errKind, errText, r.Attempts); err != nil {
		return fmt.Errorf("insert check: %w", err)
	}
	return nil
}

// updateSiteState writes the state machine's next state to the site row.
func updateSiteState(ctx context.Context, tx pgx.Tx, r domain.CheckResult, next monitor.SiteState, now time.Time) error {
	if _, err := tx.Exec(ctx,
		`UPDATE sites
		 SET status = $2, consecutive_failures = $3, consecutive_successes = $4,
		     streak_started_at = $5, flapping = $6, status_changed_at = $7,
		     last_checked_at = $8, updated_at = $9
		 WHERE id = $1`,
		r.SiteID, string(next.Status), next.ConsecutiveFailures, next.ConsecutiveSuccesses,
		next.StreakStartedAt, next.Flapping, next.StatusChangedAt,
		r.CheckedAt, now); err != nil {
		return fmt.Errorf("update site: %w", err)
	}
	return nil
}

// applyIncident closes and opens incidents as the decision says (SPEC §8.5):
// first the close, so a site never has two open incidents within the transaction.
func applyIncident(ctx context.Context, tx pgx.Tx, siteID int64, d monitor.Decision) error {
	if d.CloseIncident != nil {
		if err := closeOpenIncident(ctx, tx, siteID, *d.CloseIncident, domain.CloseReasonRecovered); err != nil {
			return err
		}
	}
	if d.OpenIncident != nil {
		if _, err := tx.Exec(ctx,
			`INSERT INTO incidents (site_id, started_at, cause) VALUES ($1, $2, $3)`,
			siteID, d.OpenIncident.StartedAt, d.OpenIncident.Cause); err != nil {
			return fmt.Errorf("open incident: %w", err)
		}
	}
	return nil
}

// closeOpenIncident resolves the site's open incident, if any, at the given
// time with the given close reason.
func closeOpenIncident(ctx context.Context, tx pgx.Tx, siteID int64, at time.Time, reason string) error {
	if _, err := tx.Exec(ctx,
		`UPDATE incidents SET resolved_at = $2, close_reason = $3
		 WHERE site_id = $1 AND resolved_at IS NULL`,
		siteID, at, reason); err != nil {
		return fmt.Errorf("close incident: %w", err)
	}
	return nil
}

// Compile-time check that Store is a monitor result store.
var _ monitor.ResultStore = (*Store)(nil)
