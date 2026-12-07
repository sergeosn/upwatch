package config

import (
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// redactedValue replaces a secret, or the secret part of a value, in Summary.
const redactedValue = "xxxxx"

// Summary returns every setting as a log attribute, keyed by its YAML name, for
// the startup log line (SPEC §12.1). Secret keys are masked; DATABASE_URL keeps
// everything but its password (NFR-9). Durations are rendered as strings.
func (c Config) Summary() []slog.Attr {
	keys := registry()
	attrs := make([]slog.Attr, 0, len(keys))
	for _, k := range keys {
		attrs = append(attrs, slog.Attr{Key: k.yamlName(), Value: summaryValue(k, k.value(&c))})
	}
	return attrs
}

func summaryValue(k key, v any) slog.Value {
	if k.secret {
		s, ok := v.(string)
		switch {
		case ok && s == "":
			return slog.StringValue("") // not set: nothing to hide
		case ok && k.redact != nil:
			return slog.StringValue(k.redact(s))
		default:
			return slog.StringValue(redactedValue)
		}
	}
	switch v := v.(type) {
	case string:
		return slog.StringValue(v)
	case int:
		return slog.IntValue(v)
	case bool:
		return slog.BoolValue(v)
	case time.Duration:
		return slog.StringValue(v.String())
	default:
		return slog.AnyValue(v)
	}
}

// kvPasswordPattern matches the password settings of a key/value DSN
// (`password=...`, `sslpassword='...'`), quoted or not. It is compiled on use
// (once per startup) so the package keeps no global state.
const kvPasswordPattern = `(?i)(\b(?:ssl)?password\s*=\s*)('(?:[^'\\]|\\.)*'|\S*)` //nolint:gosec // G101: a pattern that finds passwords, not a credential.

// redactDSN removes the passwords from a pgx connection string, in either URL
// form (userinfo and query parameters) or key/value form. A URL that cannot be
// parsed is masked whole, because its password cannot be located safely.
func redactDSN(dsn string) string {
	if !strings.Contains(dsn, "://") {
		return regexp.MustCompile(kvPasswordPattern).ReplaceAllString(dsn, "${1}"+redactedValue)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		return redactedValue
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return redactedValue
	}
	changed := false
	for name := range q {
		if n := strings.ToLower(name); n == "password" || n == "sslpassword" {
			q.Set(name, redactedValue)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	// A DSN has no use for a fragment, but a '#' in an unescaped password
	// starts one; drop it rather than print what may be part of a password.
	u.Fragment, u.RawFragment = "", ""
	return u.Redacted()
}
