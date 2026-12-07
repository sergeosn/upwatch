//go:build load

package load

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file holds the report helpers of the load test and their unit tests.
// The helpers parse the Prometheus text format by hand: importing
// prometheus/common/expfmt would add a direct dependency (PLAN S-6).

// sample is one line of a Prometheus text exposition.
type sample struct {
	name   string
	labels map[string]string
	value  float64
}

// parseMetrics parses a Prometheus text exposition (format 0.0.4). Comment
// and blank lines are skipped; a trailing timestamp is ignored.
func parseMetrics(r io.Reader) ([]sample, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var out []sample
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, err := parseSampleLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		out = append(out, s)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read metrics: %w", err)
	}
	return out, nil
}

func parseSampleLine(line string) (sample, error) {
	i := strings.IndexAny(line, "{ \t")
	if i <= 0 {
		return sample{}, fmt.Errorf("no value in %q", line)
	}
	s := sample{name: line[:i], labels: map[string]string{}}
	rest := line[i:]
	if rest[0] == '{' {
		var err error
		if s.labels, rest, err = parseLabels(rest[1:]); err != nil {
			return sample{}, fmt.Errorf("labels of %s: %w", s.name, err)
		}
	}
	fields := strings.Fields(rest)
	if len(fields) != 1 && len(fields) != 2 {
		return sample{}, fmt.Errorf("want value [timestamp] after %s, got %q", s.name, rest)
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return sample{}, fmt.Errorf("value of %s: %w", s.name, err)
	}
	s.value = v
	return s, nil
}

// parseLabels parses `name="value",...}` (the opening brace already
// consumed) and returns the labels and the text after the closing brace.
func parseLabels(s string) (map[string]string, string, error) {
	labels := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return nil, "", errors.New("missing '}'")
		}
		if s[0] == '}' {
			return labels, s[1:], nil
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return nil, "", fmt.Errorf("missing '=' in %q", s)
		}
		name := strings.TrimSpace(s[:eq])
		s = strings.TrimLeft(s[eq+1:], " \t")
		if s == "" || s[0] != '"' {
			return nil, "", fmt.Errorf("value of label %s is not quoted", name)
		}
		var b strings.Builder
		i, closed := 1, false
		for ; i < len(s); i++ {
			c := s[i]
			if c == '"' {
				closed = true
				break
			}
			if c == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				default: // \\ and \"
					b.WriteByte(s[i])
				}
				continue
			}
			b.WriteByte(c)
		}
		if !closed {
			return nil, "", fmt.Errorf("unterminated value of label %s", name)
		}
		labels[name] = b.String()
		s = strings.TrimLeft(s[i+1:], " \t")
		if s != "" && s[0] == ',' {
			s = s[1:]
		}
	}
}

// matches reports whether s is named name and carries every label of want.
func (s sample) matches(name string, want map[string]string) bool {
	if s.name != name {
		return false
	}
	for k, v := range want {
		if s.labels[k] != v {
			return false
		}
	}
	return true
}

// metricValue returns the value of the first sample named name that carries
// every label of want.
func metricValue(samples []sample, name string, want map[string]string) (float64, bool) {
	for _, s := range samples {
		if s.matches(name, want) {
			return s.value, true
		}
	}
	return 0, false
}

// bucket is one cumulative histogram bucket: count observations ≤ le.
type bucket struct {
	le    float64
	count float64
}

// histogramBuckets returns the buckets of the histogram name, sorted by
// upper bound. The last one is +Inf when the exposition is complete.
func histogramBuckets(samples []sample, name string) ([]bucket, error) {
	var out []bucket
	for _, s := range samples {
		if !s.matches(name+"_bucket", nil) {
			continue
		}
		le, err := strconv.ParseFloat(s.labels["le"], 64)
		if err != nil {
			return nil, fmt.Errorf("bucket le of %s: %w", name, err)
		}
		out = append(out, bucket{le: le, count: s.value})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("histogram %s not found", name)
	}
	slices.SortFunc(out, func(a, b bucket) int {
		switch {
		case a.le < b.le:
			return -1
		case a.le > b.le:
			return 1
		}
		return 0
	})
	return out, nil
}

// subtractBuckets returns after − before per bucket: the observations made
// between two scrapes. Buckets missing from before count as zero.
func subtractBuckets(after, before []bucket) []bucket {
	prev := make(map[float64]float64, len(before))
	for _, b := range before {
		prev[b.le] = b.count
	}
	out := make([]bucket, len(after))
	for i, b := range after {
		out[i] = bucket{le: b.le, count: b.count - prev[b.le]}
	}
	return out
}

