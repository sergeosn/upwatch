// Package notify renders notification messages and delivers them (SPEC §9).
package notify

import (
	"embed"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
)

// Message limits (SPEC §9.3, §6.4).
const (
	// MaxMessageChars is the maximum length of a rendered message in characters
	// (runes): the Telegram text limit and the notifications.message CHECK.
	MaxMessageChars = 4096
	// MaxReasonBytes is the maximum length of the unescaped "{error_kind}: {error}" reason.
	MaxReasonBytes = 300

	timeLayout = "2006-01-02 15:04:05 UTC"
	ellipsis   = "…"
)

// MessageData is the input of Render. Which fields are used depends on the kind:
//
//   - down: Name, URL, StartedAt, ErrorKind, Error, ConsecutiveFailures
//   - up: Name, URL, StartedAt, ResolvedAt
//   - flapping_start: Name, URL, Transitions, FlapWindow, Status
//   - flapping_end: Name, URL, FlapWindow, Status
type MessageData struct {
	Name                string
	URL                 string
	StartedAt           time.Time // incident.started_at
	ResolvedAt          time.Time // incident.resolved_at
	ErrorKind           domain.ErrorKind
	Error               string
	ConsecutiveFailures int
	Transitions         int           // {n}: state changes inside the flap window
	FlapWindow          time.Duration // {FLAP_WINDOW}
	Status              domain.Status // {STATUS}: up or down
}

// view is what the templates see: every value is already formatted and escaped.
type view struct {
	Name                string
	URL                 string
	StartedAt           string
	ResolvedAt          string
	Reason              string
	ConsecutiveFailures string
	Downtime            string
	Transitions         string
	FlapWindow          string
	Status              string
}

//go:embed templates/*.tmpl
var templateFS embed.FS

// templates parses the embedded templates once. The value never changes after
// the first call, so sharing it is safe.
var templates = sync.OnceValues(func() (*template.Template, error) {
	t, err := template.New("messages").Option("missingkey=error").ParseFS(templateFS, "templates/*.tmpl")
	if err != nil {
		return nil, fmt.Errorf("notify: parse templates: %w", err)
	}
	return t, nil
})

// ErrUnknownKind is returned by Render for a kind outside domain.NotificationKind.
var ErrUnknownKind = errors.New("notify: unknown notification kind")

// Render returns the message text for kind (SPEC §9.3): HTML-escaped values,
// UTC times, durations rounded to seconds, no trailing newline, at most
// MaxMessageChars characters.
func Render(kind domain.NotificationKind, d MessageData) (string, error) {
	if !kind.Valid() {
		return "", fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	t, err := templates()
	if err != nil {
		return "", err
	}
	v, err := newView(kind, d)
	if err != nil {
		return "", err
	}

	msg, err := execute(t, kind, v)
	if err != nil {
		return "", err
	}
	if over := utf8.RuneCountInString(msg) - MaxMessageChars; over > 0 {
		// Name (≤ 100 runes) and reason (≤ 300 bytes) are bounded; only the URL
		// (≤ 2048 bytes, up to 5× longer once escaped) can push past the limit.
		v.URL = shortenEscaped(d.URL, utf8.RuneCountInString(v.URL)-over)
		if msg, err = execute(t, kind, v); err != nil {
			return "", err
		}
		if utf8.RuneCountInString(msg) > MaxMessageChars {
			return "", fmt.Errorf("notify: %s message exceeds %d characters", kind, MaxMessageChars)
		}
	}
	return msg, nil
}

func execute(t *template.Template, kind domain.NotificationKind, v view) (string, error) {
	var b strings.Builder
	if err := t.ExecuteTemplate(&b, string(kind), v); err != nil {
		return "", fmt.Errorf("notify: render %s: %w", kind, err)
	}
	return b.String(), nil
}

func newView(kind domain.NotificationKind, d MessageData) (view, error) {
	v := view{
		Name: html.EscapeString(d.Name),
		URL:  html.EscapeString(d.URL),
	}
	switch kind {
	case domain.NotificationDown:
		v.StartedAt = formatTime(d.StartedAt)
		v.Reason = html.EscapeString(reason(d.ErrorKind, d.Error))
		v.ConsecutiveFailures = strconv.Itoa(d.ConsecutiveFailures)
	case domain.NotificationUp:
		v.ResolvedAt = formatTime(d.ResolvedAt)
		v.Downtime = formatDuration(d.ResolvedAt.Sub(d.StartedAt))
	case domain.NotificationFlappingStart, domain.NotificationFlappingEnd:
		if d.Status != domain.StatusUp && d.Status != domain.StatusDown {
			return view{}, fmt.Errorf("notify: %s needs status up or down, got %q", kind, d.Status)
		}
		v.Status = strings.ToUpper(string(d.Status))
		v.FlapWindow = formatDuration(d.FlapWindow)
		v.Transitions = strconv.Itoa(d.Transitions)
	}
	return v, nil
}

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func formatDuration(d time.Duration) string { return d.Round(time.Second).String() }

// reason is "{error_kind}: {error}" truncated to MaxReasonBytes on a UTF-8
// boundary. Truncation happens before escaping so no entity is cut in half.
func reason(kind domain.ErrorKind, msg string) string {
	return truncateBytes(string(kind)+": "+msg, MaxReasonBytes)
}

// truncateBytes returns the longest prefix of s that is at most n bytes and
// does not split a UTF-8 sequence.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// shortenEscaped returns the escaped form of the longest rune prefix of raw
// that, followed by an ellipsis, fits in maxRunes characters. Cutting the raw
// text (not the escaped one) keeps every HTML entity whole.
func shortenEscaped(raw string, maxRunes int) string {
	budget := maxRunes - utf8.RuneCountInString(ellipsis)
	n := 0
	for i, r := range raw {
		w := utf8.RuneCountInString(html.EscapeString(string(r)))
		if n+w > budget {
			return html.EscapeString(raw[:i]) + ellipsis
		}
		n += w
	}
	return html.EscapeString(raw)
}
