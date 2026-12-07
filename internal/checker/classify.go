// Package checker performs HTTP checks of monitored sites (SPEC FR-11, FR-12)
// and classifies their failures into error kinds (FR-13).
package checker

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

// maxErrorBytes is the maximum length of a stored error message (FR-13 AC2).
const maxErrorBytes = 512

// ellipsis marks a truncated error message.
const ellipsis = "…"

// Redirect policy errors returned by the client's CheckRedirect. Both classify
// as too_many_redirects (FR-11 AC2, FR-13).
var (
	errTooManyRedirects = errors.New("too many redirects")
	errRedirectScheme   = errors.New("redirect to a non-http(s) scheme")
)

// connErrnos are the socket errors that classify as connection failures.
var connErrnos = []syscall.Errno{
	syscall.ECONNREFUSED,
	syscall.ECONNRESET,
	syscall.ECONNABORTED,
	syscall.EHOSTUNREACH,
	syscall.ENETUNREACH,
	syscall.EPIPE,
}

// urlPattern matches an absolute URL inside an error message.
var urlPattern = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>]+`)

// classify maps the error of one check attempt to exactly one error kind
// (FR-13). attemptDeadlineHit reports that the attempt's own deadline expired,
// which wins over whatever error the transport surfaced. A nil error with no
// deadline hit is ErrorKindNone. A dial refused by the SSRF guard is
// blocked_address (FR-14), checked before the generic dial failure.
func classify(err error, attemptDeadlineHit bool) domain.ErrorKind {
	if attemptDeadlineHit {
		return domain.ErrorKindTimeout
	}
	if err == nil {
		return domain.ErrorKindNone
	}

	if errors.Is(err, urlguard.ErrBlockedAddress) {
		return domain.ErrorKindBlockedAddress
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return domain.ErrorKindTimeout
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return domain.ErrorKindDNS
	}

	if errors.Is(err, errTooManyRedirects) || errors.Is(err, errRedirectScheme) {
		return domain.ErrorKindTooManyRedirects
	}

	if isTLSError(err) {
		return domain.ErrorKindTLS
	}

	if isConnectionError(err) {
		return domain.ErrorKindConnection
	}

	return domain.ErrorKindOther
}

// isTLSError reports whether err is a TLS handshake or certificate
// verification failure.
func isTLSError(err error) bool {
	var (
		certErr      *tls.CertificateVerificationError
		recordErr    tls.RecordHeaderError
		alertErr     tls.AlertError
		unknownAuth  x509.UnknownAuthorityError
		hostnameErr  x509.HostnameError
		invalidErr   x509.CertificateInvalidError
		rootsErr     x509.SystemRootsError
		constraintEr x509.ConstraintViolationError
		opErr        *net.OpError
	)
	switch {
	case errors.As(err, &certErr),
		errors.As(err, &recordErr),
		errors.As(err, &alertErr),
		errors.As(err, &unknownAuth),
		errors.As(err, &hostnameErr),
		errors.As(err, &invalidErr),
		errors.As(err, &rootsErr),
		errors.As(err, &constraintEr):
		return true
	case errors.As(err, &opErr):
		// crypto/tls reports handshake alerts as *net.OpError with these ops.
		return opErr.Op == "remote error" || opErr.Op == "local error"
	default:
		return false
	}
}

// isConnectionError reports whether err is a refused, reset or unreachable
// connection, an EOF before response headers, or any dial failure.
func isConnectionError(err error) bool {
	for _, errno := range connErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// errorMessage returns a human-readable message for a failed attempt
// (FR-13 AC2): the *url.Error wrapper (which names the request URL) is dropped,
// query strings of any URL left in the text are removed, and the result is at
// most maxErrorBytes of valid UTF-8, ending in "…" when truncated.
func errorMessage(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	for errors.As(err, &urlErr) {
		err = urlErr.Err
		if err == nil {
			return truncate(sanitize(urlErr.Op))
		}
	}
	return truncate(sanitize(err.Error()))
}

// statusMessage returns the error message for a response whose status code is
// outside 200–399 (FR-13 AC2).
func statusMessage(code int) string {
	return fmt.Sprintf("unexpected status %d", code)
}

// sanitize removes the query string (and anything after it, such as a
// fragment) from every URL in msg and replaces invalid UTF-8.
func sanitize(msg string) string {
	msg = strings.ToValidUTF8(msg, "�")
	return urlPattern.ReplaceAllStringFunc(msg, func(u string) string {
		if i := strings.IndexByte(u, '?'); i >= 0 {
			return u[:i]
		}
		return u
	})
}

// truncate shortens msg to at most maxErrorBytes bytes on a UTF-8 boundary,
// appending the ellipsis when it cuts anything. msg must be valid UTF-8.
func truncate(msg string) string {
	if len(msg) <= maxErrorBytes {
		return msg
	}
	cut := maxErrorBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + ellipsis
}