// bucketQuantile estimates the q-quantile (0 ≤ q ≤ 1) of a cumulative
// histogram the way PromQL histogram_quantile does: linear interpolation
// inside the bucket the rank falls in, with 0 as the lower bound of the first
// bucket. A rank in the +Inf bucket returns the highest finite bound.
func bucketQuantile(q float64, buckets []bucket) (float64, error) {
	if len(buckets) < 2 || !math.IsInf(buckets[len(buckets)-1].le, 1) {
		return 0, errors.New("histogram needs at least one finite bucket and +Inf")
	}
	total := buckets[len(buckets)-1].count
	if total <= 0 {
		return 0, errors.New("histogram has no observations")
	}
	rank := q * total
	b := 0
	for b < len(buckets)-1 && buckets[b].count < rank {
		b++
	}
	if b == len(buckets)-1 {
		return buckets[b-1].le, nil
	}
	lower, prevCount := 0.0, 0.0
	if b > 0 {
		lower, prevCount = buckets[b-1].le, buckets[b-1].count
	}
	inBucket := buckets[b].count - prevCount
	if inBucket <= 0 {
		return buckets[b].le, nil
	}
	return lower + (buckets[b].le-lower)*((rank-prevCount)/inBucket), nil
}

// procStatusBytes returns a "<key>: <n> kB" field of /proc/<pid>/status in
// bytes, e.g. VmHWM (peak resident set size).
func procStatusBytes(r io.Reader, key string) (int64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		name, val, ok := strings.Cut(sc.Text(), ":")
		if !ok || name != key {
			continue
		}
		fields := strings.Fields(val)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("%s: unexpected value %q", key, val)
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", key, err)
		}
		return kb * 1024, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read status: %w", err)
	}
	return 0, fmt.Errorf("%s not found", key)
}

// durationPercentile returns the nearest-rank q-percentile (0 < q ≤ 1) of
// sorted latencies, or 0 when there are none.
func durationPercentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

// checksPerSiteBounds is the NFR-1 "9–11 checks in 10 minutes" rule scaled
// to window: the expected number of checks ± 1.
func checksPerSiteBounds(window, interval time.Duration) (lo, hi int) {
	n := int(math.Round(float64(window) / float64(interval)))
	return max(n-1, 0), n + 1
}

// defaultLoadDuration is the NFR-1 measurement window.
const defaultLoadDuration = 10 * time.Minute

// loadDuration reads LOAD_DURATION (Go duration, at least 1m); empty means
// the NFR-1 10 minutes. Shorter values are for dry runs (PLAN R-15).
func loadDuration(getenv func(string) string) (time.Duration, error) {
	v := getenv("LOAD_DURATION")
	if v == "" {
		return defaultLoadDuration, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("LOAD_DURATION: %w", err)
	}
	if d < time.Minute {
		return 0, fmt.Errorf("LOAD_DURATION: %v is shorter than 1m", d)
	}
	return d, nil
}

// report is a table of measurements against their limits.
type report struct {
	title string
	notes []string
	rows  []reportRow
}

type reportRow struct {
	name, value, limit string
	result             string // "ok", "FAIL" or "skipped"
}

// add records a measurement; failed rows are returned by failures.
func (r *report) add(name, value, limit string, ok bool) {
	res := "ok"
	if !ok {
		res = "FAIL"
	}
	r.rows = append(r.rows, reportRow{name: name, value: value, limit: limit, result: res})
}

// skip records a measurement that could not be taken, with the reason.
func (r *report) skip(name, limit, reason string) {
	r.rows = append(r.rows, reportRow{name: name, value: reason, limit: limit, result: "skipped"})
}

// note adds a free-text line under the title.
func (r *report) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

// failures returns the rows whose measurement exceeded its limit.
func (r *report) failures() []reportRow {
	var out []reportRow
	for _, row := range r.rows {
		if row.result == "FAIL" {
			out = append(out, row)
		}
	}
	return out
}

