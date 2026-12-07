package urlguard

import (
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	t.Parallel()

	// 2049 bytes: one byte over MaxURLLength.
	tooLong := "https://example.com/" + strings.Repeat("a", MaxURLLength+1-len("https://example.com/"))
	// Exactly MaxURLLength bytes: accepted.
	maxLen := "https://example.com/" + strings.Repeat("a", MaxURLLength-len("https://example.com/"))

	tests := []struct {
		name     string
		in       string
		want     string // normalized URL when wantCode is empty
		wantCode string
	}{
		// FR-2 AC3 table.
		{name: "AC3 plain https", in: "https://example.com", want: "https://example.com/"},
		{name: "AC3 upper http default port fragment", in: "HTTP://Example.com:80/a?b=1#c", want: "http://example.com/a?b=1"},
		{name: "AC3 non-default port", in: "https://example.com:8443/x", want: "https://example.com:8443/x"},
		{name: "AC3 ftp scheme", in: "ftp://example.com/", wantCode: CodeSchemeNotAllowed},
		{name: "AC3 no scheme", in: "example.com", wantCode: CodeSchemeNotAllowed},
		{name: "AC3 no host", in: "https://", wantCode: CodeInvalidURL},
		{name: "AC3 userinfo", in: "https://user:pw@example.com/", wantCode: CodeInvalidURL}, //nolint:gosec // G101: verbatim FR-2 AC3 input, not a credential.
		{name: "AC3 port 0", in: "https://example.com:0/", wantCode: CodeInvalidURL},
		{name: "AC3 port 70000", in: "https://example.com:70000/", wantCode: CodeInvalidURL},
		{name: "AC3 non-ASCII host", in: "https://пример.рф/", wantCode: CodeInvalidURL},
		{name: "AC3 2049 bytes", in: tooLong, wantCode: CodeTooLong},
		{name: "AC3 empty", in: "", wantCode: CodeRequired},

		// FR-2 AC2 example.
		{name: "AC2 example", in: "HTTPS://Example.COM:443?a=1#x", want: "https://example.com/?a=1"},

		// Extra cases required by T-07.
		{name: "uppercase scheme", in: "HtTpS://example.com/p", want: "https://example.com/p"},
		{name: "IPv6 literal", in: "http://[2001:DB8::1]/", want: "http://[2001:db8::1]/"},
		{name: "IPv6 literal default port", in: "https://[::1]:443", want: "https://[::1]/"},
		{name: "IPv6 literal custom port", in: "http://[::1]:8080/x", want: "http://[::1]:8080/x"},
		{name: "question mark with empty query", in: "https://example.com/a?", want: "https://example.com/a"},
		{name: "question mark empty query no path", in: "https://example.com?#frag", want: "https://example.com/"},

		// Boundaries and other edges.
		{name: "exactly max length", in: maxLen, want: maxLen},
		{name: "port 1", in: "http://example.com:1/", want: "http://example.com:1/"},
		{name: "port 65535", in: "http://example.com:65535/", want: "http://example.com:65535/"},
		{name: "port 65536", in: "http://example.com:65536/", wantCode: CodeInvalidURL},
		{name: "https on port 80 kept", in: "https://example.com:80/", want: "https://example.com:80/"},
		{name: "http on port 443 kept", in: "http://example.com:443/", want: "http://example.com:443/"},
		{name: "leading zeros in port", in: "http://example.com:0080/", want: "http://example.com/"},
		{name: "empty port", in: "http://example.com:/a", want: "http://example.com/a"},
		{name: "query kept byte-for-byte", in: "https://example.com/p?B=2&a=%2F&a=1", want: "https://example.com/p?B=2&a=%2F&a=1"},
		{name: "path case kept", in: "https://Example.com/A/B", want: "https://example.com/A/B"},
		{name: "punycode host", in: "https://XN--E1AFMKFD.xn--p1ai/", want: "https://xn--e1afmkfd.xn--p1ai/"},
		{name: "empty user", in: "https://@example.com/", wantCode: CodeInvalidURL},
		{name: "user only", in: "https://user@example.com/", wantCode: CodeInvalidURL},
		{name: "port without host", in: "https://:8080/", wantCode: CodeInvalidURL},
		{name: "opaque URL", in: "https:example.com", wantCode: CodeInvalidURL},
		{name: "unparsable", in: "http://[::1", wantCode: CodeInvalidURL},
		{name: "control character", in: "https://example.com/\x7f", wantCode: CodeInvalidURL},
		{name: "javascript scheme", in: "javascript:alert(1)", wantCode: CodeSchemeNotAllowed},
		{name: "host and port without scheme", in: "example.com:8080", wantCode: CodeSchemeNotAllowed},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := Normalize(tc.in)
			if tc.wantCode != "" {
				if err == nil {
					t.Fatalf("Normalize(%q) = %q, nil; want error %q", tc.in, got, tc.wantCode)
				}
				if err.Code != tc.wantCode {
					t.Fatalf("Normalize(%q) code = %q, want %q", tc.in, err.Code, tc.wantCode)
				}
				if err.Message == "" {
					t.Errorf("Normalize(%q) error has empty message", tc.in)
				}
				if got != "" {
					t.Errorf("Normalize(%q) = %q on error, want empty", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize(%q) error = %v, want %q", tc.in, err, tc.want)
			}
			if got != tc.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// Normalization is idempotent.
			again, err := Normalize(got)
			if err != nil || again != got {
				t.Errorf("Normalize(%q) = %q, %v; want idempotent %q", got, again, err, got)
			}
		})
	}
}

