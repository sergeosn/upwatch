// Package config builds the upwatch configuration from built-in defaults, an
// optional YAML file and environment variables, in that order of precedence
// (SPEC §11, FR-31).
//
// Every setting is described once in the key registry (see registry); defaults,
// YAML decoding and environment lookup are all driven by it, so adding a setting
// means adding one field to Config and one entry to the registry.
package config

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// minAPITokenChars is the shortest accepted API_TOKEN (FR-29 AC2).
const minAPITokenChars = 32

// EnvPrefix is prepended to a key name to form its environment variable.
const EnvPrefix = "UPWATCH_"

// Config holds the resolved settings. Field comments name the SPEC §11 key.
type Config struct {
	HTTPAddr              string        // HTTP_ADDR
	HTTPReadHeaderTimeout time.Duration // HTTP_READ_HEADER_TIMEOUT
	HTTPReadTimeout       time.Duration // HTTP_READ_TIMEOUT
	HTTPWriteTimeout      time.Duration // HTTP_WRITE_TIMEOUT
	HTTPIdleTimeout       time.Duration // HTTP_IDLE_TIMEOUT

	APIToken string // API_TOKEN (secret); empty = no API authentication

	DatabaseURL      string        // DATABASE_URL (secret)
	DBMaxConns       int           // DB_MAX_CONNS
	DBConnectTimeout time.Duration // DB_CONNECT_TIMEOUT
	MigrateOnStart   bool          // MIGRATE_ON_START

	LogLevel  string // LOG_LEVEL
	LogFormat string // LOG_FORMAT

	SchedulerTick time.Duration // SCHEDULER_TICK
	WorkerCount   int           // WORKER_COUNT

	MaxSites int // MAX_SITES

	DefaultInterval time.Duration // DEFAULT_INTERVAL
	MinInterval     time.Duration // MIN_INTERVAL
	MaxInterval     time.Duration // MAX_INTERVAL
	DefaultTimeout  time.Duration // DEFAULT_TIMEOUT
	MaxTimeout      time.Duration // MAX_TIMEOUT

	CheckRetries      int           // CHECK_RETRIES
	CheckRetryDelay   time.Duration // CHECK_RETRY_DELAY
	CheckMaxRedirects int           // CHECK_MAX_REDIRECTS
	CheckMaxBodyBytes int           // CHECK_MAX_BODY_BYTES

	FailureThreshold  int // FAILURE_THRESHOLD
	RecoveryThreshold int // RECOVERY_THRESHOLD

	FlapThreshold int           // FLAP_THRESHOLD; 0 disables flap detection
	FlapWindow    time.Duration // FLAP_WINDOW

	SSRFAllowPrivate bool // SSRF_ALLOW_PRIVATE (dev/tests only)

	TelegramBotToken string        // TELEGRAM_BOT_TOKEN (secret); empty with TELEGRAM_CHAT_ID = log notifier
	TelegramChatID   string        // TELEGRAM_CHAT_ID
	TelegramAPIURL   string        // TELEGRAM_API_URL
	TelegramTimeout  time.Duration // TELEGRAM_TIMEOUT

	NotifyPollInterval time.Duration // NOTIFY_POLL_INTERVAL
	NotifyBackoffBase  time.Duration // NOTIFY_BACKOFF_BASE
	NotifyBackoffMax   time.Duration // NOTIFY_BACKOFF_MAX
	NotifyMaxAttempts  int           // NOTIFY_MAX_ATTEMPTS
	NotifyMaxAge       time.Duration // NOTIFY_MAX_AGE

	Retention         time.Duration // RETENTION; 0 disables the retention job
	RetentionInterval time.Duration // RETENTION_INTERVAL
	RetentionBatch    int           // RETENTION_BATCH

	ShutdownTimeout time.Duration // SHUTDOWN_TIMEOUT
}

