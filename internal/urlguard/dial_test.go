package urlguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
)

func TestControl(t *testing.T) {
	t.Parallel()

	blockPort := func(port uint16) func(netip.AddrPort) bool {
		return func(ap netip.AddrPort) bool { return ap.Port() == port }
	}

	tests := []struct {
		name      string
		blocked   func(netip.AddrPort) bool
		address   string
		wantBlock bool
	}{
		// Default predicate (nil): the NFR-7 table.
		{name: "default loopback v4", address: "127.0.0.1:80", wantBlock: true},
		{name: "default loopback v6", address: "[::1]:443", wantBlock: true},
		{name: "default metadata", address: "169.254.169.254:80", wantBlock: true},
		{name: "default mapped private", address: "[::ffff:10.0.0.1]:80", wantBlock: true},
		{name: "default link-local with zone", address: "[fe80::1%eth0]:80", wantBlock: true},
		{name: "default public v4", address: "93.184.216.34:443"},
		{name: "default public v6", address: "[2606:4700::1111]:443"},

		// Injected predicate (FR-14 AC2).
		{name: "custom blocks port", blocked: blockPort(8081), address: "127.0.0.1:8081", wantBlock: true},
		{name: "custom allows other port", blocked: blockPort(8081), address: "127.0.0.1:8080"},
		{name: "custom allow all", blocked: func(netip.AddrPort) bool { return false }, address: "10.0.0.1:80"},

		// Malformed addresses fail closed, whatever the predicate says.
		{name: "malformed no port", blocked: func(netip.AddrPort) bool { return false }, address: "127.0.0.1", wantBlock: true},
		{name: "malformed host name", blocked: func(netip.AddrPort) bool { return false }, address: "example.com:80", wantBlock: true},
		{name: "malformed empty", address: "", wantBlock: true},
		{name: "malformed bad port", address: "8.8.8.8:http", wantBlock: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := Control(tt.blocked)("tcp", tt.address, nil)
			if !tt.wantBlock {
				if err != nil {
					t.Fatalf("Control(%q) = %v, want nil", tt.address, err)
				}
				return
			}
			if !errors.Is(err, ErrBlockedAddress) {
				t.Fatalf("Control(%q) = %v, want an error wrapping ErrBlockedAddress", tt.address, err)
			}
		})
	}
}

func TestControlMessageNamesAddress(t *testing.T) {
	t.Parallel()
	err := Control(nil)("tcp4", "10.0.0.5:8080", nil)
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5:8080") {
		t.Fatalf("Control error = %v, want it to name 10.0.0.5:8080", err)
	}
}

func TestIsBlockedAddrPort(t *testing.T) {
	t.Parallel()
	if !IsBlockedAddrPort(netip.MustParseAddrPort("127.0.0.1:65535")) {
		t.Error("127.0.0.1:65535 not blocked")
	}
	if IsBlockedAddrPort(netip.MustParseAddrPort("8.8.8.8:53")) {
		t.Error("8.8.8.8:53 blocked")
	}
}

// TestControlStopsRealDial checks that the error reaches the dialer's caller
// and that no connection is accepted by the listener.
func TestControlStopsRealDial(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan bool, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
		}
		accepted <- err == nil
	}()

	d := net.Dialer{Control: Control(nil)}
	conn, err := d.DialContext(context.WithoutCancel(t.Context()), "tcp", ln.Addr().String())
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("DialContext = %v, want an error wrapping ErrBlockedAddress", err)
	}
	_ = ln.Close() // unblocks Accept with an error if nothing connected
	if <-accepted {
		t.Fatal("listener accepted a connection to a blocked address")
	}
}
