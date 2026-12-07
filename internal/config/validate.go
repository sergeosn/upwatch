package config

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// Validate checks every per-key rule of the registry and the cross-key rules of
// SPEC §11. It returns nil or an *Error listing all violations sorted by key
// (FR-31 AC3).
func Validate(cfg Config) error {
	if issues := validate(cfg, registry(), nil); len(issues) > 0 {
		return newError(issues)
	}
	return nil
}

// validate returns the rule violations of cfg. Keys in skip already have a
// problem (e.g. an unparsable value): their rules are not run, and neither are
// cross-key rules that involve them, so one mistake is reported once.
func validate(cfg Config, keys []key, skip map[string]bool) []Issue {
	bad := make(map[string]bool, len(skip))
	for k := range skip {
		bad[k] = true
	}

	var issues []Issue
	for _, k := range keys {
		if k.check == nil || bad[k.name] {
			continue
		}
		if err := k.check(&cfg); err != nil {
			if !k.secret {
				err = fmt.Errorf("value %s: %w", displayValue(k.value(&cfg)), err)
			}
			issues = append(issues, Issue{Key: k.name, Err: err})
			bad[k.name] = true
		}
	}

	for _, r := range crossKeyRules() {
		if anyBad(bad, r.deps) {
			continue
		}
		if err := r.check(cfg); err != nil {
			issues = append(issues, Issue{Key: r.key, Err: err})
		}
	}
	return issues
}

func anyBad(bad map[string]bool, names []string) bool {
	for _, n := range names {
		if bad[n] {
			return true
		}
	}
	return false
}

// crossRule is a constraint between keys. key is the setting it is reported
// against; deps lists every key it reads (key included).
type crossRule struct {
	key   string
	deps  []string
	check func(Config) error
}

func crossKeyRules() []crossRule {
	return []crossRule{
		{
			key:  "DEFAULT_INTERVAL",
			deps: []string{"DEFAULT_INTERVAL", "MIN_INTERVAL", "MAX_INTERVAL"},
			check: func(c Config) error {
				if c.DefaultInterval < c.MinInterval || c.DefaultInterval > c.MaxInterval {
					return fmt.Errorf("value %s: must be between MIN_INTERVAL (%s) and MAX_INTERVAL (%s)",
						c.DefaultInterval, c.MinInterval, c.MaxInterval)
				}
				return nil
			},
		},
		{
			key:  "MAX_INTERVAL",
			deps: []string{"MAX_INTERVAL", "MIN_INTERVAL"},
			check: func(c Config) error {
				if c.MaxInterval < c.MinInterval {
					return fmt.Errorf("value %s: must be >= MIN_INTERVAL (%s)", c.MaxInterval, c.MinInterval)
				}
				return nil
			},
		},
		{
			key:  "DEFAULT_TIMEOUT",
			deps: []string{"DEFAULT_TIMEOUT", "MAX_TIMEOUT"},
			check: func(c Config) error {
				if c.DefaultTimeout > c.MaxTimeout {
					return fmt.Errorf("value %s: must be <= MAX_TIMEOUT (%s)", c.DefaultTimeout, c.MaxTimeout)
				}
				return nil
			},
		},
		{
			key:  "DEFAULT_TIMEOUT",
			deps: []string{"DEFAULT_TIMEOUT", "MIN_INTERVAL", "CHECK_RETRIES", "CHECK_RETRY_DELAY"},
			check: func(c Config) error {
				if err := checkBudget(c.DefaultTimeout, c.MinInterval, c.CheckRetries, c.CheckRetryDelay); err != nil {
					return fmt.Errorf("against MIN_INTERVAL: %w", err)
				}
				return nil
			},
		},
	}
}

// checkBudget is the timeout budget rule (SPEC §7.4.2, §8.1): the worst case of
// one check, timeout × (1 + retries) + retries × delay, must fit in interval.
func checkBudget(timeout, interval time.Duration, retries int, delay time.Duration) error {
	n := time.Duration(retries)
	if worst := timeout*(1+n) + n*delay; worst > interval {
		return fmt.Errorf("timeout budget exceeded: %s × (1 + %d retries) + %d × %s = %s > interval %s",
			timeout, retries, retries, delay, worst, interval)
	}
	return nil
}

// Per-key rules. Their errors describe the constraint without the value.

func required(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("is required")
	}
	return nil
}

func hostPort(s string) error {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("must be host:port: %w", err)
	}
	if port == "" {
		return errors.New("must be host:port: missing port")
	}
	return nil
}

func positive(d time.Duration) error {
	if d <= 0 {
		return errors.New("must be > 0")
	}
	return nil
}

func wholeSeconds(d time.Duration) error {
	if d%time.Second != 0 {
		return errors.New("must be a whole number of seconds")
	}
	return nil
}

func atLeast[T cmp.Ordered](lo T) rule[T] {
	return func(v T) error {
		if v < lo {
			return fmt.Errorf("must be >= %v", lo)
		}
		return nil
	}
}

func between[T cmp.Ordered](lo, hi T) rule[T] {
	return func(v T) error {
		if v < lo || v > hi {
			return fmt.Errorf("must be between %v and %v", lo, hi)
		}
		return nil
	}
}

// zeroOr accepts 0 ("off") and otherwise applies r.
func zeroOr[T cmp.Ordered](r rule[T]) rule[T] {
	return func(v T) error {
		var zero T
		if v == zero {
			return nil
		}
		if err := r(v); err != nil {
			return fmt.Errorf("must be 0 (off) or %w", err)
		}
		return nil
	}
}

func oneOf(allowed ...string) rule[string] {
	return func(s string) error {
		for _, a := range allowed {
			if s == a {
				return nil
			}
		}
		return fmt.Errorf("must be one of %s", strings.Join(allowed, ", "))
	}
}

// displayValue formats a non-secret value for an error message.
func displayValue(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprint(v)
}