// TelegramEnabled reports whether notifications go to Telegram: both
// TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID are set. Otherwise the log notifier
// is used (FR-23); Validate rejects exactly one of the two being set.
func (c Config) TelegramEnabled() bool {
	return c.TelegramBotToken != "" && c.TelegramChatID != ""
}

// Defaults returns the built-in default configuration (SPEC §11).
func Defaults() Config {
	var c Config
	for _, k := range registry() {
		k.setDefault(&c)
	}
	return c
}

// kind is the value type of a key.
type kind string

const (
	kindString   kind = "string"
	kindInt      kind = "int"
	kindBool     kind = "bool"
	kindDuration kind = "duration"
)

// key describes one setting. It is built only through newKey, which binds the
// default, the parser, the validation rules and the Config field with one type
// parameter.
type key struct {
	name   string // SPEC §11 name, e.g. WORKER_COUNT
	kind   kind
	secret bool // value must never be printed

	// redact returns a printable form of a secret value. Nil means the whole
	// value is masked. Used only when secret is set.
	redact func(string) string

	setDefault func(*Config)
	set        func(*Config, string) error
	value      func(*Config) any   // current value, for Summary and error messages
	check      func(*Config) error // per-key rules (SPEC §11 Constraints); nil = none
}

// envName is the environment variable that sets k.
func (k key) envName() string { return EnvPrefix + k.name }

// yamlName is the YAML key that sets k.
func (k key) yamlName() string { return strings.ToLower(k.name) }

// rule checks one value of type T. Its error describes the constraint and does
// not echo the value (the caller adds it for non-secret keys).
type rule[T any] func(T) error

func newKey[T any](name string, kd kind, def T, field func(*Config) *T, parse func(string) (T, error), rules []rule[T]) key {
	k := key{
		name:       name,
		kind:       kd,
		setDefault: func(c *Config) { *field(c) = def },
		set: func(c *Config, s string) error {
			v, err := parse(s)
			if err != nil {
				return err
			}
			*field(c) = v
			return nil
		},
		value: func(c *Config) any { return *field(c) },
	}
	if len(rules) > 0 {
		k.check = func(c *Config) error {
			v := *field(c)
			for _, r := range rules {
				if err := r(v); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return k
}

func stringKey(name, def string, field func(*Config) *string, rules ...rule[string]) key {
	return newKey(name, kindString, def, field, func(s string) (string, error) { return s, nil }, rules)
}

func intKey(name string, def int, field func(*Config) *int, rules ...rule[int]) key {
	return newKey(name, kindInt, def, field, func(s string) (int, error) {
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return 0, errors.New("not an integer")
		}
		return v, nil
	}, rules)
}

func boolKey(name string, def bool, field func(*Config) *bool, rules ...rule[bool]) key {
	return newKey(name, kindBool, def, field, func(s string) (bool, error) {
		v, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return false, errors.New("not a boolean (want true or false)")
		}
		return v, nil
	}, rules)
}

func durationKey(name string, def time.Duration, field func(*Config) *time.Duration, rules ...rule[time.Duration]) key {
	return newKey(name, kindDuration, def, field, func(s string) (time.Duration, error) {
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return 0, errors.New("not a duration (e.g. 1s, 5m, 720h)")
		}
		return v, nil
	}, rules)
}

// secretKey marks k as secret. redact, if not nil, returns a printable form of
// the value with the secret parts removed; nil masks the whole value.
func secretKey(k key, redact func(string) string) key {
	k.secret = true
	k.redact = redact
	return k
}

