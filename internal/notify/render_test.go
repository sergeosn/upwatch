package notify

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden from the current output")

// specDownExample is the "Example (down)" of SPEC §9.3, byte-for-byte.
const specDownExample = "🔴 <b>DOWN</b> · Example API\n" +
	"https://api.example.com/health\n" +
	"Since: 2026-12-06 08:12:00 UTC\n" +
	"Reason: http_status: unexpected status 503\n" +
	"Failed checks: 3"

var (
	started  = time.Date(2026, 12, 6, 8, 12, 0, 0, time.UTC)
	resolved = started.Add(5*time.Minute + 2*time.Second + 400*time.Millisecond)
)

func exampleData() MessageData {
	return MessageData{
		Name:                "Example API",
		URL:                 "https://api.example.com/health",
		StartedAt:           started,
		ResolvedAt:          resolved,
		ErrorKind:           domain.ErrorKindHTTPStatus,
		Error:               "unexpected status 503",
		ConsecutiveFailures: 3,
		Transitions:         4,
		FlapWindow:          30 * time.Minute,
		Status:              domain.StatusUp,
	}
}

func TestRenderGolden(t *testing.T) {
	t.Parallel()

	escaped := exampleData()
	escaped.Name = "<b>&"
	escaped.URL = "https://example.com/?a=1&b=<2>"
	escaped.Error = `unexpected "status" 503 <html>`

	flapDown := exampleData()
	flapDown.Status = domain.StatusDown

	tests := []struct {
		golden string
		kind   domain.NotificationKind
		data   MessageData
	}{
		{"down", domain.NotificationDown, exampleData()},
		{"up", domain.NotificationUp, exampleData()},
		{"flapping_start", domain.NotificationFlappingStart, flapDown},
		{"flapping_end", domain.NotificationFlappingEnd, exampleData()},
		{"down_escaped", domain.NotificationDown, escaped},
	}
	for _, tc := range tests {
		t.Run(tc.golden, func(t *testing.T) {
			t.Parallel()
			got, err := Render(tc.kind, tc.data)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			path := filepath.Join("testdata", tc.golden+".golden")
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatalf("update golden: %v", err)
				}
			}
			want, err := os.ReadFile(path) //nolint:gosec // fixed test fixture path
			if err != nil {
				t.Fatalf("read golden: %v", err)
			}
			if got != string(want) {
				t.Errorf("Render(%s) mismatch\n got: %q\nwant: %q", tc.kind, got, want)
			}
			if strings.HasSuffix(got, "\n") || strings.HasPrefix(got, "\n") {
				t.Errorf("Render(%s) has a leading or trailing newline: %q", tc.kind, got)
			}
		})
	}
}

func TestRenderDownMatchesSpecExample(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(filepath.Join("testdata", "down.golden"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if string(golden) != specDownExample {
		t.Fatalf("down.golden differs from SPEC §9.3 example\n got: %q\nwant: %q", golden, specDownExample)
	}
	got, err := Render(domain.NotificationDown, exampleData())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != specDownExample {
		t.Fatalf("Render(down)\n got: %q\nwant: %q", got, specDownExample)
	}
}

func TestRenderEscapesNameURLAndReason(t *testing.T) {
	t.Parallel()
	d := exampleData()
	d.Name = "<b>&"
	got, err := Render(domain.NotificationDown, d)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if want := "🔴 <b>DOWN</b> · &lt;b&gt;&amp;\n"; !strings.HasPrefix(got, want) {
		t.Fatalf("first line = %q, want prefix %q", got, want)
	}
}

func TestRenderFormatsTimeInUTCAndRoundsDuration(t *testing.T) {
	t.Parallel()
	kyiv := time.FixedZone("EET", 2*60*60)
	d := exampleData()
	d.StartedAt = time.Date(2026, 12, 6, 10, 0, 0, 0, kyiv)
	d.ResolvedAt = d.StartedAt.Add(time.Hour + 499*time.Millisecond)
	got, err := Render(domain.NotificationUp, d)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	want := "🟢 <b>UP</b> · Example API\nhttps://api.example.com/health\n" +
		"Recovered: 2026-12-06 09:00:00 UTC\nDowntime: 1h0m0s"
	if got != want {
		t.Fatalf("Render(up)\n got: %q\nwant: %q", got, want)
	}
}

func TestRenderTruncatesReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		error string
		want  string // expected unescaped reason
	}{
		{
			name:  "fits",
			error: strings.Repeat("x", MaxReasonBytes-len("http_status: ")),
			want:  "http_status: " + strings.Repeat("x", MaxReasonBytes-len("http_status: ")),
		},
		{
			name:  "ascii cut at 300 bytes",
			error: strings.Repeat("x", 400),
			want:  "http_status: " + strings.Repeat("x", MaxReasonBytes-len("http_status: ")),
		},
		{
			// 13-byte prefix + 143 × 2-byte runes = 299 bytes; the 144th rune would end at 301.
			name:  "multi-byte rune not split",
			error: strings.Repeat("я", 200),
			want:  "http_status: " + strings.Repeat("я", 143),
		},
		{
			name:  "escaped after truncation",
			error: strings.Repeat("x", MaxReasonBytes-len("http_status: ")-1) + "&&&",
			want:  "http_status: " + strings.Repeat("x", MaxReasonBytes-len("http_status: ")-1) + "&",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := exampleData()
			d.Error = tc.error
			got, err := Render(domain.NotificationDown, d)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			line := lineWithPrefix(t, got, "Reason: ")
			want := strings.ReplaceAll(tc.want, "&", "&amp;")
			if line != want {
				t.Fatalf("reason = %q, want %q", line, want)
			}
			if len(tc.want) > MaxReasonBytes || !utf8.ValidString(line) {
				t.Fatalf("reason invalid: %d bytes, valid UTF-8 %v", len(tc.want), utf8.ValidString(line))
			}
		})
	}
}

func TestRenderFlappingStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status domain.Status
		want   string
	}{
		{domain.StatusUp, "Current status: UP"},
		{domain.StatusDown, "Current status: DOWN"},
	} {
		d := exampleData()
		d.Status = tc.status
		for _, kind := range []domain.NotificationKind{domain.NotificationFlappingStart, domain.NotificationFlappingEnd} {
			got, err := Render(kind, d)
			if err != nil {
				t.Fatalf("Render(%s): %v", kind, err)
			}
			if !strings.HasSuffix(got, "\n"+tc.want) {
				t.Errorf("Render(%s, %s) = %q, want last line %q", kind, tc.status, got, tc.want)
			}
		}
	}
}

func TestRenderErrors(t *testing.T) {
	t.Parallel()
	bad := exampleData()
	bad.Status = domain.StatusUnknown
	tests := []struct {
		name    string
		kind    domain.NotificationKind
		data    MessageData
		wantErr error
	}{
		{"unknown kind", "paused", exampleData(), ErrUnknownKind},
		{"empty kind", "", exampleData(), ErrUnknownKind},
		{"flapping_start with unknown status", domain.NotificationFlappingStart, bad, nil},
		{"flapping_end with unknown status", domain.NotificationFlappingEnd, bad, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := Render(tc.kind, tc.data)
			if err == nil {
				t.Fatalf("Render = %q, want error", got)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestRenderCapsMessageLength(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		url  string
	}{
		// 2048-byte URL full of '&': 10 240 characters once escaped.
		{"ampersands", "https://example.com/?" + strings.Repeat("&", 2048-len("https://example.com/?"))},
		{"quotes", "https://example.com/" + strings.Repeat(`"'<>`, 507)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := exampleData()
			d.Name = strings.Repeat("&", 100)
			d.URL = tc.url
			d.Error = strings.Repeat("<", 400)
			for _, kind := range []domain.NotificationKind{
				domain.NotificationDown, domain.NotificationUp,
				domain.NotificationFlappingStart, domain.NotificationFlappingEnd,
			} {
				got, err := Render(kind, d)
				if err != nil {
					t.Fatalf("Render(%s): %v", kind, err)
				}
				if n := utf8.RuneCountInString(got); n > MaxMessageChars {
					t.Fatalf("Render(%s) = %d characters, want ≤ %d", kind, n, MaxMessageChars)
				}
				urlLine := strings.Split(got, "\n")[1]
				if !strings.HasSuffix(urlLine, ellipsis) {
					t.Fatalf("Render(%s) URL line not shortened: %q", kind, urlLine[:40])
				}
				if html := strings.TrimSuffix(urlLine, ellipsis); strings.Count(html, "&") != strings.Count(html, ";") {
					t.Fatalf("Render(%s) URL line cuts an entity: ...%q", kind, html[len(html)-20:])
				}
			}
		})
	}
}

func TestRenderShortURLUntouched(t *testing.T) {
	t.Parallel()
	d := exampleData()
	d.URL = "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/"))
	got, err := Render(domain.NotificationDown, d)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Split(got, "\n")[1] != d.URL {
		t.Fatal("URL within the limit must not be shortened")
	}
}

func TestShortenEscaped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw  string
		max  int
		want string
	}{
		{"abc", 10, "abc"},
		{"abcdef", 4, "abc…"},
		{"a&b", 5, "a…"},      // "a&amp;" + "…" = 7 > 5
		{"a&b", 7, "a&amp;…"}, // fits exactly
		{"яяя", 3, "яя…"},
		{"&&", 0, "…"},
	}
	for _, tc := range tests {
		if got := shortenEscaped(tc.raw, tc.max); got != tc.want {
			t.Errorf("shortenEscaped(%q, %d) = %q, want %q", tc.raw, tc.max, got, tc.want)
		}
	}
}

func lineWithPrefix(t *testing.T, msg, prefix string) string {
	t.Helper()
	for line := range strings.SplitSeq(msg, "\n") {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			return rest
		}
	}
	t.Fatalf("no line with prefix %q in %q", prefix, msg)
	return ""
}