func (r *report) String() string {
	nameW, valueW, limitW := len("measurement"), len("value"), len("limit")
	for _, row := range r.rows {
		nameW = max(nameW, len(row.name))
		valueW = max(valueW, len(row.value))
		limitW = max(limitW, len(row.limit))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n=== %s ===\n", r.title)
	for _, n := range r.notes {
		fmt.Fprintf(&b, "%s\n", n)
	}
	line := func(a, v, l, res string) {
		fmt.Fprintf(&b, "  %-*s  %-*s  %-*s  %s\n", nameW, a, valueW, v, limitW, l, res)
	}
	line("measurement", "value", "limit", "result")
	for _, row := range r.rows {
		line(row.name, row.value, row.limit, row.result)
	}
	return b.String()
}

// ---- unit tests of the helpers (no Docker needed) ----

const exposition = `# HELP upwatch_scheduler_lag_seconds claim_time - due_at.
# TYPE upwatch_scheduler_lag_seconds histogram
upwatch_scheduler_lag_seconds_bucket{le="0.1"} 50
upwatch_scheduler_lag_seconds_bucket{le="1"} 90
upwatch_scheduler_lag_seconds_bucket{le="+Inf"} 100
upwatch_scheduler_lag_seconds_sum 12.5
upwatch_scheduler_lag_seconds_count 100
upwatch_db_pool_conns{state="acquired"} 2
upwatch_db_pool_conns{state="total"} 7
upwatch_build_info{commit="abc",go_version="go1.26",version="v\"1\\2\n"} 1
process_cpu_seconds_total 1.5e+01 1700000000000

`

func TestParseMetrics(t *testing.T) {
	t.Parallel()
	samples, err := parseMetrics(strings.NewReader(exposition))
	if err != nil {
		t.Fatalf("parseMetrics: %v", err)
	}
	if got, want := len(samples), 9; got != want {
		t.Fatalf("got %d samples, want %d", got, want)
	}
	tests := []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"upwatch_db_pool_conns", map[string]string{"state": "total"}, 7},
		{"upwatch_db_pool_conns", map[string]string{"state": "acquired"}, 2},
		{"upwatch_build_info", map[string]string{"version": "v\"1\\2\n", "commit": "abc"}, 1},
		{"process_cpu_seconds_total", nil, 15},
		{"upwatch_scheduler_lag_seconds_bucket", map[string]string{"le": "+Inf"}, 100},
	}
	for _, tt := range tests {
		got, ok := metricValue(samples, tt.name, tt.labels)
		if !ok || got != tt.want {
			t.Errorf("metricValue(%s, %v) = %v, %v; want %v, true", tt.name, tt.labels, got, ok, tt.want)
		}
	}
	if _, ok := metricValue(samples, "upwatch_db_pool_conns", map[string]string{"state": "idle"}); ok {
		t.Error("metricValue found a sample that is not in the exposition")
	}
}

func TestParseMetricsErrors(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"novalue",
		`m{a="1"`,
		`m{a=1} 2`,
		`m{a} 2`,
		`m{a="1} 2`,
		"m one",
		"m 1 2 3",
		"{} 1",
	} {
		if _, err := parseMetrics(strings.NewReader(in)); err == nil {
			t.Errorf("parseMetrics(%q): want error", in)
		}
	}
}

