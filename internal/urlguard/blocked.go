package urlguard

import "net/netip"

// blockedPrefixes is the exact range table of SPEC NFR-7. It is parsed once at
// package initialisation and never modified, so IsBlocked can read it
// concurrently without synchronisation.
var blockedPrefixes = []netip.Prefix{
	// "this" network
	netip.MustParsePrefix("0.0.0.0/8"),
	// private (RFC 1918)
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	// carrier-grade NAT
	netip.MustParsePrefix("100.64.0.0/10"),
	// loopback
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	// link-local (incl. cloud metadata 169.254.169.254)
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	// IETF protocol assignments
	netip.MustParsePrefix("192.0.0.0/24"),
	// documentation
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001:db8::/32"),
	// benchmarking
	netip.MustParsePrefix("198.18.0.0/15"),
	// multicast
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("ff00::/8"),
	// reserved, broadcast
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	// unspecified
	netip.MustParsePrefix("::/128"),
	// unique local
	netip.MustParsePrefix("fc00::/7"),
	// NAT64 (can map to internal IPv4)
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// IsBlocked reports whether addr lies in one of the blocked ranges of SPEC
// NFR-7. IPv4-mapped IPv6 addresses (::ffff:a.b.c.d) are unmapped and any IPv6
// zone is dropped before matching. An invalid (zero) Addr is reported as
// blocked, so callers fail closed. IsBlocked does not allocate.
func IsBlocked(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	// netip.Prefix.Contains is false for any address with a zone, which would
	// let "fe80::1%eth0" slip through; the zone does not change the address.
	addr = addr.Unmap().WithZone("")
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
