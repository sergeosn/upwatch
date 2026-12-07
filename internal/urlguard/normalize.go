// Package urlguard validates and normalizes monitored URLs (SPEC FR-2) and, in
// later stages, guards against requests to internal addresses (FR-3, FR-14, NFR-7).
package urlguard

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// MaxURLLength is the maximum accepted length of a raw URL, in bytes (FR-2 AC1).
const MaxURLLength = 2048

// Field error codes produced by this package (SPEC §7.2).
const (
	CodeRequired         = "required"
	CodeTooLong          = "too_long"
	CodeInvalidURL       = "invalid_url"
	CodeSchemeNotAllowed = "scheme_not_allowed"
)

// Error is a validation failure of the url field: a field error code and a
// human-readable message. It never contains the rejected URL itself.
type Error struct {
	Code    string
	Message string
}

// Error implements the error interface.
func (e *Error) Error() string {
	return e.Code + ": " + e.Message
}

func newError(code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

// Normalize validates raw per FR-2 AC1 and returns its normalized form per
// FR-2 AC2: scheme and host lower-cased, default port removed, fragment
// removed, empty path replaced by "/", query string kept byte-for-byte
// (a bare "?" with an empty query is dropped). IPv6 literals keep their
// brackets. On failure the returned *Error carries the field error code.
func Normalize(raw string) (string, *Error) {
	if raw == "" {
		return "", newError(CodeRequired, "url is required")
	}
	if len(raw) > MaxURLLength {
		return "", newError(CodeTooLong, "url must be at most "+strconv.Itoa(MaxURLLength)+" bytes")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", newError(CodeInvalidURL, "url cannot be parsed")
	}
	// url.Parse already lower-cases the scheme.
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", newError(CodeSchemeNotAllowed, "url scheme must be http or https")
	}
	if u.User != nil {
		return "", newError(CodeInvalidURL, "url must not contain user information")
	}

	hostname := u.Hostname()
	if hostname == "" {
		return "", newError(CodeInvalidURL, "url must have a host")
	}
	if !isASCII(hostname) {
		return "", newError(CodeInvalidURL, "url host must be ASCII (use the punycode form)")
	}

	port, perr := parsePort(u.Port())
	if perr != nil {
		return "", perr
	}

	u.Host = joinHost(strings.ToLower(hostname), port, u.Scheme)
	u.Fragment = ""
	u.RawFragment = ""
	if u.Path == "" {
		u.Path = "/"
		u.RawPath = ""
	}
	if u.RawQuery == "" {
		u.ForceQuery = false
	}
	return u.String(), nil
}

// DefaultName returns the default site name for a URL produced by Normalize:
// its host, with ":port" only when the port is not the scheme's default
// (FR-1 AC2). If normalized cannot be parsed it is returned unchanged.
func DefaultName(normalized string) string {
	u, err := url.Parse(normalized)
	if err != nil || u.Host == "" {
		return normalized
	}
	port, perr := parsePort(u.Port())
	if perr != nil {
		return u.Host
	}
	return joinHost(strings.ToLower(u.Hostname()), port, strings.ToLower(u.Scheme))
}

// parsePort returns 0 for an empty port, the port number for 1–65535, and an
// invalid_url error otherwise.
func parsePort(p string) (int, *Error) {
	if p == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return 0, newError(CodeInvalidURL, "url port must be between 1 and 65535")
	}
	return n, nil
}

// joinHost builds a URL host from a host name and a port, omitting the port
// when it is zero or the scheme's default and bracketing IPv6 literals.
func joinHost(hostname string, port int, scheme string) string {
	if port == 0 || port == defaultPort(scheme) {
		if strings.Contains(hostname, ":") {
			return "[" + hostname + "]"
		}
		return hostname
	}
	return net.JoinHostPort(hostname, strconv.Itoa(port))
}

func defaultPort(scheme string) int {
	switch scheme {
	case "http":
		return 80
	case "https":
		return 443
	default:
		return 0
	}
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
