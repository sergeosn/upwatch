package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// checkProblem asserts that p is a problem with the given status and code,
// or nil when wantCode is empty.
func checkProblem(t *testing.T, p *Problem, wantStatus int, wantCode string) {
	t.Helper()
	if wantCode == "" {
		if p != nil {
			t.Fatalf("unexpected problem %+v", *p)
		}
		return
	}
	if p == nil {
		t.Fatalf("problem = nil, want %s", wantCode)
	}
	if p.Status != wantStatus || p.Code != wantCode || p.Type != problemTypePrefix+wantCode {
		t.Errorf("problem = %d %s %s, want %d %s", p.Status, p.Code, p.Type, wantStatus, wantCode)
	}
	if p.Detail == "" {
		t.Errorf("problem detail is empty")
	}
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	q, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", raw, err)
	}
	return q
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// SPEC §7.3: limit is 1–200, default 50.
func TestParseLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		want     int
		wantCode string
	}{
		{query: "", want: 50},
		{query: "limit=1", want: 1},
		{query: "limit=50", want: 50},
		{query: "limit=200", want: 200},
		{query: "limit=0", wantCode: CodeInvalidQueryParam},
		{query: "limit=201", wantCode: CodeInvalidQueryParam},
		{query: "limit=-1", wantCode: CodeInvalidQueryParam},
		{query: "limit=", wantCode: CodeInvalidQueryParam},
		{query: "limit=abc", wantCode: CodeInvalidQueryParam},
		{query: "limit=1.5", wantCode: CodeInvalidQueryParam},
		{query: "limit=99999999999999999999", wantCode: CodeInvalidQueryParam},
		{query: "limit=10&limit=20", wantCode: CodeInvalidQueryParam},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got, p := parseLimit(mustQuery(t, tt.query))
			checkProblem(t, p, http.StatusBadRequest, tt.wantCode)
			if p == nil && got != tt.want {
				t.Errorf("limit = %d, want %d", got, tt.want)
			}
			if p != nil && !strings.Contains(p.Detail, `"limit"`) {
				t.Errorf("detail %q does not name the parameter", p.Detail)
			}
		})
	}
}

