package notify

import (
	"context"
	"log/slog"
)

// LogNotifier is the Notifier used when Telegram is not configured (FR-23):
// it writes each notification as a log line and always succeeds.
type LogNotifier struct {
	// Logger receives the notification lines; it should already carry
	// component=notifier (NFR-11). nil discards them.
	Logger *slog.Logger
}

var _ Notifier = (*LogNotifier)(nil)

// Send writes one INFO line msg="notification" with kind, site_id and text
// (FR-23 AC1); kind and site_id come from WithMeta. It returns nil.
func (n *LogNotifier) Send(ctx context.Context, text string) error {
	if n.Logger == nil {
		return nil
	}
	m, _ := metaFrom(ctx)
	n.Logger.LogAttrs(ctx, slog.LevelInfo, "notification",
		slog.String("kind", string(m.kind)),
		slog.Int64("site_id", m.siteID),
		slog.String("text", text),
	)
	return nil
}
