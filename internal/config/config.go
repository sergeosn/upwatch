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

// EnvPrefix is prepended to a key name to form its environment variable.
const EnvPrefix = "UPWATCH_"

// Config holds the resolved settings. Field comments name the SPEC §11 key.
type Config struct {
	HTTPAddr              string        // HTTP_ADDR
	HTTPReadHeaderTimeout time.Duration // HTTP_READ_HEADER_TIMEOUT
	HTTPReadTimeout       time.Duration // HTTP_READ_TIMEOUT
	HTTPWriteTimeout      time.Duration // HTTP_WRITE_TIMEOUT
	HTTPIdleTimeout       time.Duration // HTTP_IDLE_TIMEOUT

	DatabaseURL      string        // DATABASE_URL (secret)
	DBMaxConns       int           // DB_MAX_CONNS
	DBConnectTimeout time.Duration // DB_CONNECT_TIMEOUT
	MigrateOnStart   bool          // MIGRATE_ON_START

	LogLevel  string // LOG_LEVEL
	LogFormat string // LOG_FORMAT

	SchedulerTick time.Duration // SCHEDULER_TICK
	WorkerCount   int           // WORKER_COUNT

	DefaultInterval time.Duration // DEFAULT_INTERVAL
	MinInterval     time.Duration // MIN_INTERVAL
	MaxInterval     time.Duration // MAX_INTERVAL
	DefaultTimeout  time.Duration // DEFAULT_TIMEOUT
	MaxTimeout      time.Duration // MAX_TIMEOUT

	CheckMaxRedirects int // CHECK_MAX_REDIRECTS
	CheckMaxBodyBytes int // CHECK_MAX_BODY_BYTES

	FailureThreshold  int // FAILURE_THRESHOLD
	RecoveryThreshold int // RECOVERY_THRESHOLD

	ShutdownTimeout time.Duration // SHUTDOWN_TIMEOUT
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
// default, the parser and the Config field with one type parameter.
type key struct {
	name   string // SPEC §11 name, e.g. WORKER_COUNT
	kind   kind
	secret bool // value must never be printed

	setDefault func(*Config)
	set        func(*Config, string) error
}

// envName is the environment variable that sets k.
func (k key) envName() string { return EnvPrefix + k.name }

// yamlName is the YAML key that sets k.
func (k key) yamlName() string { return strings.ToLower(k.name) }

func newKey[T any](name string, kd kind, def T, field func(*Config) *T, parse func(string) (T, error)) key {
	return key{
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
	}
}

func stringKey(name, def string, field func(*Config) *string) key {
	return newKey(name, kindString, def, field, func(s string) (string, error) { return s, nil })
}

func intKey(name string, def int, field func(*Config) *int) key {
	return newKey(name, kindInt, def, field, func(s string) (int, error) {
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return 0, errors.New("not an integer")
		}
		return v, nil
	})
}

func boolKey(name string, def bool, field func(*Config) *bool) key {
	return newKey(name, kindBool, def, field, func(s string) (bool, error) {
		v, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return false, errors.New("not a boolean (want true or false)")
		}
		return v, nil
	})
}

func durationKey(name string, def time.Duration, field func(*Config) *time.Duration) key {
	return newKey(name, kindDuration, def, field, func(s string) (time.Duration, error) {
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return 0, errors.New("not a duration (e.g. 1s, 5m, 720h)")
		}
		return v, nil
	})
}

func secretKey(k key) key {
	k.secret = true
	return k
}

// registry returns every known setting. It is a function rather than a package
// variable so the package holds no global state.
func registry() []key {
	return []key{
		stringKey("HTTP_ADDR", ":8080", func(c *Config) *string { return &c.HTTPAddr }),
		durationKey("HTTP_READ_HEADER_TIMEOUT", 5*time.Second, func(c *Config) *time.Duration { return &c.HTTPReadHeaderTimeout }),
		durationKey("HTTP_READ_TIMEOUT", 10*time.Second, func(c *Config) *time.Duration { return &c.HTTPReadTimeout }),
		durationKey("HTTP_WRITE_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.HTTPWriteTimeout }),
		durationKey("HTTP_IDLE_TIMEOUT", 60*time.Second, func(c *Config) *time.Duration { return &c.HTTPIdleTimeout }),

		secretKey(stringKey("DATABASE_URL", "", func(c *Config) *string { return &c.DatabaseURL })),
		intKey("DB_MAX_CONNS", 10, func(c *Config) *int { return &c.DBMaxConns }),
		durationKey("DB_CONNECT_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.DBConnectTimeout }),
		boolKey("MIGRATE_ON_START", true, func(c *Config) *bool { return &c.MigrateOnStart }),

		stringKey("LOG_LEVEL", "info", func(c *Config) *string { return &c.LogLevel }),
		stringKey("LOG_FORMAT", "json", func(c *Config) *string { return &c.LogFormat }),

		durationKey("SCHEDULER_TICK", time.Second, func(c *Config) *time.Duration { return &c.SchedulerTick }),
		intKey("WORKER_COUNT", 50, func(c *Config) *int { return &c.WorkerCount }),

		durationKey("DEFAULT_INTERVAL", 60*time.Second, func(c *Config) *time.Duration { return &c.DefaultInterval }),
		durationKey("MIN_INTERVAL", 30*time.Second, func(c *Config) *time.Duration { return &c.MinInterval }),
		durationKey("MAX_INTERVAL", time.Hour, func(c *Config) *time.Duration { return &c.MaxInterval }),
		durationKey("DEFAULT_TIMEOUT", 10*time.Second, func(c *Config) *time.Duration { return &c.DefaultTimeout }),
		durationKey("MAX_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.MaxTimeout }),

		intKey("CHECK_MAX_REDIRECTS", 5, func(c *Config) *int { return &c.CheckMaxRedirects }),
		intKey("CHECK_MAX_BODY_BYTES", 1048576, func(c *Config) *int { return &c.CheckMaxBodyBytes }),

		intKey("FAILURE_THRESHOLD", 3, func(c *Config) *int { return &c.FailureThreshold }),
		intKey("RECOVERY_THRESHOLD", 2, func(c *Config) *int { return &c.RecoveryThreshold }),

		durationKey("SHUTDOWN_TIMEOUT", 30*time.Second, func(c *Config) *time.Duration { return &c.ShutdownTimeout }),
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
