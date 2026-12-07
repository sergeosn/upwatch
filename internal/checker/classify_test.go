package checker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

// urlErr wraps err the way net/http.Client.Do does.
func urlErr(err error) error {
	return &url.Error{Op: "Get", URL: "https://example.com/p?token=secret", Err: err}
}

// dialErr wraps err the way net.Dialer does.
func dialErr(err error) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: err}
}

func TestClassify(t *testing.T) {
	t.Parallel()

	dnsNotFound := &net.DNSError{Err: "no such host", Name: "nonexistent.invalid", IsNotFound: true}
	certVerify := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	refused := os.NewSyscallError("connect", syscall.ECONNREFUSED)
	blocked := fmt.Errorf("urlguard: refusing to connect to 10.0.0.5:80: %w", urlguard.ErrBlockedAddress)

	tests := []struct {
		name        string
		err         error
		deadlineHit bool
		want        domain.ErrorKind
	}{
		// No error.
		{name: "nil", err: nil, want: domain.ErrorKindNone},

		// timeout.
		{name: "attempt deadline hit with nil error", err: nil, deadlineHit: true, want: domain.ErrorKindTimeout},
		{name: "attempt deadline wins over connection error", err: urlErr(io.EOF), deadlineHit: true, want: domain.ErrorKindTimeout},
		{name: "attempt deadline wins over dns error", err: urlErr(dialErr(dnsNotFound)), deadlineHit: true, want: domain.ErrorKindTimeout},
		{name: "context deadline exceeded", err: urlErr(context.DeadlineExceeded), want: domain.ErrorKindTimeout},
		{name: "wrapped context deadline exceeded", err: fmt.Errorf("attempt: %w", urlErr(context.DeadlineExceeded)), want: domain.ErrorKindTimeout},
		{name: "net timeout on read", err: urlErr(&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}), want: domain.ErrorKindTimeout},
		{name: "dns timeout", err: urlErr(dialErr(&net.DNSError{Err: "i/o timeout", Name: "h", IsTimeout: true})), want: domain.ErrorKindTimeout},

		// dns.
		{name: "dns error", err: dnsNotFound, want: domain.ErrorKindDNS},
		{name: "dns error in dial in url error", err: urlErr(dialErr(dnsNotFound)), want: domain.ErrorKindDNS},
		{name: "dns error wrapped with %w", err: fmt.Errorf("check: %w", urlErr(dialErr(dnsNotFound))), want: domain.ErrorKindDNS},

		// tls.
		{name: "certificate verification error", err: urlErr(certVerify), want: domain.ErrorKindTLS},
		{name: "certificate verification error wrapped", err: fmt.Errorf("check: %w", urlErr(certVerify)), want: domain.ErrorKindTLS},
		{name: "x509 unknown authority", err: urlErr(x509.UnknownAuthorityError{}), want: domain.ErrorKindTLS},
		{name: "x509 hostname", err: urlErr(x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"}), want: domain.ErrorKindTLS},
		{name: "x509 certificate invalid", err: urlErr(x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: x509.NotAuthorizedToSign}), want: domain.ErrorKindTLS},
		{name: "x509 system roots", err: urlErr(x509.SystemRootsError{}), want: domain.ErrorKindTLS},
		{name: "x509 constraint violation", err: urlErr(x509.ConstraintViolationError{}), want: domain.ErrorKindTLS},
		{name: "tls record header", err: urlErr(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), want: domain.ErrorKindTLS},
		{name: "tls alert", err: urlErr(tls.AlertError(40)), want: domain.ErrorKindTLS},
		{name: "remote handshake alert", err: urlErr(&net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")}), want: domain.ErrorKindTLS},
		{name: "local handshake alert", err: urlErr(&net.OpError{Op: "local error", Err: errors.New("tls: bad certificate")}), want: domain.ErrorKindTLS},

		// too_many_redirects.
		{name: "too many redirects", err: urlErr(errTooManyRedirects), want: domain.ErrorKindTooManyRedirects},
		{name: "redirect scheme", err: urlErr(errRedirectScheme), want: domain.ErrorKindTooManyRedirects},
		{name: "redirect scheme wrapped", err: urlErr(fmt.Errorf("hop 2: %w", errRedirectScheme)), want: domain.ErrorKindTooManyRedirects},

		// blocked_address (FR-14): the guard's error arrives as a dial error.
		{name: "blocked address in dial", err: urlErr(dialErr(blocked)), want: domain.ErrorKindBlockedAddress},
		{name: "blocked address bare", err: urlguard.ErrBlockedAddress, want: domain.ErrorKindBlockedAddress},
		{name: "attempt deadline wins over blocked address", err: urlErr(dialErr(blocked)), deadlineHit: true, want: domain.ErrorKindTimeout},

		// connection.
		{name: "connection refused", err: urlErr(dialErr(refused)), want: domain.ErrorKindConnection},
		{name: "bare ECONNREFUSED", err: syscall.ECONNREFUSED, want: domain.ErrorKindConnection},
		{name: "connection reset on read", err: urlErr(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}), want: domain.ErrorKindConnection},
		{name: "connection aborted", err: urlErr(&net.OpError{Op: "read", Err: syscall.ECONNABORTED}), want: domain.ErrorKindConnection},
		{name: "broken pipe on write", err: urlErr(&net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}), want: domain.ErrorKindConnection},
		{name: "host unreachable", err: urlErr(dialErr(os.NewSyscallError("connect", syscall.EHOSTUNREACH))), want: domain.ErrorKindConnection},
		{name: "network unreachable", err: urlErr(dialErr(os.NewSyscallError("connect", syscall.ENETUNREACH))), want: domain.ErrorKindConnection},
		{name: "EOF before headers", err: urlErr(io.EOF), want: domain.ErrorKindConnection},
		{name: "unexpected EOF before headers", err: urlErr(fmt.Errorf("transport: %w", io.ErrUnexpectedEOF)), want: domain.ErrorKindConnection},
		{name: "other dial error", err: urlErr(dialErr(errors.New("socket: too many open files"))), want: domain.ErrorKindConnection},

		// other.
		{name: "malformed response", err: urlErr(errors.New(`net/http: HTTP/1.x transport connection broken: malformed HTTP response "garbage"`)), want: domain.ErrorKindOther},
		{name: "plain error", err: errors.New("boom"), want: domain.ErrorKindOther},
		{name: "non-dial op error", err: urlErr(&net.OpError{Op: "read", Err: errors.New("weird")}), want: domain.ErrorKindOther},
		{name: "context canceled", err: urlErr(context.Canceled), want: domain.ErrorKindOther},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classify(tc.err, tc.deadlineHit)
			if got != tc.want {
				t.Errorf("classify(%v, %t) = %q, want %q", tc.err, tc.deadlineHit, got, tc.want)
			}
			if !got.Valid() || got == domain.ErrorKindHTTPStatus {
				t.Errorf("classify returned kind %q, which it must never produce", got)
			}
		})
	}
}

func TestErrorMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "url error wrapper dropped", err: urlErr(io.EOF), want: "EOF"},
		{name: "nested url errors dropped", err: urlErr(urlErr(errTooManyRedirects)), want: "too many redirects"},
		{name: "url error with nil inner keeps op", err: &url.Error{Op: "Get", URL: "https://h/?q=1"}, want: "Get"},
		{name: "dial error kept", err: urlErr(dialErr(os.NewSyscallError("connect", syscall.ECONNREFUSED))), want: "dial tcp: connect: connection refused"},
		{
			name: "query string removed from url in message",
			err:  errors.New(`redirect to "https://h/p?token=x" refused`),
			want: `redirect to "https://h/p" refused`,
		},
		{
			name: "query and fragment removed from bare url",
			err:  fmt.Errorf("hop: %w", errors.New("stopped at https://h/p?token=x#frag after 5 hops")),
			want: "hop: stopped at https://h/p after 5 hops",
		},
		{
			name: "several urls",
			err:  errors.New("http://a/x?k=1 -> https://b:8443/y?token=x"),
			want: "http://a/x -> https://b:8443/y",
		},
		{name: "url without query kept", err: errors.New("bad https://h/p"), want: "bad https://h/p"},
		{name: "invalid utf-8 replaced", err: errors.New("bad \xff byte"), want: "bad � byte"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := errorMessage(tc.err); got != tc.want {
				t.Errorf("errorMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestErrorMessageNoQueryString(t *testing.T) {
	t.Parallel()

	errs := []error{
		errors.New("Get https://h/p?token=x: EOF"),
		urlErr(errors.New("redirect to https://h/p?token=x")),
		&url.Error{Op: "Get", URL: "https://h/p?token=x", Err: io.EOF},
	}
	for _, err := range errs {
		if got := errorMessage(err); strings.Contains(got, "token=x") {
			t.Errorf("errorMessage(%q) = %q, still contains the query string", err, got)
		}
	}
}

func TestErrorMessageTruncation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		msg       string
		wantTrunc bool
	}{
		{name: "600 bytes of 2-byte runes", msg: strings.Repeat("é", 300), wantTrunc: true},
		{name: "600 bytes of 3-byte runes", msg: strings.Repeat("€", 200), wantTrunc: true},
		{name: "600 bytes of 4-byte runes", msg: strings.Repeat("😀", 150), wantTrunc: true},
		{name: "cut lands inside a rune", msg: "x" + strings.Repeat("€", 200), wantTrunc: true},
		{name: "513 ascii bytes", msg: strings.Repeat("a", maxErrorBytes+1), wantTrunc: true},
		{name: "exactly 512 bytes", msg: strings.Repeat("a", maxErrorBytes), wantTrunc: false},
		{name: "short", msg: "short", wantTrunc: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := errorMessage(errors.New(tc.msg))
			if len(got) > maxErrorBytes {
				t.Errorf("len = %d, want ≤ %d", len(got), maxErrorBytes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("result is not valid UTF-8: %q", got)
			}
			if !tc.wantTrunc {
				if got != tc.msg {
					t.Errorf("got %q, want unchanged %q", got, tc.msg)
				}
				return
			}
			if !strings.HasSuffix(got, ellipsis) {
				t.Errorf("truncated message does not end with %q: %q", ellipsis, got)
			}
			prefix := strings.TrimSuffix(got, ellipsis)
			if !strings.HasPrefix(tc.msg, prefix) {
				t.Errorf("truncated message is not a prefix of the original")
			}
			// The cut must keep as much as fits: adding the next rune would overflow.
			_, next := utf8.DecodeRuneInString(tc.msg[len(prefix):])
			if len(prefix)+next+len(ellipsis) <= maxErrorBytes {
				t.Errorf("cut too early: kept %d bytes, next rune of %d bytes would fit", len(prefix), next)
			}
		})
	}
}

func TestStatusMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code int
		want string
	}{
		{code: 503, want: "unexpected status 503"},
		{code: 404, want: "unexpected status 404"},
		{code: 100, want: "unexpected status 100"},
	}
	for _, tc := range tests {
		if got := statusMessage(tc.code); got != tc.want {
			t.Errorf("statusMessage(%d) = %q, want %q", tc.code, got, tc.want)
		}
	}
}