func TestCursorEncoding(t *testing.T) {
	t.Parallel()
	tm := time.Date(2026, 12, 6, 12, 0, 0, 123456000, time.UTC)
	tests := []struct {
		name string
		key  cursorKey
		want string // decoded JSON
	}{
		{name: "id only", key: cursorKey{ID: 51}, want: `{"id":51}`},
		{name: "time and id", key: cursorKey{Time: tm, ID: 9001}, want: `{"t":"2026-12-06T12:00:00.123456Z","id":9001}`},
		{name: "whole second keeps six digits", key: cursorKey{Time: tm.Truncate(time.Second), ID: 1}, want: `{"t":"2026-12-06T12:00:00.000000Z","id":1}`},
		{name: "offset converted to UTC", key: cursorKey{Time: tm.In(time.FixedZone("X", 3600)), ID: 2}, want: `{"t":"2026-12-06T12:00:00.123456Z","id":2}`},
		{name: "nanoseconds truncated", key: cursorKey{Time: tm.Add(789), ID: 3}, want: `{"t":"2026-12-06T12:00:00.123456Z","id":3}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := encodeCursor(tt.key)
			if strings.ContainsAny(c, "=+/") {
				t.Errorf("cursor %q is not unpadded base64url", c)
			}
			raw, err := base64.RawURLEncoding.DecodeString(c)
			if err != nil {
				t.Fatalf("decode base64: %v", err)
			}
			if string(raw) != tt.want {
				t.Errorf("cursor JSON = %s, want %s", raw, tt.want)
			}
			if !json.Valid(raw) {
				t.Errorf("cursor JSON %s is not valid JSON", raw)
			}
		})
	}
	// The SPEC §7.3 example cursor.
	if got := encodeCursor(cursorKey{ID: 50}); got != "eyJpZCI6NTB9" {
		t.Errorf("encodeCursor({id:50}) = %q, want eyJpZCI6NTB9", got)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		key   cursorKey
		timed bool
	}{
		{name: "id only", key: cursorKey{ID: 1}},
		{name: "max id", key: cursorKey{ID: 1<<63 - 1}},
		{name: "microsecond time", key: cursorKey{Time: time.Date(2026, 12, 6, 12, 0, 1, 4001, time.UTC).Truncate(time.Microsecond), ID: 90211}, timed: true},
		{name: "odd microseconds", key: cursorKey{Time: time.Date(2026, 1, 2, 3, 4, 5, 999999000, time.UTC), ID: 7}, timed: true},
		{name: "one microsecond", key: cursorKey{Time: time.Date(2026, 1, 2, 3, 4, 5, 1000, time.UTC), ID: 8}, timed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, p := decodeCursor(encodeCursor(tt.key), tt.timed)
			checkProblem(t, p, 0, "")
			if got.ID != tt.key.ID || !got.Time.Equal(tt.key.Time) {
				t.Errorf("round trip = %+v, want %+v", got, tt.key)
			}
			if tt.timed && got.Time.Location() != time.UTC {
				t.Errorf("decoded time location = %v, want UTC", got.Time.Location())
			}
		})
	}
}

func TestDecodeCursorAcceptsOtherRFC3339Forms(t *testing.T) {
	t.Parallel()
	// The SPEC §7.4.6 example uses millisecond precision.
	got, p := decodeCursor("eyJ0IjoiMjAyNi0xMi0wNlQxMjowMDowMS4wMDRaIiwiaWQiOjkwMjExfQ", true)
	checkProblem(t, p, 0, "")
	want := cursorKey{Time: time.Date(2026, 12, 6, 12, 0, 1, 4000000, time.UTC), ID: 90211}
	if got.ID != want.ID || !got.Time.Equal(want.Time) {
		t.Errorf("decoded %+v, want %+v", got, want)
	}

	got, p = decodeCursor(b64(`{"t":"2026-12-06T13:00:00.5+01:00","id":4}`), true)
	checkProblem(t, p, 0, "")
	if got.Time.Location() != time.UTC || !got.Time.Equal(time.Date(2026, 12, 6, 12, 0, 0, 5e8, time.UTC)) {
		t.Errorf("offset time decoded as %v", got.Time)
	}
}

func TestDecodeCursorRejects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		raw   string
		timed bool
	}{
		{name: "empty", raw: ""},
		{name: "garbage", raw: "!!!not-a-cursor!!!"},
		{name: "padded base64", raw: base64.URLEncoding.EncodeToString([]byte(`{"id":1}`))},
		{name: "std base64 alphabet", raw: "eyJpZCI6MX0+"},
		{name: "not JSON", raw: b64("hello")},
		{name: "JSON array", raw: b64(`[1]`)},
		{name: "missing id", raw: b64(`{}`)},
		{name: "null id", raw: b64(`{"id":null}`)},
		{name: "zero id", raw: b64(`{"id":0}`)},
		{name: "negative id", raw: b64(`{"id":-5}`)},
		{name: "string id", raw: b64(`{"id":"5"}`)},
		{name: "fractional id", raw: b64(`{"id":1.5}`)},
		{name: "id overflow", raw: b64(`{"id":9223372036854775808}`)},
		{name: "unknown field", raw: b64(`{"id":1,"x":2}`)},
		{name: "trailing data", raw: b64(`{"id":1}{"id":2}`)},
		{name: "time on id-only list", raw: encodeCursor(cursorKey{Time: time.Unix(0, 1000).UTC(), ID: 1})},
		{name: "no time on timed list", raw: encodeCursor(cursorKey{ID: 1}), timed: true},
		{name: "bad time", raw: b64(`{"t":"yesterday","id":1}`), timed: true},
		{name: "time without offset", raw: b64(`{"t":"2026-12-06T12:00:00","id":1}`), timed: true},
		{name: "numeric time", raw: b64(`{"t":12,"id":1}`), timed: true},
		{name: "too long", raw: b64(`{"id":1` + strings.Repeat(" ", 300) + `}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, p := decodeCursor(tt.raw, tt.timed)
			checkProblem(t, p, http.StatusBadRequest, CodeInvalidCursor)
			if got != (cursorKey{}) {
				t.Errorf("key = %+v on failure, want zero", got)
			}
		})
	}
}

