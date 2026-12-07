package urlguard

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// ErrBlockedAddress is returned (wrapped) by the Control function when a dial
// targets a blocked address (FR-14). Callers detect it with errors.Is.
var ErrBlockedAddress = errors.New("blocked address")

// IsBlockedAddrPort reports whether the address part of ap is blocked
// (IsBlocked); the port is ignored. It is the default predicate for Control.
func IsBlockedAddrPort(ap netip.AddrPort) bool {
	return IsBlocked(ap.Addr())
}

// Control returns a function for net.Dialer.Control that refuses, before the
// socket connects, every dial whose "ip:port" address satisfies blocked
// (FR-14 AC1). Because it sees the IP actually dialed, it also covers redirects
// and DNS rebinding. A nil blocked uses IsBlockedAddrPort. An address that
// cannot be parsed is refused too, so the guard fails closed. The returned
// error wraps ErrBlockedAddress.
func Control(blocked func(netip.AddrPort) bool) func(network, address string, c syscall.RawConn) error {
	if blocked == nil {
		blocked = IsBlockedAddrPort
	}
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("urlguard: cannot parse dialed address %q: %w", address, ErrBlockedAddress)
		}
		if blocked(ap) {
			return fmt.Errorf("urlguard: refusing to connect to %s: %w", ap, ErrBlockedAddress)
		}
		return nil
	}
}
