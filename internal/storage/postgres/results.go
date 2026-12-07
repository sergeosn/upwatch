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
// single transaction (SPEC §8.5, FR-15 AC2, FR-19):
//
//  1. lock the site row (SELECT … FOR UPDATE); a missing or disabled site
//     rolls back and returns (false, nil), so a result for a site deleted or
//     paused after it was claimed is discarded (FR-7 AC4);
//  2. when flapWindow > 0, count the site's transitions in
//     (r.CheckedAt − flapWindow, r.CheckedAt] from incidents (SPEC §6.5);
//     otherwise pass 0;
//  3. call eval with the locked site and that count;
//  4. insert the checks row (checked_at = r.CheckedAt, FR-15 AC1);
//  5. update the site with the decision's next state,
//     last_checked_at = r.CheckedAt and updated_at = the store clock;
//  6. close the site's open incident (decision.CloseIncident, FR-17 AC2);
//  7. open a new incident (decision.OpenIncident, FR-17 AC1);
//  8. when decision.Notification is set, insert a pending notification with
//     eval's message, incident_id = the incident opened or closed by this
//     check (NULL when none) and created_at = next_attempt_at = the store
//     clock (FR-19).
//
// The site passed to eval has no LastCheck; its OpenIncidentStartedAt is the
// open incident's started_at, if any. A notification with an empty message is
// an error, so eval can abort the transaction by returning one (a failed
// render). Any error rolls the transaction back and is returned; the site
// state then stays as it was. A second open incident for one site violates
// incidents_one_open_per_site (FR-17 AC3) and is returned as such an error.
func (s *Store) RecordResult(
	ctx context.Context,
	r domain.CheckResult,
	flapWindow time.Duration,
	eval func(site domain.Site, transitionsInWindow int) (monitor.Decision, string),
) (applied bool, err error) {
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

	transitions := 0
	if flapWindow > 0 {
		if transitions, err = countTransitions(ctx, tx, r.SiteID, r.CheckedAt.Add(-flapWindow), r.CheckedAt); err != nil {
			return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
		}
	}

	decision, message := eval(site, transitions)
	if decision.Notification != nil && message == "" {
		return false, fmt.Errorf("record result for site %d: %s notification without a message",
			r.SiteID, *decision.Notification)
	}

	if err := insertCheckRow(ctx, tx, r); err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	now := s.clock.Now()
	if err := updateSiteState(ctx, tx, r, decision.Next, now); err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	incidentID, err := applyIncident(ctx, tx, r.SiteID, decision)
	if err != nil {
		return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
	}
	if decision.Notification != nil {
		if err := insertNotification(ctx, tx, r.SiteID, incidentID, *decision.Notification, message, now); err != nil {
			return false, fmt.Errorf("record result for site %d: %w", r.SiteID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("record result for site %d: commit: %w", r.SiteID, err)
	}
	return true, nil
}

// countTransitions counts the site's status transitions in the window
// (from, to] (SPEC §6.5): incidents started in it plus incidents closed as
// recovered in it.
func countTransitions(ctx context.Context, tx pgx.Tx, siteID int64, from, to time.Time) (int, error) {
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE started_at > $2 AND started_at <= $3)
		      + count(*) FILTER (WHERE close_reason = 'recovered' AND resolved_at > $2 AND resolved_at <= $3)
		 FROM incidents
		 WHERE site_id = $1 AND (started_at > $2 OR resolved_at > $2)`,
		siteID, from, to).Scan(&n); err != nil {
		return 0, fmt.Errorf("count transitions: %w", err)
	}
	return n, nil
}

// insertNotification enqueues a pending notification (SPEC §8.5, FR-19).
func insertNotification(ctx context.Context, tx pgx.Tx, siteID int64, incidentID *int64,
	kind domain.NotificationKind, message string, now time.Time,
) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO notifications (site_id, incident_id, kind, message, state, next_attempt_at, created_at)
		 VALUES ($1, $2, $3, $4, 'pending', $5, $5)`,
		siteID, incidentID, string(kind), message, now); err != nil {
		return fmt.Errorf("insert notification: %w", err)
	}
	return nil
}

// lockSite selects the site row FOR UPDATE together with the started_at of its
// open incident. found is false when the site does not exist.
func lockSite(ctx context.Context, tx pgx.Tx, id int64) (site domain.Site, found bool, err error) {
	var status string
	err = tx.QueryRow(ctx,
		`SELECT `+siteColumns+`,
		        (SELECT i.started_at FROM incidents i WHERE i.site_id = s.id AND i.resolved_at IS NULL)
		 FROM sites s WHERE s.id = $1 FOR UPDATE OF s`, id).
		Scan(append(siteDest(&site, &status), &site.OpenIncidentStartedAt)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Site{}, false, nil
	}
	if err != nil {
		return domain.Site{}, false, fmt.Errorf("lock site: %w", err)
	}
	site.Status = domain.Status(status)
	normalizeSiteTimes(&site)
	site.OpenIncidentStartedAt = utcPtr(site.OpenIncidentStartedAt)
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
// first the close, so a site never has two open incidents within the
// transaction. It returns the id of the incident opened, else of the one
// closed, else nil.
func applyIncident(ctx context.Context, tx pgx.Tx, siteID int64, d monitor.Decision) (*int64, error) {
	var id *int64
	if d.CloseIncident != nil {
		closed, err := closeOpenIncident(ctx, tx, siteID, *d.CloseIncident, domain.CloseReasonRecovered)
		if err != nil {
			return nil, err
		}
		id = closed
	}
	if d.OpenIncident != nil {
		var opened int64
		if err := tx.QueryRow(ctx,
			`INSERT INTO incidents (site_id, started_at, cause) VALUES ($1, $2, $3) RETURNING id`,
			siteID, d.OpenIncident.StartedAt, d.OpenIncident.Cause).Scan(&opened); err != nil {
			return nil, fmt.Errorf("open incident: %w", err)
		}
		id = &opened
	}
	return id, nil
}

// closeOpenIncident resolves the site's open incident, if any, at the given
// time with the given close reason. It returns the closed incident's id, or
// nil when none was open.
func closeOpenIncident(ctx context.Context, tx pgx.Tx, siteID int64, at time.Time, reason string) (*int64, error) {
	var id int64
	err := tx.QueryRow(ctx,
		`UPDATE incidents SET resolved_at = $2, close_reason = $3
		 WHERE site_id = $1 AND resolved_at IS NULL
		 RETURNING id`,
		siteID, at, reason).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close incident: %w", err)
	}
	return &id, nil
}

// Compile-time check that Store is a monitor result store.
var _ monitor.ResultStore = (*Store)(nil)