func TestHistogramBuckets(t *testing.T) {
	t.Parallel()
	samples, err := parseMetrics(strings.NewReader(exposition))
	if err != nil {
		t.Fatal(err)
	}
	got, err := histogramBuckets(samples, "upwatch_scheduler_lag_seconds")
	if err != nil {
		t.Fatalf("histogramBuckets: %v", err)
	}
	want := []bucket{{0.1, 50}, {1, 90}, {math.Inf(1), 100}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := histogramBuckets(samples, "missing"); err == nil {
		t.Error("missing histogram: want error")
	}
	bad := []sample{{name: "h_bucket", labels: map[string]string{"le": "x"}}}
	if _, err := histogramBuckets(bad, "h"); err == nil {
		t.Error("bad le: want error")
	}
}

func TestBucketQuantile(t *testing.T) {
	t.Parallel()
	inf := math.Inf(1)
	lag := []bucket{{0.1, 0}, {0.25, 50}, {0.5, 90}, {1, 100}, {2, 100}, {inf, 100}}
	tests := []struct {
		name    string
		q       float64
		buckets []bucket
		want    float64
		wantErr bool
	}{
		{"median inside second bucket", 0.5, lag, 0.25, false},
		{"p25 interpolates", 0.25, lag, 0.175, false},
		{"p99 in fourth bucket", 0.99, lag, 0.95, false},
		{"first bucket lower bound is 0", 0.5, []bucket{{1, 10}, {inf, 10}}, 0.5, false},
		{"rank in +Inf returns highest finite bound", 0.99, []bucket{{1, 50}, {2, 60}, {inf, 100}}, 2, false},
		{"no observations", 0.99, []bucket{{1, 0}, {inf, 0}}, 0, true},
		{"no +Inf bucket", 0.5, []bucket{{1, 1}, {2, 2}}, 0, true},
		{"only +Inf", 0.5, []bucket{{inf, 1}}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := bucketQuantile(tt.q, tt.buckets)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSubtractBuckets(t *testing.T) {
	t.Parallel()
	inf := math.Inf(1)
	before := []bucket{{1, 10}, {inf, 12}}
	after := []bucket{{0.5, 3}, {1, 25}, {inf, 30}}
	want := []bucket{{0.5, 3}, {1, 15}, {inf, 18}}
	if got := subtractBuckets(after, before); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestProcStatusBytes(t *testing.T) {
	t.Parallel()
	const status = "Name:\tupwatch\nVmPeak:\t  812345 kB\nVmHWM:\t   45678 kB\nVmRSS:\t   40000 kB\nThreads:\t12\n"
	got, err := procStatusBytes(strings.NewReader(status), "VmHWM")
	if err != nil {
		t.Fatalf("procStatusBytes: %v", err)
	}
	if want := int64(45678 * 1024); got != want {
		t.Errorf("got %d, want %d", got, want)
	}
	for _, tt := range []struct{ in, key string }{
		{status, "VmSwap"},
		{"VmHWM:\t12 MB\n", "VmHWM"},
		{"VmHWM:\tlots kB\n", "VmHWM"},
		{"Threads:\t12\n", "Threads"},
	} {
		if _, err := procStatusBytes(strings.NewReader(tt.in), tt.key); err == nil {
			t.Errorf("procStatusBytes(%q, %s): want error", tt.in, tt.key)
		}
	}
}

func TestDurationPercentile(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	sorted := make([]time.Duration, 100)
	for i := range sorted {
		sorted[i] = ms(i + 1)
	}
	tests := []struct {
		q    float64
		in   []time.Duration
		want time.Duration
	}{
		{0.95, sorted, ms(95)},
		{0.5, sorted, ms(50)},
		{0.99, sorted, ms(99)},
		{1, sorted, ms(100)},
		{0.001, sorted, ms(1)},
		{0.95, []time.Duration{ms(7)}, ms(7)},
		{0.95, nil, 0},
	}
	for _, tt := range tests {
		if got := durationPercentile(tt.in, tt.q); got != tt.want {
			t.Errorf("durationPercentile(len %d, %v) = %v, want %v", len(tt.in), tt.q, got, tt.want)
		}
	}
}

func TestChecksPerSiteBounds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		window time.Duration
		lo, hi int
	}{
		{10 * time.Minute, 9, 11}, // NFR-1
		{2 * time.Minute, 1, 3},   // PLAN T-64 dry run
		{time.Minute, 0, 2},
		{150 * time.Second, 2, 4},
	}
	for _, tt := range tests {
		lo, hi := checksPerSiteBounds(tt.window, time.Minute)
		if lo != tt.lo || hi != tt.hi {
			t.Errorf("checksPerSiteBounds(%v) = %d–%d, want %d–%d", tt.window, lo, hi, tt.lo, tt.hi)
		}
	}
}

func TestLoadDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 10 * time.Minute, false},
		{"2m", 2 * time.Minute, false},
		{"1m", time.Minute, false},
		{"59s", 0, true},
		{"ten minutes", 0, true},
	}
	for _, tt := range tests {
		got, err := loadDuration(func(string) string { return tt.in })
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("loadDuration(%q) = %v, %v; want %v, wantErr %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestReport(t *testing.T) {
	t.Parallel()
	r := &report{title: "T"}
	r.note("config %d", 1)
	r.add("lag p99", "0.4 s", "≤ 2 s", true)
	r.add("rss", "200 MiB", "≤ 150 MiB", false)
	r.skip("cpu", "≤ 0.5", "not exposed")
	out := r.String()
	for _, want := range []string{"=== T ===", "config 1", "lag p99", "ok", "FAIL", "skipped", "not exposed"} {
		if !strings.Contains(out, want) {
			t.Errorf("report misses %q:\n%s", want, out)
		}
	}
	if f := r.failures(); len(f) != 1 || f[0].name != "rss" {
		t.Errorf("failures() = %v, want only rss", f)
	}
}
