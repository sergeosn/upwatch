package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Pagination limits of SPEC §7.3.
const (
	defaultLimit = 50
	minLimit     = 1
	maxLimit     = 200
)

// cursorTimeLayout writes cursor times in UTC with exactly microsecond
// precision, the resolution of timestamptz, so a key survives the round trip.
const cursorTimeLayout = "2006-01-02T15:04:05.000000Z"

// maxCursorLen bounds the cursor accepted from clients. Real cursors are well
// under 100 bytes; anything longer is not one of ours.
const maxCursorLen = 256

// cursorKey is the sort key of the last item of a page (SPEC §7.3). Lists
// ordered by id use only ID; time-ordered lists (checks, incidents) also set
// Time.
type cursorKey struct {
	Time time.Time // zero for id-only keys
	ID   int64
}

// cursorJSON is the wire form of a cursorKey, as read by decodeCursor.
type cursorJSON struct {
	T  *string `json:"t"`
	ID *int64  `json:"id"`
}

// encodeCursor returns the opaque cursor for k: base64url without padding of
// {"id":…} or {"t":"<RFC 3339, µs, UTC>","id":…}. The JSON is written by
// hand: its parts (digits and a fixed time layout) never need escaping, and
// it keeps the field order of SPEC §7.3 without an error path.
func encodeCursor(k cursorKey) string {
	b := make([]byte, 0, 64)
	b = append(b, '{')
	if !k.Time.IsZero() {
		b = append(b, `"t":"`...)
		b = k.Time.UTC().Truncate(time.Microsecond).AppendFormat(b, cursorTimeLayout)
		b = append(b, `",`...)
	}
	b = append(b, `"id":`...)
	b = strconv.AppendInt(b, k.ID, 10)
	b = append(b, '}')
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor parses a cursor produced by encodeCursor. timed says whether
// the list it belongs to is time-ordered: the key must then carry a time, and
// must not otherwise. Anything else, including a non-positive id, unknown
// fields or trailing data, is a 400 invalid_cursor.
func decodeCursor(raw string, timed bool) (cursorKey, *Problem) {
	invalid := func() (cursorKey, *Problem) {
		p := newProblem(http.StatusBadRequest, CodeInvalidCursor,
			"Query parameter \"cursor\" is not a cursor returned by this endpoint.")
		return cursorKey{}, &p
	}
	if raw == "" || len(raw) > maxCursorLen {
		return invalid()
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return invalid()
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c cursorJSON
	if err := dec.Decode(&c); err != nil {
		return invalid()
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalid()
	}
	if c.ID == nil || *c.ID <= 0 || (c.T != nil) != timed {
		return invalid()
	}
	k := cursorKey{ID: *c.ID}
	if c.T != nil {
		t, err := time.Parse(time.RFC3339Nano, *c.T)
		if err != nil {
			return invalid()
		}
		k.Time = t.UTC()
	}
	return k, nil
}

// page is the list response envelope of SPEC §7.3.
type page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// pageEnvelope builds the list envelope. items is the page already cut to
// the limit (the handler fetched limit+1 rows to learn more); last is the
// sort key of the last item, used only when more is true. items is never
// null in the JSON.
func pageEnvelope[T any](items []T, more bool, last cursorKey) page[T] {
	if items == nil {
		items = []T{}
	}
	p := page[T]{Items: items}
	if more {
		c := encodeCursor(last)
		p.NextCursor = &c
	}
	return p
}

// queryProblem is a 400 invalid_query_param for parameter name.
func queryProblem(name, format string, args ...any) *Problem {
	p := newProblem(http.StatusBadRequest, CodeInvalidQueryParam,
		fmt.Sprintf("Query parameter %q ", name)+fmt.Sprintf(format, args...))
	return &p
}

// singleParam returns the value of query parameter name and whether it is
// present. A parameter given more than once is an error.
func singleParam(q url.Values, name string) (string, bool, *Problem) {
	vs, ok := q[name]
	if !ok {
		return "", false, nil
	}
	if len(vs) > 1 {
		return "", false, queryProblem(name, "must not be repeated.")
	}
	return vs[0], true, nil
}

// parseLimit reads the "limit" parameter: an integer 1–200, default 50
// (SPEC §7.3).
func parseLimit(q url.Values) (int, *Problem) {
	raw, ok, p := singleParam(q, "limit")
	if p != nil {
		return 0, p
	}
	if !ok {
		return defaultLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minLimit || n > maxLimit {
		return 0, queryProblem("limit", "must be an integer between %d and %d.", minLimit, maxLimit)
	}
	return n, nil
}

// parseCursor reads the optional "cursor" parameter; see decodeCursor. The
// returned key is nil when no cursor is given.
func parseCursor(q url.Values, timed bool) (*cursorKey, *Problem) {
	raw, ok, p := singleParam(q, "cursor")
	if p != nil {
		return nil, p
	}
	if !ok {
		return nil, nil
	}
	k, p := decodeCursor(raw, timed)
	if p != nil {
		return nil, p
	}
	return &k, nil
}

// parseBoolParam reads an optional boolean parameter: exactly "true" or
// "false". The result is nil when the parameter is absent.
func parseBoolParam(q url.Values, name string) (*bool, *Problem) {
	raw, ok, p := singleParam(q, name)
	if p != nil || !ok {
		return nil, p
	}
	switch raw {
	case "true":
		v := true
		return &v, nil
	case "false":
		v := false
		return &v, nil
	default:
		return nil, queryProblem(name, "must be true or false.")
	}
}

// parseEnumParam reads an optional parameter that must be one of allowed.
// The result is nil when the parameter is absent.
func parseEnumParam(q url.Values, name string, allowed ...string) (*string, *Problem) {
	raw, ok, p := singleParam(q, name)
	if p != nil || !ok {
		return nil, p
	}
	for _, a := range allowed {
		if raw == a {
			return &raw, nil
		}
	}
	return nil, queryProblem(name, "must be one of %s.", strings.Join(allowed, ", "))
}

// parseTimeParam reads an optional RFC 3339 timestamp with an explicit
// offset (SPEC §7.1) and returns it in UTC. The result is nil when the
// parameter is absent.
func parseTimeParam(q url.Values, name string) (*time.Time, *Problem) {
	raw, ok, p := singleParam(q, name)
	if p != nil || !ok {
		return nil, p
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, queryProblem(name, "must be an RFC 3339 timestamp with offset, e.g. 2026-12-06T12:00:00Z.")
	}
	t = t.UTC()
	return &t, nil
}

// parseID parses an {id} path segment: a positive int64 written in decimal
// digits only (no sign, no spaces). Anything else is a 400
// invalid_path_param (FR-5 AC1).
func parseID(raw string) (int64, *Problem) {
	invalid := func() (int64, *Problem) {
		p := newProblem(http.StatusBadRequest, CodeInvalidPathParam,
			"Path parameter \"id\" must be a positive integer.")
		return 0, &p
	}
	if raw == "" || raw[0] < '0' || raw[0] > '9' {
		return invalid()
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return invalid()
	}
	return id, nil
}
