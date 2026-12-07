package urlguard

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeResolver answers LookupNetIP from a fixed table. A host listed in hang
// blocks until the context is done. Calls are recorded.
type fakeResolver struct {
	addrs map[string][]string
	errs  map[string]error
	hang  map[string]bool

	mu    sync.Mutex
	calls []fakeCall
}

type fakeCall struct {
	network, host string
	deadline      time.Duration // remaining time until the ctx deadline; 0 if none
}

func (f *fakeResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	c := fakeCall{network: network, host: host}
	if d, ok := ctx.Deadline(); ok {
		c.deadline = time.Until(d)
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()

	if f.hang[host] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.errs[host]; err != nil {
		return nil, err
	}
	raw, ok := f.addrs[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	out := make([]netip.Addr, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func (f *fakeResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newFake() *fakeResolver {
	return &fakeResolver{
		addrs: map[string][]string{
			"localhost":       {"127.0.0.1", "::1"},
			"example.com":     {"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"},
			"mixed.test":      {"93.184.216.34", "10.0.0.5"},
			"mapped.test":     {"::ffff:10.0.0.5"},
			"metadata.test":   {"169.254.169.254"},
			"nat64.test":      {"64:ff9b::a00:1"},
			"empty.test":      {},
			"public-v6.test":  {"2606:4700::1111"},
			"private-v6.test": {"fd00::1"},
		},
		errs: map[string]error{"broken.test": errors.New("server misbehaving")},
		hang: map[string]bool{"slow.test": true},
	}
}

func TestCheckHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		host         string
		allowPrivate bool
		wantCode     string // "" means accepted
		wantInMsg    string
		wantLookup   bool // whether the resolver must be called
	}{
		// FR-3 AC3: each of these is rejected.
		{name: "AC3 localhost", host: "localhost", wantCode: CodeAddressBlocked, wantInMsg: "127.0.0.1", wantLookup: true},
		{name: "AC3 127.0.0.1", host: "127.0.0.1", wantCode: CodeAddressBlocked, wantInMsg: "127.0.0.1"},
		{name: "AC3 [::1]", host: "[::1]", wantCode: CodeAddressBlocked, wantInMsg: "::1"},
		{name: "AC3 169.254.169.254", host: "169.254.169.254", wantCode: CodeAddressBlocked, wantInMsg: "169.254.169.254"},
		{name: "AC3 10.0.0.1", host: "10.0.0.1", wantCode: CodeAddressBlocked, wantInMsg: "10.0.0.1"},
		{name: "AC3 [::ffff:127.0.0.1]", host: "[::ffff:127.0.0.1]", wantCode: CodeAddressBlocked},
		{name: "AC3 0.0.0.0", host: "0.0.0.0", wantCode: CodeAddressBlocked, wantInMsg: "0.0.0.0"},

		// FR-3 AC1: other IP literals, with and without brackets.
		{name: "AC1 unbracketed ::1", host: "::1", wantCode: CodeAddressBlocked},
		{name: "AC1 public v4 literal", host: "93.184.216.34"},
		{name: "AC1 public v6 literal", host: "[2606:4700::1111]"},
		{name: "AC1 link-local with zone", host: "[fe80::1%eth0]", wantCode: CodeAddressBlocked},

		// FR-3 AC2: names.
		{name: "AC2 public name", host: "example.com", wantLookup: true},
		{name: "AC2 public v6 name", host: "public-v6.test", wantLookup: true},
		{name: "AC2 mixed public and private", host: "mixed.test", wantCode: CodeAddressBlocked, wantInMsg: "blocked address 10.0.0.5", wantLookup: true},
		{name: "AC2 mapped address is unmapped", host: "mapped.test", wantCode: CodeAddressBlocked, wantInMsg: "blocked address 10.0.0.5", wantLookup: true},
		{name: "AC2 cloud metadata", host: "metadata.test", wantCode: CodeAddressBlocked, wantInMsg: "169.254.169.254", wantLookup: true},
		{name: "AC2 NAT64", host: "nat64.test", wantCode: CodeAddressBlocked, wantLookup: true},
		{name: "AC2 unique local v6", host: "private-v6.test", wantCode: CodeAddressBlocked, wantLookup: true},
		{name: "AC2 resolver error", host: "broken.test", wantCode: CodeUnresolvableHost, wantLookup: true},
		{name: "AC2 unknown host", host: "nxdomain.test", wantCode: CodeUnresolvableHost, wantLookup: true},
		{name: "AC2 no addresses", host: "empty.test", wantCode: CodeUnresolvableHost, wantLookup: true},

		// FR-3 AC4: allowPrivate skips blocking but keeps resolution errors.
		{name: "AC4 literal loopback allowed", host: "127.0.0.1", allowPrivate: true},
		{name: "AC4 literal [::1] allowed", host: "[::1]", allowPrivate: true},
		{name: "AC4 localhost allowed", host: "localhost", allowPrivate: true, wantLookup: true},
		{name: "AC4 mixed allowed", host: "mixed.test", allowPrivate: true, wantLookup: true},
		{name: "AC4 resolver error kept", host: "broken.test", allowPrivate: true, wantCode: CodeUnresolvableHost, wantLookup: true},
		{name: "AC4 no addresses kept", host: "empty.test", allowPrivate: true, wantCode: CodeUnresolvableHost, wantLookup: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newFake()
			got := CheckHost(t.Context(), r, tt.host, tt.allowPrivate)

			switch {
			case tt.wantCode == "" && got != nil:
				t.Fatalf("CheckHost(%q) = %v, want nil", tt.host, got)
			case tt.wantCode != "" && got == nil:
				t.Fatalf("CheckHost(%q) = nil, want %s", tt.host, tt.wantCode)
			case got != nil && got.Code != tt.wantCode:
				t.Fatalf("CheckHost(%q) code = %q, want %q (%v)", tt.host, got.Code, tt.wantCode, got)
			}
			if tt.wantInMsg != "" && !strings.Contains(got.Message, tt.wantInMsg) {
				t.Errorf("message %q does not contain %q", got.Message, tt.wantInMsg)
			}
			if called := r.callCount() > 0; called != tt.wantLookup {
				t.Errorf("resolver called = %v, want %v", called, tt.wantLookup)
			}
		})
	}
}

func TestCheckHostLookupArguments(t *testing.T) {
	t.Parallel()
	r := newFake()
	if err := CheckHost(t.Context(), r, "example.com", false); err != nil {
		t.Fatalf("CheckHost: %v", err)
	}
	if len(r.calls) != 1 {
		t.Fatalf("resolver calls = %d, want 1", len(r.calls))
	}
	c := r.calls[0]
	if c.network != "ip" || c.host != "example.com" {
		t.Errorf("LookupNetIP(%q, %q), want (\"ip\", \"example.com\")", c.network, c.host)
	}
	if c.deadline <= 0 || c.deadline > ResolveTimeout {
		t.Errorf("lookup deadline in %v, want (0, %v]", c.deadline, ResolveTimeout)
	}
}

// TestCheckHostTimeout covers FR-3 AC2's 3 s resolution timeout with a resolver
// that never answers. synctest's fake clock makes the wait instant and exact.
func TestCheckHostTimeout(t *testing.T) {
	t.Parallel()
	for _, allowPrivate := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			got := CheckHost(t.Context(), newFake(), "slow.test", allowPrivate)
			if got == nil || got.Code != CodeUnresolvableHost {
				t.Fatalf("allowPrivate=%v: CheckHost = %v, want %s", allowPrivate, got, CodeUnresolvableHost)
			}
			if elapsed := time.Since(start); elapsed != ResolveTimeout {
				t.Errorf("gave up after %v, want %v", elapsed, ResolveTimeout)
			}
			if !strings.Contains(got.Message, "timed out") {
				t.Errorf("message %q does not mention the timeout", got.Message)
			}
		})
	}
}

func TestCheckHostParentContextCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := CheckHost(ctx, newFake(), "slow.test", false)
	if got == nil || got.Code != CodeUnresolvableHost {
		t.Fatalf("CheckHost = %v, want %s", got, CodeUnresolvableHost)
	}
}

func TestCheckHostNilResolver(t *testing.T) {
	t.Parallel()
	if got := CheckHost(t.Context(), nil, "example.com", false); got == nil || got.Code != CodeUnresolvableHost {
		t.Fatalf("CheckHost(nil resolver, name) = %v, want %s", got, CodeUnresolvableHost)
	}
	// IP literals never need the resolver.
	if got := CheckHost(t.Context(), nil, "10.0.0.1", false); got == nil || got.Code != CodeAddressBlocked {
		t.Fatalf("CheckHost(nil resolver, literal) = %v, want %s", got, CodeAddressBlocked)
	}
}
