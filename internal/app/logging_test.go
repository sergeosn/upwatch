package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func decodeLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(buf)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("decode %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return out
}

func TestNewLoggerJSONFields(t *testing.T) {
	t.Parallel()

	components := []string{
		componentApp, componentHTTP, componentScheduler, componentWorker,
		componentMonitor, componentNotifier, componentRetention,
	}
	want := []string{"app", "http", "scheduler", "worker", "monitor", "notifier", "retention"}

	for i, name := range components {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name != want[i] {
				t.Fatalf("component constant = %q, want %q", name, want[i])
			}

			var buf bytes.Buffer
			log := componentLogger(NewLogger(&buf, "info", "json"), name)
			log.Info("hello", "site_id", 7)

			lines := decodeLines(t, &buf)
			if len(lines) != 1 {
				t.Fatalf("got %d lines, want 1", len(lines))
			}
			line := lines[0]

			ts, ok := line["time"].(string)
			if !ok {
				t.Fatalf("time is %T, want string", line["time"])
			}
			parsed, err := time.Parse(time.RFC3339Nano, ts)
			if err != nil {
				t.Fatalf("time %q does not parse as RFC3339Nano: %v", ts, err)
			}
			if !strings.HasSuffix(ts, "Z") || parsed.Location() != time.UTC {
				t.Errorf("time %q is not UTC", ts)
			}
			if got := line["level"]; got != "INFO" {
				t.Errorf("level = %v, want INFO", got)
			}
			if got := line["msg"]; got != "hello" {
				t.Errorf("msg = %v, want hello", got)
			}
			if got := line["component"]; got != name {
				t.Errorf("component = %v, want %s", got, name)
			}
			if got := line["site_id"]; got != float64(7) {
				t.Errorf("site_id = %v, want 7", got)
			}
		})
	}
}

func TestNewLoggerLevelFiltering(t *testing.T) {
	t.Parallel()

	all := []string{"DEBUG", "INFO", "WARN", "ERROR"}
	tests := []struct {
		level string
		want  []string
	}{
		{"debug", all},
		{"info", all[1:]},
		{"warn", all[2:]},
		{"error", all[3:]},
		{"", all[1:]},      // unknown falls back to info
		{"bogus", all[1:]}, // unknown falls back to info
	}

	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			log := NewLogger(&buf, tt.level, "json")
			log.Debug("m")
			log.Info("m")
			log.Warn("m")
			log.Error("m")

			lines := decodeLines(t, &buf)
			got := make([]string, 0, len(lines))
			for _, l := range lines {
				got = append(got, l["level"].(string))
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("levels = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewLoggerTextFormat(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	log := componentLogger(NewLogger(&buf, "debug", "text"), componentWorker)
	log.Debug("check done", "site_id", 3)

	out := strings.TrimSpace(buf.String())
	if strings.Contains(out, "\n") {
		t.Fatalf("want one line, got %q", out)
	}
	if strings.HasPrefix(out, "{") {
		t.Fatalf("text format produced JSON: %q", out)
	}

	fields := map[string]string{}
	for _, f := range strings.Fields(out) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		fields[k] = strings.Trim(v, `"`)
	}
	for k, want := range map[string]string{
		"level":     "DEBUG",
		"component": "worker",
		"site_id":   "3",
	} {
		if fields[k] != want {
			t.Errorf("%s = %q, want %q (line %q)", k, fields[k], want, out)
		}
	}
	if !strings.Contains(out, `msg="check done"`) {
		t.Errorf("missing msg in %q", out)
	}
	ts, err := time.Parse(time.RFC3339Nano, fields["time"])
	if err != nil {
		t.Fatalf("time %q: %v", fields["time"], err)
	}
	if ts.Location() != time.UTC {
		t.Errorf("time %q is not UTC", fields["time"])
	}
}

func TestNewLoggerUnknownFormatIsJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	NewLogger(&buf, "info", "").Info("m")
	if !json.Valid(bytes.TrimSpace(buf.Bytes())) {
		t.Errorf("want JSON output, got %q", buf.String())
	}
}

func TestUTCTimeLeavesNestedAndOtherAttrs(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 1, 2, 3, 4, 5, 6, time.FixedZone("X", 3600))

	nested := utcTime([]string{"g"}, slog.Time(slog.TimeKey, ts))
	if nested.Value.Kind() != slog.KindTime {
		t.Errorf("nested time attr was rewritten: %v", nested)
	}
	other := utcTime(nil, slog.String("k", "v"))
	if other.Value.String() != "v" {
		t.Errorf("other attr changed: %v", other)
	}
	top := utcTime(nil, slog.Time(slog.TimeKey, ts))
	if got, want := top.Value.String(), "2026-01-02T02:04:05.000000006Z"; got != want {
		t.Errorf("time = %q, want %q", got, want)
	}
}
