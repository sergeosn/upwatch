package urlguard

import (
	"context"
	"net/netip"
	"strings"
	"time"
)

// Field error codes produced by the registration-time host check (SPEC FR-3, §7.2).
const (
	CodeAddressBlocked   = "address_blocked"
	CodeUnresolvableHost = "unresolvable_host"
)

// ResolveTimeout bounds the name resolution done by CheckHost (FR-3 AC2).
const ResolveTimeout = 3 * time.Second

// CheckHost applies the registration-time SSRF check of SPEC FR-3 to host, the
// host part of a URL returned by Normalize (IPv6 brackets are accepted and
// stripped; a port must not be included).
//
//   - An IP literal is rejected with address_blocked if IsBlocked reports it
//     (AC1). No resolution is done.
//   - A name is resolved with r.LookupNetIP(ctx, "ip", host) under a
//     ResolveTimeout deadline. A resolution error, a timeout or an empty result
//     yields unresolvable_host; if any resolved address is blocked the result is
//     address_blocked naming that address (AC2).
//   - With allowPrivate the blocking is skipped, but names are still resolved
//     and resolution failures still yield unresolvable_host (AC4).
//
// It returns nil when the host is acceptable. r is typically *net.Resolver.
func CheckHost(ctx context.Context, r interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}, host string, allowPrivate bool,
) *Error {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")

	if addr, err := netip.ParseAddr(host); err == nil {
		if !allowPrivate && IsBlocked(addr) {
			return newError(CodeAddressBlocked, "host is a blocked address "+addr.Unmap().String())
		}
		return nil
	}

	if r == nil {
		return newError(CodeUnresolvableHost, "host cannot be resolved")
	}

	ctx, cancel := context.WithTimeout(ctx, ResolveTimeout)
	defer cancel()

	addrs, err := r.LookupNetIP(ctx, "ip", host)
	if err != nil {
		if ctx.Err() != nil {
			return newError(CodeUnresolvableHost, "host resolution timed out")
		}
		return newError(CodeUnresolvableHost, "host cannot be resolved")
	}
	if len(addrs) == 0 {
		return newError(CodeUnresolvableHost, "host resolves to no addresses")
	}
	if allowPrivate {
		return nil
	}
	for _, a := range addrs {
		if IsBlocked(a) {
			return newError(CodeAddressBlocked, "host resolves to a blocked address "+a.Unmap().String())
		}
	}
	return nil
}