func TestErrorString(t *testing.T) {
	t.Parallel()

	_, err := Normalize("ftp://example.com/")
	if err == nil {
		t.Fatal("Normalize(ftp) = nil error")
	}
	if got := err.Error(); !strings.HasPrefix(got, CodeSchemeNotAllowed+": ") {
		t.Errorf("Error() = %q, want prefix %q", got, CodeSchemeNotAllowed+": ")
	}
}

func TestErrorDoesNotLeakURL(t *testing.T) {
	t.Parallel()

	const secret = "s3cret"
	for _, in := range []string{
		"https://user:" + secret + "@example.com/",
		"ftp://example.com/?token=" + secret,
		"https://example.com:99999/?token=" + secret,
	} {
		_, err := Normalize(in)
		if err == nil {
			t.Fatalf("Normalize(%q) = nil error", in)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("Normalize(%q) error %q leaks the URL", in, err.Error())
		}
	}
}

func TestDefaultName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: "https://example.com/", want: "example.com"},
		{in: "http://example.com/a?b=1", want: "example.com"},
		{in: "https://example.com:8443/x", want: "example.com:8443"},
		{in: "http://example.com:443/", want: "example.com:443"},
		{in: "https://[::1]/", want: "[::1]"},
		{in: "http://[::1]:8080/", want: "[::1]:8080"},
		// Not normalized: default port still dropped, host lower-cased.
		{in: "HTTPS://Example.COM:443/", want: "example.com"},
		// Out-of-range port: host returned as is.
		{in: "http://example.com:99999/", want: "example.com:99999"},
		// Unparsable or host-less input is returned unchanged.
		{in: "http://[::1", want: "http://[::1"},
		{in: "not a url", want: "not a url"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()

			if got := DefaultName(tc.in); got != tc.want {
				t.Errorf("DefaultName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDefaultNameOfNormalize(t *testing.T) {
	t.Parallel()

	// FR-1 AC2: name = URL host, with :port only if non-default.
	for in, want := range map[string]string{
		"HTTPS://Example.COM:443?a=1#x": "example.com",
		"HTTP://Example.com:8080/a":     "example.com:8080",
	} {
		n, err := Normalize(in)
		if err != nil {
			t.Fatalf("Normalize(%q) error = %v", in, err)
		}
		if got := DefaultName(n); got != want {
			t.Errorf("DefaultName(Normalize(%q)) = %q, want %q", in, got, want)
		}
	}
}
