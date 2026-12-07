package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/sergeosn/upwatch/internal/domain"
)

func TestLogNotifierSend(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil)).With("component", "notifier")
	n := &LogNotifier{Logger: logger}

	text := "🔴 <b>DOWN</b> · Example API\nhttps://api.example.com/health"
	ctx := WithMeta(context.Background(), domain.NotificationDown, 42)
	if err := n.Send(ctx, text); err != nil {
		t.Fatalf("Send() = %v, want nil", err)
	}

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want 1:\n%s", len(lines), buf.String())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("log line is not JSON: %v\n%s", err, lines[0])
	}
	want := map[string]any{
		"level":     "INFO",
		"msg":       "notification",
		"component": "notifier",
		"kind":      "down",
		"site_id":   float64(42),
		"text":      text,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("field %q = %#v, want %#v", k, got[k], v)
		}
	}
	if _, ok := got["time"]; !ok {
		t.Error("log line has no time field")
	}
}

func TestLogNotifierWithoutMeta(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	n := &LogNotifier{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	if err := n.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send() = %v, want nil", err)
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("log line is not JSON: %v", err)
	}
	if got["msg"] != "notification" || got["text"] != "hello" || got["kind"] != "" || got["site_id"] != float64(0) {
		t.Errorf("unexpected line: %v", got)
	}
}

func TestLogNotifierNilLogger(t *testing.T) {
	t.Parallel()
	var n Notifier = &LogNotifier{}
	if err := n.Send(context.Background(), "x"); err != nil {
		t.Fatalf("Send() = %v, want nil", err)
	}
}

func TestLogMetaRoundTrip(t *testing.T) {
	t.Parallel()
	if _, ok := metaFrom(context.Background()); ok {
		t.Fatal("metaFrom on a bare context reported metadata")
	}
	ctx := WithMeta(context.Background(), domain.NotificationFlappingStart, 7)
	m, ok := metaFrom(ctx)
	if !ok || m.kind != domain.NotificationFlappingStart || m.siteID != 7 {
		t.Fatalf("metaFrom = %+v, %v", m, ok)
	}
}