func TestParseCursor(t *testing.T) {
	t.Parallel()
	k, p := parseCursor(mustQuery(t, ""), false)
	checkProblem(t, p, 0, "")
	if k != nil {
		t.Errorf("absent cursor = %+v, want nil", *k)
	}

	k, p = parseCursor(url.Values{"cursor": {encodeCursor(cursorKey{ID: 51})}}, false)
	checkProblem(t, p, 0, "")
	if k == nil || k.ID != 51 {
		t.Errorf("cursor = %v, want id 51", k)
	}

	_, p = parseCursor(mustQuery(t, "cursor="), false)
	checkProblem(t, p, http.StatusBadRequest, CodeInvalidCursor)

	_, p = parseCursor(mustQuery(t, "cursor=garbage"), false)
	checkProblem(t, p, http.StatusBadRequest, CodeInvalidCursor)

	_, p = parseCursor(mustQuery(t, "cursor=eyJpZCI6NTB9&cursor=eyJpZCI6NTB9"), false)
	checkProblem(t, p, http.StatusBadRequest, CodeInvalidQueryParam)
}

func TestParseBoolParam(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	tests := []struct {
		query    string
		want     *bool
		wantCode string
	}{
		{query: ""},
		{query: "other=1"},
		{query: "enabled=true", want: &yes},
		{query: "enabled=false", want: &no},
		{query: "enabled=", wantCode: CodeInvalidQueryParam},
		{query: "enabled=TRUE", wantCode: CodeInvalidQueryParam},
		{query: "enabled=1", wantCode: CodeInvalidQueryParam},
		{query: "enabled=yes", wantCode: CodeInvalidQueryParam},
		{query: "enabled=true&enabled=true", wantCode: CodeInvalidQueryParam},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got, p := parseBoolParam(mustQuery(t, tt.query), "enabled")
			checkProblem(t, p, http.StatusBadRequest, tt.wantCode)
			switch {
			case (got == nil) != (tt.want == nil):
				t.Errorf("got %v, want %v", got, tt.want)
			case got != nil && *got != *tt.want:
				t.Errorf("got %v, want %v", *got, *tt.want)
			}
		})
	}
}

func TestParseEnumParam(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		want     string // "" = nil
		wantCode string
	}{
		{query: ""},
		{query: "status=unknown", want: "unknown"},
		{query: "status=up", want: "up"},
		{query: "status=down", want: "down"},
		{query: "status=", wantCode: CodeInvalidQueryParam},
		{query: "status=UP", wantCode: CodeInvalidQueryParam},
		{query: "status=sideways", wantCode: CodeInvalidQueryParam},
		{query: "status=up&status=down", wantCode: CodeInvalidQueryParam},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got, p := parseEnumParam(mustQuery(t, tt.query), "status", "unknown", "up", "down")
			checkProblem(t, p, http.StatusBadRequest, tt.wantCode)
			gotS := ""
			if got != nil {
				gotS = *got
			}
			if gotS != tt.want {
				t.Errorf("got %q, want %q", gotS, tt.want)
			}
			if p != nil && !strings.Contains(tt.query, "&") && !strings.Contains(p.Detail, "unknown, up, down") {
				t.Errorf("detail %q does not list allowed values", p.Detail)
			}
		})
	}
}

