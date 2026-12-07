package domain

import "time"

// Incident close reasons (SPEC §6.3, glossary).
const (
	CloseReasonRecovered = "recovered"
	CloseReasonPaused    = "paused"
)

// Incident is a stored row of the incidents table (SPEC §6.3): a period during
// which a site was down. ResolvedAt and CloseReason are nil while it is open.
type Incident struct {
	ID          int64
	SiteID      int64
	StartedAt   time.Time
	ResolvedAt  *time.Time
	Cause       string
	CloseReason *string
}
