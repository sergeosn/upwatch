package httpapi

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

// Field error codes of SPEC §7.2 produced by site validation. The url codes
// come from urlguard.
const (
	fieldCodeEmpty                 = "empty"
	fieldCodeTooLong               = "too_long"
	fieldCodeInvalidCharacters     = "invalid_characters"
	fieldCodeOutOfRange            = "out_of_range"
	fieldCodeTimeoutBudgetExceeded = "timeout_budget_exceeded"
)

// maxNameRunes is the maximum length of a site name, in runes (SPEC §7.4.2).
const maxNameRunes = 100

// Limits holds the configured interval and timeout bounds, defaults and the
// retry settings used by the budget rule (SPEC §7.4.2, §8.1). Every duration
// is a whole number of seconds, as config.Load guarantees.
type Limits struct {
	DefaultInterval time.Duration // DEFAULT_INTERVAL
	MinInterval     time.Duration // MIN_INTERVAL
	MaxInterval     time.Duration // MAX_INTERVAL
	DefaultTimeout  time.Duration // DEFAULT_TIMEOUT
	MaxTimeout      time.Duration // MAX_TIMEOUT
	// Retries and RetryDelay feed the budget rule (FR-12).
	Retries    int           // CHECK_RETRIES
	RetryDelay time.Duration // CHECK_RETRY_DELAY
	// MaxSites is MAX_SITES, passed to CreateSite (FR-9); <= 0 means no limit.
	MaxSites int
}

// Resolver resolves host names for the registration-time SSRF check (SPEC
// §5.2, FR-3). It is satisfied by *net.Resolver and faked in tests.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// hostChecker applies the registration-time SSRF check of FR-3 to the host
// of a normalized URL.
type hostChecker struct {
	resolver     Resolver
	allowPrivate bool
}

// check returns the url field error for the host of normalized, or nil when
// the host is acceptable. normalized must come from urlguard.Normalize.
func (h hostChecker) check(ctx context.Context, normalized string) *FieldError {
	u, err := url.Parse(normalized)
	if err != nil { // unreachable for Normalize output; fail closed anyway
		return &FieldError{Field: "url", Code: urlguard.CodeInvalidURL, Message: "is not a valid URL"}
	}
	// Hostname strips IPv6 brackets and the port, as CheckHost expects.
	if herr := urlguard.CheckHost(ctx, h.resolver, u.Hostname(), h.allowPrivate); herr != nil {
		return &FieldError{Field: "url", Code: herr.Code, Message: herr.Message}
	}
	return nil
}

// createSiteRequest is the body of POST /api/v1/sites (SPEC §7.4.2). Pointer
// fields distinguish an absent key from a zero value.
type createSiteRequest struct {
	URL             *string `json:"url"`
	Name            *string `json:"name"`
	IntervalSeconds *int    `json:"interval_seconds"`
	TimeoutSeconds  *int    `json:"timeout_seconds"`
	Enabled         *bool   `json:"enabled"`
}

// validateCreate validates req against lim and fills in defaults (FR-1 AC2,
// FR-2, SPEC §7.4.2). A URL that normalizes is then checked by hosts (FR-3),
// which may resolve its host name. All field errors are collected, sorted by
// field name; the returned site is meaningful only when there are none.
func validateCreate(ctx context.Context, req createSiteRequest, lim Limits, hosts hostChecker) (domain.NewSite, []FieldError) {
	var errs []FieldError

	rawURL := ""
	if req.URL != nil {
		rawURL = *req.URL
	}
	normalized, uerr := urlguard.Normalize(rawURL)
	if uerr != nil {
		errs = append(errs, FieldError{Field: "url", Code: uerr.Code, Message: uerr.Message})
	} else if fe := hosts.check(ctx, normalized); fe != nil {
		errs = append(errs, *fe)
	}

	name := ""
	if req.Name != nil {
		var fe *FieldError
		name, fe = validateName(*req.Name)
		if fe != nil {
			errs = append(errs, *fe)
		}
	} else if uerr == nil {
		name = urlguard.DefaultName(normalized)
	}

	interval := wholeSeconds(lim.DefaultInterval)
	intervalOK := true
	if req.IntervalSeconds != nil {
		interval = *req.IntervalSeconds
		if fe := checkRange("interval_seconds", interval, wholeSeconds(lim.MinInterval), wholeSeconds(lim.MaxInterval)); fe != nil {
			errs = append(errs, *fe)
			intervalOK = false
		}
	}

	timeout := wholeSeconds(lim.DefaultTimeout)
	timeoutOK := true
	if req.TimeoutSeconds != nil {
		timeout = *req.TimeoutSeconds
		if fe := checkRange("timeout_seconds", timeout, 1, wholeSeconds(lim.MaxTimeout)); fe != nil {
			errs = append(errs, *fe)
			timeoutOK = false
		}
	}

	// The budget rule applies to the resulting values, defaults included
	// (PLAN R-17); it is meaningless when either value is already out of range.
	if intervalOK && timeoutOK {
		if fe := checkBudget(interval, timeout, lim); fe != nil {
			errs = append(errs, *fe)
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	if len(errs) > 0 {
		return domain.NewSite{}, sortFieldErrors(errs)
	}
	return domain.NewSite{
		Name:            name,
		URL:             normalized,
		IntervalSeconds: interval,
		TimeoutSeconds:  timeout,
		Enabled:         enabled,
	}, nil
}

// validateName trims raw and checks it is 1–100 runes without control
// characters (SPEC §7.4.2). It returns the trimmed name.
func validateName(raw string) (string, *FieldError) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", &FieldError{Field: "name", Code: fieldCodeEmpty, Message: "must not be empty"}
	case utf8.RuneCountInString(name) > maxNameRunes:
		return "", &FieldError{
			Field: "name", Code: fieldCodeTooLong,
			Message: fmt.Sprintf("must be at most %d characters", maxNameRunes),
		}
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "", &FieldError{Field: "name", Code: fieldCodeInvalidCharacters, Message: "must not contain control characters"}
	}
	return name, nil
}

// checkRange reports an out_of_range error for field unless lo ≤ v ≤ hi.
func checkRange(field string, v, lo, hi int) *FieldError {
	if v >= lo && v <= hi {
		return nil
	}
	return &FieldError{
		Field: field, Code: fieldCodeOutOfRange,
		Message: fmt.Sprintf("must be between %d and %d", lo, hi),
	}
}

// checkBudget applies the budget rule of SPEC §7.4.2:
// timeout × (1 + retries) + retries × retry delay ≤ interval, so a check in
// the worst case finishes before the site is due again (SPEC §8.1).
func checkBudget(interval, timeout int, lim Limits) *FieldError {
	worst := time.Duration(timeout)*time.Second*time.Duration(1+lim.Retries) +
		time.Duration(lim.Retries)*lim.RetryDelay
	if worst <= time.Duration(interval)*time.Second {
		return nil
	}
	return &FieldError{
		Field: "timeout_seconds", Code: fieldCodeTimeoutBudgetExceeded,
		Message: fmt.Sprintf(
			"timeout_seconds × (1 + %d retries) + %d × %s retry delay = %s exceeds interval_seconds %d",
			lim.Retries, lim.Retries, lim.RetryDelay, worst, interval),
	}
}

// wholeSeconds converts a configured duration to the seconds used on the wire.
func wholeSeconds(d time.Duration) int {
	return int(d / time.Second)
}