func TestParseTimeParam(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query    string
		want     time.Time // zero = nil
		wantCode string
	}{
		{query: ""},
		{query: "from=2026-12-06T12:00:00Z", want: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)},
		{query: "from=2026-12-06T12:00:00.123Z", want: time.Date(2026, 12, 6, 12, 0, 0, 123e6, time.UTC)},
		{query: "from=2026-12-06T14:30:00%2B02:30", want: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)},
		{query: "from=2026-12-06T07:00:00.000001-05:00", want: time.Date(2026, 12, 6, 12, 0, 0, 1000, time.UTC)},
		{query: "from=", wantCode: CodeInvalidQueryParam},
		{query: "from=2026-12-06T12:00:00", wantCode: CodeInvalidQueryParam},
		{query: "from=2026-12-06", wantCode: CodeInvalidQueryParam},
		{query: "from=1733486400", wantCode: CodeInvalidQueryParam},
		{query: "from=2026-13-06T12:00:00Z", wantCode: CodeInvalidQueryParam},
		{query: "from=2026-12-06T12:00:00Z&from=2026-12-06T12:00:00Z", wantCode: CodeInvalidQueryParam},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got, p := parseTimeParam(mustQuery(t, tt.query), "from")
			checkProblem(t, p, http.StatusBadRequest, tt.wantCode)
			if tt.want.IsZero() {
				if got != nil {
					t.Errorf("got %v, want nil", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("got nil, want %v", tt.want)
			}
			if !got.Equal(tt.want) || got.Location() != time.UTC {
				t.Errorf("got %v, want %v in UTC", *got, tt.want)
			}
		})
	}
}

func TestParseID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw      string
		want     int64
		wantCode string
	}{
		{raw: "1", want: 1},
		{raw: "42", want: 42},
		{raw: "007", want: 7},
		{raw: "9223372036854775807", want: 1<<63 - 1},
		{raw: "", wantCode: CodeInvalidPathParam},
		{raw: "0", wantCode: CodeInvalidPathParam},
		{raw: "-1", wantCode: CodeInvalidPathParam},
		{raw: "+1", wantCode: CodeInvalidPathParam},
		{raw: " 1", wantCode: CodeInvalidPathParam},
		{raw: "1 ", wantCode: CodeInvalidPathParam},
		{raw: "abc", wantCode: CodeInvalidPathParam},
		{raw: "1.0", wantCode: CodeInvalidPathParam},
		{raw: "0x1F", wantCode: CodeInvalidPathParam},
		{raw: "9223372036854775808", wantCode: CodeInvalidPathParam},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Parallel()
			got, p := parseID(tt.raw)
			checkProblem(t, p, http.StatusBadRequest, tt.wantCode)
			if got != tt.want {
				t.Errorf("id = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestPageEnvelope(t *testing.T) {
	t.Parallel()
	type item struct {
		ID int64 `json:"id"`
	}
	tests := []struct {
		name  string
		items []item
		more  bool
		last  cursorKey
		want  string
	}{
		{name: "nil items is an empty array", items: nil, want: `{"items":[],"next_cursor":null}`},
		{name: "last page", items: []item{{1}, {2}}, last: cursorKey{ID: 2}, want: `{"items":[{"id":1},{"id":2}],"next_cursor":null}`},
		{name: "more pages", items: []item{{49}, {50}}, more: true, last: cursorKey{ID: 50}, want: `{"items":[{"id":49},{"id":50}],"next_cursor":"eyJpZCI6NTB9"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b, err := json.Marshal(pageEnvelope(tt.items, tt.more, tt.last))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(b) != tt.want {
				t.Errorf("envelope = %s, want %s", b, tt.want)
			}
		})
	}

	// The next_cursor of a timed page decodes back to the last key.
	last := cursorKey{Time: time.Date(2026, 12, 6, 12, 0, 1, 4321000, time.UTC), ID: 90211}
	env := pageEnvelope([]item{{90211}}, true, last)
	if env.NextCursor == nil {
		t.Fatal("next_cursor = nil, want a cursor")
	}
	got, p := decodeCursor(*env.NextCursor, true)
	checkProblem(t, p, 0, "")
	if got.ID != last.ID || !got.Time.Equal(last.Time) {
		t.Errorf("next_cursor decodes to %+v, want %+v", got, last)
	}
}
