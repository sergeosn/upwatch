package urlguard

import (
	"net/netip"
	"slices"
	"testing"
)

// TestBlockedPrefixesMatchNFR7 pins the table to the exact ranges of SPEC NFR-7,
// so a range cannot be dropped or widened without this test changing too.
func TestBlockedPrefixesMatchNFR7(t *testing.T) {
	t.Parallel()

	want := []string{
		"0.0.0.0/8",
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"100.64.0.0/10",
		"127.0.0.0/8", "::1/128",
		"169.254.0.0/16", "fe80::/10",
		"192.0.0.0/24",
		"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32",
		"198.18.0.0/15",
		"224.0.0.0/4", "ff00::/8",
		"240.0.0.0/4", "255.255.255.255/32",
		"::/128",
		"fc00::/7",
		"64:ff9b::/96", "64:ff9b:1::/48",
	}
	got := make([]string, 0, len(blockedPrefixes))
	for _, p := range blockedPrefixes {
		got = append(got, p.String())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("blocked prefixes = %v, want %v", got, want)
	}
}

// TestIsBlocked is the NFR-7 range table: at least one address inside and one
// just outside every range.
func TestIsBlocked(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rng  string // NFR-7 range the row exercises
		addr string
		want bool
	}{
		// 0.0.0.0/8 — "this" network.
		{"0.0.0.0/8", "0.0.0.0", true},
		{"0.0.0.0/8", "0.255.255.255", true},
		{"0.0.0.0/8", "1.0.0.0", false},

		// 10.0.0.0/8 — RFC 1918.
		{"10.0.0.0/8", "10.0.0.1", true},
		{"10.0.0.0/8", "10.255.255.255", true},
		{"10.0.0.0/8", "9.255.255.255", false},
		{"10.0.0.0/8", "11.0.0.0", false},

		// 172.16.0.0/12 — RFC 1918.
		{"172.16.0.0/12", "172.16.0.0", true},
		{"172.16.0.0/12", "172.31.255.255", true},
		{"172.16.0.0/12", "172.15.255.255", false},
		{"172.16.0.0/12", "172.32.0.0", false},

		// 192.168.0.0/16 — RFC 1918.
		{"192.168.0.0/16", "192.168.0.1", true},
		{"192.168.0.0/16", "192.168.255.255", true},
		{"192.168.0.0/16", "192.167.255.255", false},
		{"192.168.0.0/16", "192.169.0.0", false},

		// 100.64.0.0/10 — carrier-grade NAT.
		{"100.64.0.0/10", "100.64.0.0", true},
		{"100.64.0.0/10", "100.127.255.255", true},
		{"100.64.0.0/10", "100.63.255.255", false},
		{"100.64.0.0/10", "100.128.0.0", false},

		// 127.0.0.0/8 — loopback.
		{"127.0.0.0/8", "127.0.0.1", true},
		{"127.0.0.0/8", "127.255.255.255", true},
		{"127.0.0.0/8", "126.255.255.255", false},
		{"127.0.0.0/8", "128.0.0.0", false},

		// ::1/128 — loopback.
		{"::1/128", "::1", true},
		{"::1/128", "::2", false},

		// 169.254.0.0/16 — link-local, cloud metadata.
		{"169.254.0.0/16", "169.254.169.254", true},
		{"169.254.0.0/16", "169.254.0.0", true},
		{"169.254.0.0/16", "169.253.255.255", false},
		{"169.254.0.0/16", "169.255.0.0", false},

		// fe80::/10 — link-local.
		{"fe80::/10", "fe80::1", true},
		{"fe80::/10", "febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"fe80::/10", "fe7f:ffff:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"fe80::/10", "fec0::", false},

		// 192.0.0.0/24 — IETF protocol assignments.
		{"192.0.0.0/24", "192.0.0.8", true},
		{"192.0.0.0/24", "191.255.255.255", false},
		{"192.0.0.0/24", "192.0.1.0", false},

		// 192.0.2.0/24 — documentation (TEST-NET-1).
		{"192.0.2.0/24", "192.0.2.1", true},
		{"192.0.2.0/24", "192.0.1.255", false},
		{"192.0.2.0/24", "192.0.3.0", false},

		// 198.51.100.0/24 — documentation (TEST-NET-2).
		{"198.51.100.0/24", "198.51.100.1", true},
		{"198.51.100.0/24", "198.51.99.255", false},
		{"198.51.100.0/24", "198.51.101.0", false},

		// 203.0.113.0/24 — documentation (TEST-NET-3).
		{"203.0.113.0/24", "203.0.113.1", true},
		{"203.0.113.0/24", "203.0.112.255", false},
		{"203.0.113.0/24", "203.0.114.0", false},

		// 2001:db8::/32 — documentation.
		{"2001:db8::/32", "2001:db8::1", true},
		{"2001:db8::/32", "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"2001:db8::/32", "2001:db7:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"2001:db8::/32", "2001:db9::", false},

		// 198.18.0.0/15 — benchmarking.
		{"198.18.0.0/15", "198.18.0.0", true},
		{"198.18.0.0/15", "198.19.255.255", true},
		{"198.18.0.0/15", "198.17.255.255", false},
		{"198.18.0.0/15", "198.20.0.0", false},

		// 224.0.0.0/4 — multicast. Above it starts 240.0.0.0/4, also blocked,
		// so "just outside" is only below.
		{"224.0.0.0/4", "224.0.0.1", true},
		{"224.0.0.0/4", "239.255.255.255", true},
		{"224.0.0.0/4", "223.255.255.255", false},

		// ff00::/8 — multicast.
		{"ff00::/8", "ff02::1", true},
		{"ff00::/8", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"ff00::/8", "feff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", false},

		// 240.0.0.0/4 — reserved. Below it is 224.0.0.0/4 (blocked), so the
		// nearest unblocked address is below that block.
		{"240.0.0.0/4", "240.0.0.1", true},
		{"240.0.0.0/4", "255.255.255.254", true},
		{"240.0.0.0/4", "223.255.255.255", false},

		// 255.255.255.255/32 — broadcast. Its neighbour 255.255.255.254 is in
		// 240.0.0.0/4; the row above it covers "outside" for the block.
		{"255.255.255.255/32", "255.255.255.255", true},

		// ::/128 — unspecified.
		{"::/128", "::", true},
		{"::/128", "::2", false},

		// fc00::/7 — unique local.
		{"fc00::/7", "fc00::1", true},
		{"fc00::/7", "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"fc00::/7", "fbff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"fc00::/7", "fe00::", false},

		// 64:ff9b::/96 — NAT64 well-known prefix.
		{"64:ff9b::/96", "64:ff9b::a00:1", true},   // 10.0.0.1
		{"64:ff9b::/96", "64:ff9b::808:808", true}, // 8.8.8.8: still blocked, may map anywhere
		{"64:ff9b::/96", "64:ff9a:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"64:ff9b::/96", "64:ff9b::1:0:0", false},

		// 64:ff9b:1::/48 — NAT64 local-use prefix.
		{"64:ff9b:1::/48", "64:ff9b:1::1", true},
		{"64:ff9b:1::/48", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff", true},
		{"64:ff9b:1::/48", "64:ff9b:0:ffff:ffff:ffff:ffff:ffff", false},
		{"64:ff9b:1::/48", "64:ff9b:2::", false},

		// IPv4-mapped IPv6 is unmapped before matching.
		{"mapped", "::ffff:10.0.0.1", true},
		{"mapped", "::ffff:127.0.0.1", true},
		{"mapped", "::ffff:169.254.169.254", true},
		{"mapped", "::ffff:8.8.8.8", false},

		// A zone does not hide a blocked address.
		{"zone", "fe80::1%eth0", true},
		{"zone", "2606:4700::1111%eth0", false},

		// Public addresses.
		{"public", "8.8.8.8", false},
		{"public", "1.1.1.1", false},
		{"public", "93.184.216.34", false},
		{"public", "2606:4700::1111", false},
		{"public", "2001:4860:4860::8888", false},
	}

	for _, tt := range tests {
		t.Run(tt.rng+"/"+tt.addr, func(t *testing.T) {
			t.Parallel()
			addr := netip.MustParseAddr(tt.addr)
			if got := IsBlocked(addr); got != tt.want {
				t.Errorf("IsBlocked(%s) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestIsBlockedInvalidAddrFailsClosed(t *testing.T) {
	t.Parallel()
	if !IsBlocked(netip.Addr{}) {
		t.Fatal("IsBlocked(zero Addr) = false, want true")
	}
}

func TestIsBlockedDoesNotAllocate(t *testing.T) {
	// Not parallel: AllocsPerRun is unreliable with concurrent tests.
	addrs := []netip.Addr{
		netip.MustParseAddr("8.8.8.8"),
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("2606:4700::1111"),
		netip.MustParseAddr("::ffff:127.0.0.1"),
		netip.MustParseAddr("fe80::1%eth0"),
	}
	for _, a := range addrs {
		if n := testing.AllocsPerRun(100, func() { _ = IsBlocked(a) }); n != 0 {
			t.Errorf("IsBlocked(%s) allocates %v times per call, want 0", a, n)
		}
	}
}

func BenchmarkIsBlocked(b *testing.B) {
	public := netip.MustParseAddr("2606:4700::1111")
	b.ReportAllocs()
	for b.Loop() {
		_ = IsBlocked(public)
	}
}