// registry returns every known setting. It is a function rather than a package
// variable so the package holds no global state.
func registry() []key {
	return []key{
		stringKey("HTTP_ADDR", ":8080", func(c *Config) *string { return &c.HTTPAddr }, hostPort),
		durationKey("HTTP_READ_HEADER_TIMEOUT", 5*time.Second, func(c *Config) *time.Duration { return &c.HTTPReadHeaderTimeout }, positive),
		durationKey("HTTP_READ_TIMEOUT", 10*time.Second, func(c *Config) *time.Duration { return &c.HTTPReadTimeout }, positive),
		durationKey("HTTP_WRITE_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.HTTPWriteTimeout }, positive),
		durationKey("HTTP_IDLE_TIMEOUT", 60*time.Second, func(c *Config) *time.Duration { return &c.HTTPIdleTimeout }, positive),

		// Bearer token of /api/v1 (FR-29); empty turns authentication off.
		secretKey(stringKey("API_TOKEN", "", func(c *Config) *string { return &c.APIToken }, emptyOr(minChars(minAPITokenChars))), nil),

		secretKey(stringKey("DATABASE_URL", "", func(c *Config) *string { return &c.DatabaseURL }, required), redactDSN),
		intKey("DB_MAX_CONNS", 10, func(c *Config) *int { return &c.DBMaxConns }, between(2, 100)),
		durationKey("DB_CONNECT_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.DBConnectTimeout }, positive),
		boolKey("MIGRATE_ON_START", true, func(c *Config) *bool { return &c.MigrateOnStart }),

		stringKey("LOG_LEVEL", "info", func(c *Config) *string { return &c.LogLevel }, oneOf("debug", "info", "warn", "error")),
		stringKey("LOG_FORMAT", "json", func(c *Config) *string { return &c.LogFormat }, oneOf("json", "text")),

		durationKey("SCHEDULER_TICK", time.Second, func(c *Config) *time.Duration { return &c.SchedulerTick }, between(100*time.Millisecond, 10*time.Second)),
		intKey("WORKER_COUNT", 50, func(c *Config) *int { return &c.WorkerCount }, between(1, 500)),
		intKey("MAX_SITES", 1000, func(c *Config) *int { return &c.MaxSites }, between(1, 100000)),

		// Interval and timeout ranges that involve another key are cross-key
		// rules (see crossKeyRules); only single-key constraints live here.
		durationKey("DEFAULT_INTERVAL", 60*time.Second, func(c *Config) *time.Duration { return &c.DefaultInterval }, wholeSeconds),
		durationKey("MIN_INTERVAL", 30*time.Second, func(c *Config) *time.Duration { return &c.MinInterval }, wholeSeconds, atLeast(time.Second)),
		durationKey("MAX_INTERVAL", time.Hour, func(c *Config) *time.Duration { return &c.MaxInterval }, wholeSeconds),
		// ≥ 1s: a site timeout is 1s–MAX_TIMEOUT (SPEC §8.1).
		durationKey("DEFAULT_TIMEOUT", 10*time.Second, func(c *Config) *time.Duration { return &c.DefaultTimeout }, wholeSeconds, atLeast(time.Second)),
		durationKey("MAX_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.MaxTimeout }, wholeSeconds, between(time.Second, 60*time.Second)),

		intKey("CHECK_RETRIES", 1, func(c *Config) *int { return &c.CheckRetries }, between(0, 3)),
		durationKey("CHECK_RETRY_DELAY", 2*time.Second, func(c *Config) *time.Duration { return &c.CheckRetryDelay }, between(time.Duration(0), 10*time.Second)),
		intKey("CHECK_MAX_REDIRECTS", 5, func(c *Config) *int { return &c.CheckMaxRedirects }, between(0, 10)),
		intKey("CHECK_MAX_BODY_BYTES", 1048576, func(c *Config) *int { return &c.CheckMaxBodyBytes }, between(0, 10485760)),

		intKey("FAILURE_THRESHOLD", 3, func(c *Config) *int { return &c.FailureThreshold }, between(1, 10)),
		intKey("RECOVERY_THRESHOLD", 2, func(c *Config) *int { return &c.RecoveryThreshold }, between(1, 10)),

		// Flap detection (SPEC §8.6): 0 turns it off (FR-18 AC4).
		intKey("FLAP_THRESHOLD", 4, func(c *Config) *int { return &c.FlapThreshold }, zeroOr(between(2, 20))),
		durationKey("FLAP_WINDOW", 30*time.Minute, func(c *Config) *time.Duration { return &c.FlapWindow }, between(time.Minute, 24*time.Hour)),

		// Disables the SSRF guard (FR-3, FR-14); any bool is valid.
		boolKey("SSRF_ALLOW_PRIVATE", false, func(c *Config) *bool { return &c.SSRFAllowPrivate }),

		// Notifications (SPEC §9). Token and chat are set together or not at
		// all (see crossKeyRules); both empty selects the log notifier (FR-23).
		secretKey(stringKey("TELEGRAM_BOT_TOKEN", "", func(c *Config) *string { return &c.TelegramBotToken }), nil),
		stringKey("TELEGRAM_CHAT_ID", "", func(c *Config) *string { return &c.TelegramChatID }, emptyOr(chatID)),
		stringKey("TELEGRAM_API_URL", "https://api.telegram.org", func(c *Config) *string { return &c.TelegramAPIURL }, httpURL),
		durationKey("TELEGRAM_TIMEOUT", 10*time.Second, func(c *Config) *time.Duration { return &c.TelegramTimeout }, between(time.Second, time.Minute)),
		durationKey("NOTIFY_POLL_INTERVAL", time.Second, func(c *Config) *time.Duration { return &c.NotifyPollInterval }, between(100*time.Millisecond, time.Minute)),
		durationKey("NOTIFY_BACKOFF_BASE", 5*time.Second, func(c *Config) *time.Duration { return &c.NotifyBackoffBase }, between(100*time.Millisecond, time.Minute)),
		// ">= NOTIFY_BACKOFF_BASE" is a cross-key rule.
		durationKey("NOTIFY_BACKOFF_MAX", 5*time.Minute, func(c *Config) *time.Duration { return &c.NotifyBackoffMax }),
		intKey("NOTIFY_MAX_ATTEMPTS", 20, func(c *Config) *int { return &c.NotifyMaxAttempts }, between(1, 100)),
		durationKey("NOTIFY_MAX_AGE", 24*time.Hour, func(c *Config) *time.Duration { return &c.NotifyMaxAge }, between(time.Minute, 168*time.Hour)),

		// Data retention (FR-30): 0 turns the job off (AC2).
		durationKey("RETENTION", 720*time.Hour, func(c *Config) *time.Duration { return &c.Retention }, zeroOr(atLeast(time.Hour))),
		durationKey("RETENTION_INTERVAL", time.Hour, func(c *Config) *time.Duration { return &c.RetentionInterval }, between(time.Minute, 24*time.Hour)),
		intKey("RETENTION_BATCH", 10000, func(c *Config) *int { return &c.RetentionBatch }, between(100, 100000)),

		durationKey("SHUTDOWN_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.ShutdownTimeout }, between(time.Second, 5*time.Minute)),
	}
}

// Issue is one configuration problem, attributed to a key.
type Issue struct {
	// Key is the setting the problem belongs to: the SPEC §11 name, or the key
	// as written in the YAML file when it is not a known setting.
	Key string
	Err error
}

// Error reports one or more configuration problems. Every error returned by
// Load is an *Error, so the CLI can map it to exit code 2.
type Error struct {
	Issues []Issue // sorted by Key
}

func newError(issues []Issue) *Error {
	sort.SliceStable(issues, func(i, j int) bool { return issues[i].Key < issues[j].Key })
	return &Error{Issues: issues}
}

// Error lists every issue on one line.
func (e *Error) Error() string {
	parts := make([]string, len(e.Issues))
	for i, is := range e.Issues {
		parts[i] = fmt.Sprintf("%s: %v", is.Key, is.Err)
	}
	return "invalid configuration: " + strings.Join(parts, "; ")
}

// Unwrap returns the underlying errors so errors.Is and errors.As see them.
func (e *Error) Unwrap() []error {
	errs := make([]error, len(e.Issues))
	for i, is := range e.Issues {
		errs[i] = is.Err
	}
	return errs
}
