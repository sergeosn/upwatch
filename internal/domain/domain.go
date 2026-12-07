// Package domain holds the plain data types shared by every upwatch component.
//
// It depends only on the standard library; other internal packages depend on it,
// never the other way round (SPEC §5.1).
package domain

import "time"

// Status is the monitored state of a site.
type Status string

// Site statuses (SPEC §6.1, §8.4).
const (
	StatusUnknown Status = "unknown"
	StatusUp      Status = "up"
	StatusDown    Status = "down"
)

// Valid reports whether s is one of the defined statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusUnknown, StatusUp, StatusDown:
		return true
	default:
		return false
	}
}

// ErrorKind classifies a failed check (FR-13). The empty value means success.
type ErrorKind string

// Error kinds (FR-13). ErrorKindNone is used for successful checks.
const (
	ErrorKindNone             ErrorKind = ""
	ErrorKindTimeout          ErrorKind = "timeout"
	ErrorKindDNS              ErrorKind = "dns"
	ErrorKindConnection       ErrorKind = "connection"
	ErrorKindTLS              ErrorKind = "tls"
	ErrorKindHTTPStatus       ErrorKind = "http_status"
	ErrorKindTooManyRedirects ErrorKind = "too_many_redirects"
	ErrorKindBlockedAddress   ErrorKind = "blocked_address"
	ErrorKindOther            ErrorKind = "other"
)

// Valid reports whether k is ErrorKindNone or one of the FR-13 error kinds.
func (k ErrorKind) Valid() bool {
	switch k {
	case ErrorKindNone, ErrorKindTimeout, ErrorKindDNS, ErrorKindConnection, ErrorKindTLS,
		ErrorKindHTTPStatus, ErrorKindTooManyRedirects, ErrorKindBlockedAddress, ErrorKindOther:
		return true
	default:
		return false
	}
}

// CheckResult is the outcome of one check as produced by the checker (SPEC §5.2).
type CheckResult struct {
	SiteID       int64
	CheckedAt    time.Time // start of first attempt, UTC
	Success      bool
	StatusCode   int           // 0 = no response
	ResponseTime time.Duration // < 0 = not measured
	ErrorKind    ErrorKind
	Error        string
	Attempts     int
}

// Check is a stored row of the checks table (SPEC §6.2). Nullable columns are pointers.
type Check struct {
	ID             int64
	SiteID         int64
	CheckedAt      time.Time
	Success        bool
	StatusCode     *int
	ResponseTimeMS *int
	ErrorKind      *ErrorKind
	Error          *string
	Attempts       int
}

// Site is a stored row of the sites table (SPEC §6.1) plus its most recent check.
type Site struct {
	ID                   int64
	Name                 string
	URL                  string
	IntervalSeconds      int
	TimeoutSeconds       int
	Enabled              bool
	Status               Status
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	StreakStartedAt      *time.Time
	Flapping             bool
	StatusChangedAt      *time.Time
	LastCheckedAt        *time.Time
	NextCheckAt          time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
	LastCheck            *Check // nil before the first check
}

// NewSite holds the validated, defaulted fields of a site to create (FR-1).
type NewSite struct {
	Name            string
	URL             string
	IntervalSeconds int
	TimeoutSeconds  int
	Enabled         bool
}

// SiteUpdate holds the validated fields of a partial site update (FR-6).
// A nil field is left unchanged; an update with every field nil changes nothing.
type SiteUpdate struct {
	Name            *string
	IntervalSeconds *int
	TimeoutSeconds  *int
	Enabled         *bool
}

// SiteFilter narrows a site listing. A nil field means "no filter".
type SiteFilter struct {
	Status  *Status
	Enabled *bool
}

// Page selects one page of a cursor-paginated listing (SPEC §7.3).
type Page struct {
	Limit int
	After *Cursor // nil = first page
}

// Cursor is the sort key of the last item of the previous page (SPEC §7.3).
// T is zero for listings ordered by ID only.
type Cursor struct {
	ID int64
	T  time.Time
}
