package httpapi

import (
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// apiTimeLayout is the timestamp format of SPEC §7.1: UTC, millisecond
// precision.
const apiTimeLayout = "2006-01-02T15:04:05.000Z"

// formatTime renders t in the API timestamp format.
func formatTime(t time.Time) string {
	return t.UTC().Format(apiTimeLayout)
}

// formatTimePtr renders t, or returns nil (JSON null) when t is nil.
func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// siteView is the site object of SPEC §7.4.1. Absent values are null, never
// omitted (SPEC §7.1), so no field has omitempty.
type siteView struct {
	ID                   int64      `json:"id"`
	Name                 string     `json:"name"`
	URL                  string     `json:"url"`
	IntervalSeconds      int        `json:"interval_seconds"`
	TimeoutSeconds       int        `json:"timeout_seconds"`
	Enabled              bool       `json:"enabled"`
	Status               string     `json:"status"`
	Flapping             bool       `json:"flapping"`
	ConsecutiveFailures  int        `json:"consecutive_failures"`
	ConsecutiveSuccesses int        `json:"consecutive_successes"`
	StatusChangedAt      *string    `json:"status_changed_at"`
	LastCheck            *checkView `json:"last_check"`
	NextCheckAt          string     `json:"next_check_at"`
	CreatedAt            string     `json:"created_at"`
	UpdatedAt            string     `json:"updated_at"`
}

// checkView is a check object as embedded in the site object (SPEC §7.4.1).
type checkView struct {
	ID             int64   `json:"id"`
	CheckedAt      string  `json:"checked_at"`
	Success        bool    `json:"success"`
	StatusCode     *int    `json:"status_code"`
	ResponseTimeMS *int    `json:"response_time_ms"`
	ErrorKind      *string `json:"error_kind"`
	Error          *string `json:"error"`
	Attempts       int     `json:"attempts"`
}

// newSiteView maps a stored site to its JSON view.
func newSiteView(s *domain.Site) siteView {
	return siteView{
		ID:                   s.ID,
		Name:                 s.Name,
		URL:                  s.URL,
		IntervalSeconds:      s.IntervalSeconds,
		TimeoutSeconds:       s.TimeoutSeconds,
		Enabled:              s.Enabled,
		Status:               string(s.Status),
		Flapping:             s.Flapping,
		ConsecutiveFailures:  s.ConsecutiveFailures,
		ConsecutiveSuccesses: s.ConsecutiveSuccesses,
		StatusChangedAt:      formatTimePtr(s.StatusChangedAt),
		LastCheck:            newCheckViewPtr(s.LastCheck),
		NextCheckAt:          formatTime(s.NextCheckAt),
		CreatedAt:            formatTime(s.CreatedAt),
		UpdatedAt:            formatTime(s.UpdatedAt),
	}
}

// newCheckViewPtr maps a stored check to its JSON view; nil stays nil (null).
func newCheckViewPtr(c *domain.Check) *checkView {
	if c == nil {
		return nil
	}
	v := newCheckView(c)
	return &v
}

// newCheckView maps a stored check to its JSON view.
func newCheckView(c *domain.Check) checkView {
	var kind *string
	if c.ErrorKind != nil {
		k := string(*c.ErrorKind)
		kind = &k
	}
	return checkView{
		ID:             c.ID,
		CheckedAt:      formatTime(c.CheckedAt),
		Success:        c.Success,
		StatusCode:     c.StatusCode,
		ResponseTimeMS: c.ResponseTimeMS,
		ErrorKind:      kind,
		Error:          c.Error,
		Attempts:       c.Attempts,
	}
}
