package domain_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/sergeosn/upwatch/internal/domain"
)

func TestStatusValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status domain.Status
		want   bool
	}{
		{domain.StatusUnknown, true},
		{domain.StatusUp, true},
		{domain.StatusDown, true},
		{"", false},
		{"UP", false},
		{"flapping", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.status), func(t *testing.T) {
			t.Parallel()
			if got := tt.status.Valid(); got != tt.want {
				t.Errorf("Status(%q).Valid() = %v, want %v", tt.status, got, tt.want)
			}
		})
	}
}

func TestErrorKindValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind domain.ErrorKind
		want bool
	}{
		{domain.ErrorKindNone, true},
		{domain.ErrorKindTimeout, true},
		{domain.ErrorKindDNS, true},
		{domain.ErrorKindConnection, true},
		{domain.ErrorKindTLS, true},
		{domain.ErrorKindHTTPStatus, true},
		{domain.ErrorKindTooManyRedirects, true},
		{domain.ErrorKindBlockedAddress, true},
		{domain.ErrorKindOther, true},
		{"refused", false},
		{"Timeout", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.kind), func(t *testing.T) {
			t.Parallel()
			if got := tt.kind.Valid(); got != tt.want {
				t.Errorf("ErrorKind(%q).Valid() = %v, want %v", tt.kind, got, tt.want)
			}
		})
	}
}

func TestErrorKindValuesMatchSchema(t *testing.T) {
	t.Parallel()

	// The strings are stored in checks.error_kind and must match the CHECK constraint (SPEC §6.2).
	want := map[domain.ErrorKind]string{
		domain.ErrorKindTimeout:          "timeout",
		domain.ErrorKindDNS:              "dns",
		domain.ErrorKindConnection:       "connection",
		domain.ErrorKindTLS:              "tls",
		domain.ErrorKindHTTPStatus:       "http_status",
		domain.ErrorKindTooManyRedirects: "too_many_redirects",
		domain.ErrorKindBlockedAddress:   "blocked_address",
		domain.ErrorKindOther:            "other",
	}
	for k, s := range want {
		if string(k) != s {
			t.Errorf("ErrorKind = %q, want %q", k, s)
		}
	}
}

func TestSentinelErrorsAreDistinct(t *testing.T) {
	t.Parallel()

	sentinels := []error{domain.ErrNotFound, domain.ErrAlreadyExists, domain.ErrLimitReached}
	for i, a := range sentinels {
		wrapped := fmt.Errorf("repo: %w", a)
		for j, b := range sentinels {
			if got, want := errors.Is(wrapped, b), i == j; got != want {
				t.Errorf("errors.Is(wrap(%v), %v) = %v, want %v", a, b, got, want)
			}
		}
	}
}

func TestNotificationKindValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind domain.NotificationKind
		want bool
	}{
		{domain.NotificationDown, true},
		{domain.NotificationUp, true},
		{domain.NotificationFlappingStart, true},
		{domain.NotificationFlappingEnd, true},
		{"", false},
		{"DOWN", false},
		{"flapping", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.kind), func(t *testing.T) {
			t.Parallel()
			if got := tt.kind.Valid(); got != tt.want {
				t.Errorf("NotificationKind(%q).Valid() = %v, want %v", tt.kind, got, tt.want)
			}
		})
	}
}
