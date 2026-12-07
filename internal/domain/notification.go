package domain

import "time"

// NotificationKind is the event a notification reports (SPEC §6.4, §9.1).
type NotificationKind string

// Notification kinds (FR-19 AC1).
const (
	NotificationDown          NotificationKind = "down"
	NotificationUp            NotificationKind = "up"
	NotificationFlappingStart NotificationKind = "flapping_start"
	NotificationFlappingEnd   NotificationKind = "flapping_end"
)

// Valid reports whether k is one of the defined notification kinds.
func (k NotificationKind) Valid() bool {
	switch k {
	case NotificationDown, NotificationUp, NotificationFlappingStart, NotificationFlappingEnd:
		return true
	default:
		return false
	}
}

// NotificationState is the delivery state of an outbox row (SPEC §6.4).
type NotificationState string

// Notification delivery states (SPEC §6.4, §9.2).
const (
	NotificationPending NotificationState = "pending"
	NotificationSent    NotificationState = "sent"
	NotificationFailed  NotificationState = "failed"
)

// Notification is a stored row of the notifications outbox (SPEC §6.4).
// Message is rendered when the row is enqueued (FR-19 AC2).
type Notification struct {
	ID            int64
	SiteID        int64
	IncidentID    *int64
	Kind          NotificationKind
	Message       string
	State         NotificationState
	Attempts      int
	NextAttemptAt time.Time
	LastError     *string
	CreatedAt     time.Time
	SentAt        *time.Time
}
