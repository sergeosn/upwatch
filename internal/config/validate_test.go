package config

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// validConfig is the defaults plus the one required key.
func validConfig() Config {
	c := Defaults()
	c.DatabaseURL = testDSN
	return c
}

// issueKeys returns the keys of the issues in err; nil when err is nil.
func issueKeys(t *testing.T, err error) []string {
	t.Helper()
	if err == nil {
		return nil
	}
	var keys []string
	for _, is := range configIssues(t, err) {
		keys = append(keys, is.Key)
	}
	return keys
}

func TestValidateValidConfig(t *testing.T) {
	t.Parallel()

	if err := Validate(validConfig()); err != nil {
		t.Fatalf("Validate(defaults + DATABASE_URL) = %v, want nil", err)
	}
}

// TestValidateRules has one valid and one invalid edge per rule of SPEC §11
// (Stage 1 keys). want lists the keys expected in the error, nil = valid.
func TestValidateRules(t *testing.T) {
	t.Parallel()

	type tc struct {
		name string
		set  func(*Config)
		want []string
	}
	tests := []tc{
		// HTTP_ADDR: host:port.
		{"HTTP_ADDR port only", func(c *Config) { c.HTTPAddr = ":0" }, nil},
		{"HTTP_ADDR host and port", func(c *Config) { c.HTTPAddr = "127.0.0.1:8080" }, nil},
		{"HTTP_ADDR ipv6", func(c *Config) { c.HTTPAddr = "[::1]:8080" }, nil},
		{"HTTP_ADDR no colon", func(c *Config) { c.HTTPAddr = "8080" }, []string{"HTTP_ADDR"}},
		{"HTTP_ADDR empty port", func(c *Config) { c.HTTPAddr = "localhost:" }, []string{"HTTP_ADDR"}},
		{"HTTP_ADDR empty", func(c *Config) { c.HTTPAddr = "" }, []string{"HTTP_ADDR"}},

		// API_TOKEN: empty or at least 32 characters (FR-29 AC2).
		{"API_TOKEN empty", func(c *Config) { c.APIToken = "" }, nil},
		{"API_TOKEN 32 chars", func(c *Config) { c.APIToken = strings.Repeat("a", 32) }, nil},
		{"API_TOKEN 64 chars", func(c *Config) { c.APIToken = strings.Repeat("f", 64) }, nil},
		{"API_TOKEN 31 chars", func(c *Config) { c.APIToken = strings.Repeat("a", 31) }, []string{"API_TOKEN"}},
		{"API_TOKEN 1 char", func(c *Config) { c.APIToken = "a" }, []string{"API_TOKEN"}},
		{"API_TOKEN 32 runes", func(c *Config) { c.APIToken = strings.Repeat("é", 32) }, nil},

		// DATABASE_URL: required.
		{"DATABASE_URL set", func(c *Config) { c.DatabaseURL = "host=h" }, nil},
		{"DATABASE_URL empty", func(c *Config) { c.DatabaseURL = "" }, []string{"DATABASE_URL"}},
		{"DATABASE_URL blank", func(c *Config) { c.DatabaseURL = " \t" }, []string{"DATABASE_URL"}},

		// DB_MAX_CONNS: 2–100.
		{"DB_MAX_CONNS min", func(c *Config) { c.DBMaxConns = 2 }, nil},
		{"DB_MAX_CONNS max", func(c *Config) { c.DBMaxConns = 100 }, nil},
		{"DB_MAX_CONNS below", func(c *Config) { c.DBMaxConns = 1 }, []string{"DB_MAX_CONNS"}},
		{"DB_MAX_CONNS above", func(c *Config) { c.DBMaxConns = 101 }, []string{"DB_MAX_CONNS"}},

		// LOG_LEVEL / LOG_FORMAT enums.
		{"LOG_LEVEL debug", func(c *Config) { c.LogLevel = "debug" }, nil},
		{"LOG_LEVEL info", func(c *Config) { c.LogLevel = "info" }, nil},
		{"LOG_LEVEL warn", func(c *Config) { c.LogLevel = "warn" }, nil},
		{"LOG_LEVEL error", func(c *Config) { c.LogLevel = "error" }, nil},
		{"LOG_LEVEL unknown", func(c *Config) { c.LogLevel = "trace" }, []string{"LOG_LEVEL"}},
		{"LOG_LEVEL upper case", func(c *Config) { c.LogLevel = "INFO" }, []string{"LOG_LEVEL"}},
		{"LOG_FORMAT json", func(c *Config) { c.LogFormat = "json" }, nil},
		{"LOG_FORMAT text", func(c *Config) { c.LogFormat = "text" }, nil},
		{"LOG_FORMAT unknown", func(c *Config) { c.LogFormat = "xml" }, []string{"LOG_FORMAT"}},

		// SCHEDULER_TICK: 100ms–10s.
		{"SCHEDULER_TICK min", func(c *Config) { c.SchedulerTick = 100 * time.Millisecond }, nil},
		{"SCHEDULER_TICK max", func(c *Config) { c.SchedulerTick = 10 * time.Second }, nil},
		{"SCHEDULER_TICK below", func(c *Config) { c.SchedulerTick = 99 * time.Millisecond }, []string{"SCHEDULER_TICK"}},
		{"SCHEDULER_TICK above", func(c *Config) { c.SchedulerTick = 10*time.Second + time.Millisecond }, []string{"SCHEDULER_TICK"}},

		// WORKER_COUNT: 1–500.
		{"WORKER_COUNT min", func(c *Config) { c.WorkerCount = 1 }, nil},
		{"WORKER_COUNT max", func(c *Config) { c.WorkerCount = 500 }, nil},
		{"WORKER_COUNT below", func(c *Config) { c.WorkerCount = 0 }, []string{"WORKER_COUNT"}},
		{"WORKER_COUNT above", func(c *Config) { c.WorkerCount = 501 }, []string{"WORKER_COUNT"}},
		// MAX_SITES: 1–100000.
		{"MAX_SITES min", func(c *Config) { c.MaxSites = 1 }, nil},
		{"MAX_SITES max", func(c *Config) { c.MaxSites = 100000 }, nil},
		{"MAX_SITES below", func(c *Config) { c.MaxSites = 0 }, []string{"MAX_SITES"}},
		{"MAX_SITES above", func(c *Config) { c.MaxSites = 100001 }, []string{"MAX_SITES"}},

		// MIN_INTERVAL: whole seconds, >= 1s.
		{"MIN_INTERVAL 1s", func(c *Config) { c.MinInterval, c.DefaultTimeout, c.CheckRetries = time.Second, time.Second, 0 }, nil},
		{"MIN_INTERVAL below 1s", func(c *Config) { c.MinInterval = 0 }, []string{"MIN_INTERVAL"}},
		{"MIN_INTERVAL fraction", func(c *Config) { c.MinInterval, c.DefaultTimeout = 1500*time.Millisecond, time.Second }, []string{"MIN_INTERVAL"}},

		// DEFAULT_INTERVAL: whole seconds, MIN_INTERVAL <= v <= MAX_INTERVAL.
		{"DEFAULT_INTERVAL = MIN_INTERVAL", func(c *Config) { c.DefaultInterval = c.MinInterval }, nil},
		{"DEFAULT_INTERVAL = MAX_INTERVAL", func(c *Config) { c.DefaultInterval = c.MaxInterval }, nil},
		{"DEFAULT_INTERVAL below MIN", func(c *Config) { c.DefaultInterval = c.MinInterval - time.Second }, []string{"DEFAULT_INTERVAL"}},
		{"DEFAULT_INTERVAL above MAX", func(c *Config) { c.DefaultInterval = c.MaxInterval + time.Second }, []string{"DEFAULT_INTERVAL"}},
		{"DEFAULT_INTERVAL fraction", func(c *Config) { c.DefaultInterval = 60500 * time.Millisecond }, []string{"DEFAULT_INTERVAL"}},

		// MAX_INTERVAL: whole seconds, >= MIN_INTERVAL.
		{"MAX_INTERVAL = MIN_INTERVAL", func(c *Config) { c.MaxInterval, c.DefaultInterval = c.MinInterval, c.MinInterval }, nil},
		{"MAX_INTERVAL below MIN", func(c *Config) { c.MaxInterval = c.MinInterval - time.Second }, []string{"DEFAULT_INTERVAL", "MAX_INTERVAL"}},
		{"MAX_INTERVAL fraction", func(c *Config) { c.MaxInterval = time.Hour + time.Millisecond }, []string{"MAX_INTERVAL"}},

		// DEFAULT_TIMEOUT: whole seconds, >= 1s, <= MAX_TIMEOUT, budget against MIN_INTERVAL.
		{"DEFAULT_TIMEOUT 1s", func(c *Config) { c.DefaultTimeout = time.Second }, nil},
		{"DEFAULT_TIMEOUT below 1s", func(c *Config) { c.DefaultTimeout = 0 }, []string{"DEFAULT_TIMEOUT"}},
		{"DEFAULT_TIMEOUT fraction", func(c *Config) { c.DefaultTimeout = 1500 * time.Millisecond }, []string{"DEFAULT_TIMEOUT"}},
		{"DEFAULT_TIMEOUT = MAX_TIMEOUT", func(c *Config) { c.DefaultTimeout, c.MaxTimeout, c.CheckRetries = 20*time.Second, 20*time.Second, 0 }, nil},
		{"DEFAULT_TIMEOUT above MAX_TIMEOUT", func(c *Config) { c.DefaultTimeout, c.MaxTimeout, c.CheckRetries = 21*time.Second, 20*time.Second, 0 }, []string{"DEFAULT_TIMEOUT"}},
		{"budget: timeout = MIN_INTERVAL", func(c *Config) {
			c.DefaultTimeout, c.MinInterval, c.CheckRetries = 30*time.Second, 30*time.Second, 0
		}, nil},
		{"budget: timeout > MIN_INTERVAL", func(c *Config) {
			c.DefaultTimeout, c.MinInterval, c.CheckRetries = 30*time.Second, 29*time.Second, 0
		}, []string{"DEFAULT_TIMEOUT"}},
		// Budget with retries: 10 × (1 + 1) + 1 × 2 = 22s.
		{"budget with retries fits", func(c *Config) {
			c.DefaultTimeout, c.MinInterval, c.DefaultInterval = 10*time.Second, 22*time.Second, 22*time.Second
			c.CheckRetries, c.CheckRetryDelay = 1, 2*time.Second
		}, nil},
		{"budget with retries exceeded", func(c *Config) {
			c.DefaultTimeout, c.MinInterval, c.DefaultInterval = 10*time.Second, 20*time.Second, 20*time.Second
			c.CheckRetries, c.CheckRetryDelay = 1, 2*time.Second
		}, []string{"DEFAULT_TIMEOUT"}},
		{"budget exceeded by retry delay alone", func(c *Config) {
			c.DefaultTimeout, c.MinInterval = 10*time.Second, 30*time.Second
			c.CheckRetries, c.CheckRetryDelay = 2, 1*time.Second
		}, []string{"DEFAULT_TIMEOUT"}},
		{"budget skipped when CHECK_RETRIES is invalid", func(c *Config) {
			c.DefaultTimeout, c.MinInterval, c.CheckRetries = 10*time.Second, 20*time.Second, 4
		}, []string{"CHECK_RETRIES"}},

		// CHECK_RETRIES: 0–3. CHECK_RETRY_DELAY: 0–10s.
		{"CHECK_RETRIES min", func(c *Config) { c.CheckRetries = 0 }, nil},
		{"CHECK_RETRIES max", func(c *Config) { c.CheckRetries, c.DefaultTimeout = 3, 5*time.Second }, nil},
		{"CHECK_RETRIES below", func(c *Config) { c.CheckRetries = -1 }, []string{"CHECK_RETRIES"}},
		{"CHECK_RETRIES above", func(c *Config) { c.CheckRetries = 4 }, []string{"CHECK_RETRIES"}},
		{"CHECK_RETRY_DELAY min", func(c *Config) { c.CheckRetryDelay = 0 }, nil},
		{"CHECK_RETRY_DELAY max", func(c *Config) { c.CheckRetryDelay = 10 * time.Second }, nil},
		{"CHECK_RETRY_DELAY below", func(c *Config) { c.CheckRetryDelay = -time.Millisecond }, []string{"CHECK_RETRY_DELAY"}},
		{"CHECK_RETRY_DELAY above", func(c *Config) { c.CheckRetryDelay = 10*time.Second + time.Millisecond }, []string{"CHECK_RETRY_DELAY"}},

		// MAX_TIMEOUT: whole seconds, 1s–60s.
		{"MAX_TIMEOUT min", func(c *Config) { c.MaxTimeout, c.DefaultTimeout = time.Second, time.Second }, nil},
		{"MAX_TIMEOUT max", func(c *Config) { c.MaxTimeout = 60 * time.Second }, nil},
		{"MAX_TIMEOUT below", func(c *Config) { c.MaxTimeout = 0 }, []string{"MAX_TIMEOUT"}},
		{"MAX_TIMEOUT above", func(c *Config) { c.MaxTimeout = 61 * time.Second }, []string{"MAX_TIMEOUT"}},
		{"MAX_TIMEOUT fraction", func(c *Config) { c.MaxTimeout = 30500 * time.Millisecond }, []string{"MAX_TIMEOUT"}},

		// CHECK_MAX_REDIRECTS: 0–10. CHECK_MAX_BODY_BYTES: 0–10485760.
		{"CHECK_MAX_REDIRECTS min", func(c *Config) { c.CheckMaxRedirects = 0 }, nil},
		{"CHECK_MAX_REDIRECTS max", func(c *Config) { c.CheckMaxRedirects = 10 }, nil},
		{"CHECK_MAX_REDIRECTS below", func(c *Config) { c.CheckMaxRedirects = -1 }, []string{"CHECK_MAX_REDIRECTS"}},
		{"CHECK_MAX_REDIRECTS above", func(c *Config) { c.CheckMaxRedirects = 11 }, []string{"CHECK_MAX_REDIRECTS"}},
		{"CHECK_MAX_BODY_BYTES min", func(c *Config) { c.CheckMaxBodyBytes = 0 }, nil},
		{"CHECK_MAX_BODY_BYTES max", func(c *Config) { c.CheckMaxBodyBytes = 10485760 }, nil},
		{"CHECK_MAX_BODY_BYTES below", func(c *Config) { c.CheckMaxBodyBytes = -1 }, []string{"CHECK_MAX_BODY_BYTES"}},
		{"CHECK_MAX_BODY_BYTES above", func(c *Config) { c.CheckMaxBodyBytes = 10485761 }, []string{"CHECK_MAX_BODY_BYTES"}},

		// FAILURE_THRESHOLD / RECOVERY_THRESHOLD: 1–10.
		{"FAILURE_THRESHOLD min", func(c *Config) { c.FailureThreshold = 1 }, nil},
		{"FAILURE_THRESHOLD max", func(c *Config) { c.FailureThreshold = 10 }, nil},
		{"FAILURE_THRESHOLD below", func(c *Config) { c.FailureThreshold = 0 }, []string{"FAILURE_THRESHOLD"}},
		{"FAILURE_THRESHOLD above", func(c *Config) { c.FailureThreshold = 11 }, []string{"FAILURE_THRESHOLD"}},
		{"RECOVERY_THRESHOLD min", func(c *Config) { c.RecoveryThreshold = 1 }, nil},
		{"RECOVERY_THRESHOLD max", func(c *Config) { c.RecoveryThreshold = 10 }, nil},
		{"RECOVERY_THRESHOLD below", func(c *Config) { c.RecoveryThreshold = 0 }, []string{"RECOVERY_THRESHOLD"}},
		{"RECOVERY_THRESHOLD above", func(c *Config) { c.RecoveryThreshold = 11 }, []string{"RECOVERY_THRESHOLD"}},

		// FLAP_THRESHOLD: 0 (off) or 2–20. FLAP_WINDOW: 1m–24h.
		{"FLAP_THRESHOLD off", func(c *Config) { c.FlapThreshold = 0 }, nil},
		{"FLAP_THRESHOLD min", func(c *Config) { c.FlapThreshold = 2 }, nil},
		{"FLAP_THRESHOLD max", func(c *Config) { c.FlapThreshold = 20 }, nil},
		{"FLAP_THRESHOLD one", func(c *Config) { c.FlapThreshold = 1 }, []string{"FLAP_THRESHOLD"}},
		{"FLAP_THRESHOLD negative", func(c *Config) { c.FlapThreshold = -1 }, []string{"FLAP_THRESHOLD"}},
		{"FLAP_THRESHOLD above", func(c *Config) { c.FlapThreshold = 21 }, []string{"FLAP_THRESHOLD"}},
		{"FLAP_WINDOW min", func(c *Config) { c.FlapWindow = time.Minute }, nil},
		{"FLAP_WINDOW max", func(c *Config) { c.FlapWindow = 24 * time.Hour }, nil},
		{"FLAP_WINDOW below", func(c *Config) { c.FlapWindow = time.Minute - time.Millisecond }, []string{"FLAP_WINDOW"}},
		{"FLAP_WINDOW above", func(c *Config) { c.FlapWindow = 24*time.Hour + time.Second }, []string{"FLAP_WINDOW"}},

		// TELEGRAM_BOT_TOKEN / TELEGRAM_CHAT_ID: both or neither (FR-23 AC2).
		{"Telegram both empty", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "", "" }, nil},
		{"Telegram both set", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "123:abc", "-100123" }, nil},
		{"Telegram token only", func(c *Config) { c.TelegramBotToken = "123:abc" }, []string{"TELEGRAM_CHAT_ID"}},
		{"Telegram chat only", func(c *Config) { c.TelegramChatID = "-100123" }, []string{"TELEGRAM_BOT_TOKEN"}},
		{"Telegram token with invalid chat", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "123:abc", "chat" }, []string{"TELEGRAM_CHAT_ID"}},

		// TELEGRAM_CHAT_ID: integer or @channelname.
		{"TELEGRAM_CHAT_ID positive", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "123456789" }, nil},
		{"TELEGRAM_CHAT_ID negative", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "-1001234567890" }, nil},
		{"TELEGRAM_CHAT_ID channel min", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@abcde" }, nil},
		{"TELEGRAM_CHAT_ID channel max", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@a"+strings.Repeat("b_9", 10)+"c" }, nil},
		{"TELEGRAM_CHAT_ID channel too short", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@abcd" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID channel too long", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@"+strings.Repeat("a", 33) }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID channel starts with digit", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@1abcde" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID channel bad char", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@abc-de" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID bare @", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "@" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID name without @", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "channel" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID decimal", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", "1.5" }, []string{"TELEGRAM_CHAT_ID"}},
		{"TELEGRAM_CHAT_ID spaces", func(c *Config) { c.TelegramBotToken, c.TelegramChatID = "t", " 123" }, []string{"TELEGRAM_CHAT_ID"}},

		// TELEGRAM_API_URL: absolute http(s) URL.
		{"TELEGRAM_API_URL https", func(c *Config) { c.TelegramAPIURL = "https://api.telegram.org" }, nil},
		{"TELEGRAM_API_URL http with port and path", func(c *Config) { c.TelegramAPIURL = "http://127.0.0.1:8081/tg/" }, nil},
		{"TELEGRAM_API_URL empty", func(c *Config) { c.TelegramAPIURL = "" }, []string{"TELEGRAM_API_URL"}},
		{"TELEGRAM_API_URL relative", func(c *Config) { c.TelegramAPIURL = "/api" }, []string{"TELEGRAM_API_URL"}},
		{"TELEGRAM_API_URL no host", func(c *Config) { c.TelegramAPIURL = "https://" }, []string{"TELEGRAM_API_URL"}},
		{"TELEGRAM_API_URL other scheme", func(c *Config) { c.TelegramAPIURL = "ftp://api.telegram.org" }, []string{"TELEGRAM_API_URL"}},
		{"TELEGRAM_API_URL unparsable", func(c *Config) { c.TelegramAPIURL = "http://[::1" }, []string{"TELEGRAM_API_URL"}},

		// TELEGRAM_TIMEOUT: 1s–60s.
		{"TELEGRAM_TIMEOUT min", func(c *Config) { c.TelegramTimeout = time.Second }, nil},
		{"TELEGRAM_TIMEOUT max", func(c *Config) { c.TelegramTimeout = time.Minute }, nil},
		{"TELEGRAM_TIMEOUT below", func(c *Config) { c.TelegramTimeout = time.Second - time.Millisecond }, []string{"TELEGRAM_TIMEOUT"}},
		{"TELEGRAM_TIMEOUT above", func(c *Config) { c.TelegramTimeout = time.Minute + time.Millisecond }, []string{"TELEGRAM_TIMEOUT"}},

		// NOTIFY_POLL_INTERVAL / NOTIFY_BACKOFF_BASE: 100ms–1m.
		{"NOTIFY_POLL_INTERVAL min", func(c *Config) { c.NotifyPollInterval = 100 * time.Millisecond }, nil},
		{"NOTIFY_POLL_INTERVAL max", func(c *Config) { c.NotifyPollInterval = time.Minute }, nil},
		{"NOTIFY_POLL_INTERVAL below", func(c *Config) { c.NotifyPollInterval = 99 * time.Millisecond }, []string{"NOTIFY_POLL_INTERVAL"}},
		{"NOTIFY_POLL_INTERVAL above", func(c *Config) { c.NotifyPollInterval = time.Minute + time.Millisecond }, []string{"NOTIFY_POLL_INTERVAL"}},
		{"NOTIFY_BACKOFF_BASE min", func(c *Config) { c.NotifyBackoffBase = 100 * time.Millisecond }, nil},
		{"NOTIFY_BACKOFF_BASE max", func(c *Config) { c.NotifyBackoffBase = time.Minute }, nil},
		{"NOTIFY_BACKOFF_BASE below", func(c *Config) { c.NotifyBackoffBase = 99 * time.Millisecond }, []string{"NOTIFY_BACKOFF_BASE"}},
		{"NOTIFY_BACKOFF_BASE above", func(c *Config) { c.NotifyBackoffBase = time.Minute + time.Millisecond }, []string{"NOTIFY_BACKOFF_BASE"}},

		// NOTIFY_BACKOFF_MAX: >= NOTIFY_BACKOFF_BASE.
		{"NOTIFY_BACKOFF_MAX = base", func(c *Config) { c.NotifyBackoffMax = c.NotifyBackoffBase }, nil},
		{"NOTIFY_BACKOFF_MAX below base", func(c *Config) { c.NotifyBackoffMax = c.NotifyBackoffBase - time.Millisecond }, []string{"NOTIFY_BACKOFF_MAX"}},
		{"NOTIFY_BACKOFF_MAX zero", func(c *Config) { c.NotifyBackoffMax = 0 }, []string{"NOTIFY_BACKOFF_MAX"}},
		{"NOTIFY_BACKOFF_MAX skipped when base is invalid", func(c *Config) {
			c.NotifyBackoffBase, c.NotifyBackoffMax = 2*time.Minute, time.Minute
		}, []string{"NOTIFY_BACKOFF_BASE"}},

		// NOTIFY_MAX_ATTEMPTS: 1–100. NOTIFY_MAX_AGE: 1m–168h.
		{"NOTIFY_MAX_ATTEMPTS min", func(c *Config) { c.NotifyMaxAttempts = 1 }, nil},
		{"NOTIFY_MAX_ATTEMPTS max", func(c *Config) { c.NotifyMaxAttempts = 100 }, nil},
		{"NOTIFY_MAX_ATTEMPTS below", func(c *Config) { c.NotifyMaxAttempts = 0 }, []string{"NOTIFY_MAX_ATTEMPTS"}},
		{"NOTIFY_MAX_ATTEMPTS above", func(c *Config) { c.NotifyMaxAttempts = 101 }, []string{"NOTIFY_MAX_ATTEMPTS"}},
		{"NOTIFY_MAX_AGE min", func(c *Config) { c.NotifyMaxAge = time.Minute }, nil},
		{"NOTIFY_MAX_AGE max", func(c *Config) { c.NotifyMaxAge = 168 * time.Hour }, nil},
		{"NOTIFY_MAX_AGE below", func(c *Config) { c.NotifyMaxAge = time.Minute - time.Millisecond }, []string{"NOTIFY_MAX_AGE"}},
		{"NOTIFY_MAX_AGE above", func(c *Config) { c.NotifyMaxAge = 168*time.Hour + time.Second }, []string{"NOTIFY_MAX_AGE"}},

		// RETENTION: 0 (off) or >= 1h. RETENTION_INTERVAL: 1m–24h. RETENTION_BATCH: 100–100000.
		{"RETENTION off", func(c *Config) { c.Retention = 0 }, nil},
		{"RETENTION min", func(c *Config) { c.Retention = time.Hour }, nil},
		{"RETENTION large", func(c *Config) { c.Retention = 8760 * time.Hour }, nil},
		{"RETENTION 30m", func(c *Config) { c.Retention = 30 * time.Minute }, []string{"RETENTION"}},
		{"RETENTION below", func(c *Config) { c.Retention = time.Hour - time.Millisecond }, []string{"RETENTION"}},
		{"RETENTION negative", func(c *Config) { c.Retention = -time.Hour }, []string{"RETENTION"}},
		{"RETENTION_INTERVAL min", func(c *Config) { c.RetentionInterval = time.Minute }, nil},
		{"RETENTION_INTERVAL max", func(c *Config) { c.RetentionInterval = 24 * time.Hour }, nil},
		{"RETENTION_INTERVAL below", func(c *Config) { c.RetentionInterval = time.Minute - time.Millisecond }, []string{"RETENTION_INTERVAL"}},
		{"RETENTION_INTERVAL above", func(c *Config) { c.RetentionInterval = 24*time.Hour + time.Second }, []string{"RETENTION_INTERVAL"}},
		{"RETENTION_BATCH min", func(c *Config) { c.RetentionBatch = 100 }, nil},
		{"RETENTION_BATCH max", func(c *Config) { c.RetentionBatch = 100000 }, nil},
		{"RETENTION_BATCH below", func(c *Config) { c.RetentionBatch = 99 }, []string{"RETENTION_BATCH"}},
		{"RETENTION_BATCH above", func(c *Config) { c.RetentionBatch = 100001 }, []string{"RETENTION_BATCH"}},

		// SHUTDOWN_TIMEOUT: 1s–5m.
		{"SHUTDOWN_TIMEOUT min", func(c *Config) { c.ShutdownTimeout = time.Second }, nil},
		{"SHUTDOWN_TIMEOUT max", func(c *Config) { c.ShutdownTimeout = 5 * time.Minute }, nil},
		{"SHUTDOWN_TIMEOUT below", func(c *Config) { c.ShutdownTimeout = time.Second - time.Millisecond }, []string{"SHUTDOWN_TIMEOUT"}},
		{"SHUTDOWN_TIMEOUT above", func(c *Config) { c.ShutdownTimeout = 5*time.Minute + time.Second }, []string{"SHUTDOWN_TIMEOUT"}},
	}

	// "> 0" durations.
	for name, field := range map[string]func(*Config) *time.Duration{
		"HTTP_READ_HEADER_TIMEOUT": func(c *Config) *time.Duration { return &c.HTTPReadHeaderTimeout },
		"HTTP_READ_TIMEOUT":        func(c *Config) *time.Duration { return &c.HTTPReadTimeout },
		"HTTP_WRITE_TIMEOUT":       func(c *Config) *time.Duration { return &c.HTTPWriteTimeout },
		"HTTP_IDLE_TIMEOUT":        func(c *Config) *time.Duration { return &c.HTTPIdleTimeout },
		"DB_CONNECT_TIMEOUT":       func(c *Config) *time.Duration { return &c.DBConnectTimeout },
	} {
		tests = append(tests,
			tc{name + " 1ns", func(c *Config) { *field(c) = time.Nanosecond }, nil},
			tc{name + " zero", func(c *Config) { *field(c) = 0 }, []string{name}},
			tc{name + " negative", func(c *Config) { *field(c) = -time.Second }, []string{name}},
		)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validConfig()
			tt.set(&c)
			err := Validate(c)
			if got := issueKeys(t, err); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("issue keys = %v, want %v (error: %v)", got, tt.want, err)
			}
		})
	}
}

// TestValidateReportsAllViolations is FR-31 AC3.
func TestValidateReportsAllViolations(t *testing.T) {
	t.Parallel()

	c := validConfig()
	c.WorkerCount = 0
	c.LogLevel = "verbose"
	c.DatabaseURL = ""

	err := Validate(c)
	want := []string{"DATABASE_URL", "LOG_LEVEL", "WORKER_COUNT"}
	if got := issueKeys(t, err); !reflect.DeepEqual(got, want) {
		t.Fatalf("issue keys = %v, want %v", got, want)
	}
	msg := err.Error()
	for _, k := range want {
		if !strings.Contains(msg, k) {
			t.Errorf("error %q does not mention %s", msg, k)
		}
	}
	for _, s := range []string{`"verbose"`, "must be one of debug, info, warn, error", "must be between 1 and 500"} {
		if !strings.Contains(msg, s) {
			t.Errorf("error %q does not contain %q", msg, s)
		}
	}
	if strings.Count(msg, ";") != 2 {
		t.Errorf("error %q is not one line with three issues", msg)
	}
}

func TestValidateDoesNotEchoSecret(t *testing.T) {
	t.Parallel()

	// Only "required" applies to DATABASE_URL today; make sure the message
	// path for secret keys never adds the value.
	keys := []key{secretKey(stringKey("SECRET", "", func(c *Config) *string { return &c.DatabaseURL }, oneOf("a")), nil)}
	c := validConfig()
	c.DatabaseURL = "s3cret"
	issues := validate(c, keys, nil)
	if len(issues) != 1 {
		t.Fatalf("issues = %+v, want 1", issues)
	}
	if strings.Contains(issues[0].Err.Error(), "s3cret") {
		t.Errorf("issue %v echoes the secret", issues[0].Err)
	}
}

func TestCheckBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		timeout, interval time.Duration
		retries           int
		delay             time.Duration
		ok                bool
	}{
		{10 * time.Second, 10 * time.Second, 0, 0, true},
		{10 * time.Second, 9 * time.Second, 0, 0, false},
		// SPEC §7.4.2: 10 × (1 + 1) + 1 × 2 = 22.
		{10 * time.Second, 22 * time.Second, 1, 2 * time.Second, true},
		{10 * time.Second, 21 * time.Second, 1, 2 * time.Second, false},
		{5 * time.Second, 26 * time.Second, 3, 2 * time.Second, true},
		{5 * time.Second, 25 * time.Second, 3, 2 * time.Second, false},
	}
	for _, tt := range tests {
		err := checkBudget(tt.timeout, tt.interval, tt.retries, tt.delay)
		if (err == nil) != tt.ok {
			t.Errorf("checkBudget(%s, %s, %d, %s) = %v, want ok=%v", tt.timeout, tt.interval, tt.retries, tt.delay, err, tt.ok)
		}
	}
}

func TestLoadValidates(t *testing.T) {
	t.Parallel()

	t.Run("out of range from env", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{"UPWATCH_WORKER_COUNT": "0"})})
		if got := issueKeys(t, err); !reflect.DeepEqual(got, []string{"WORKER_COUNT"}) {
			t.Fatalf("issue keys = %v, want [WORKER_COUNT]", got)
		}
		if cfg != (Config{}) {
			t.Errorf("Load returned a non-zero Config with an error: %+v", cfg)
		}
	})

	t.Run("missing DATABASE_URL", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{"UPWATCH_DATABASE_URL": ""})})
		if got := issueKeys(t, err); !reflect.DeepEqual(got, []string{"DATABASE_URL"}) {
			t.Fatalf("issue keys = %v, want [DATABASE_URL]", got)
		}
	})

	t.Run("parse and rule errors together, each key once", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{
			File: writeFile(t, "min_interval: soon\nlog_format: xml\n"),
			LookupEnv: envMap(map[string]string{
				"UPWATCH_DB_MAX_CONNS": "1",
			}),
		})
		want := []string{"DB_MAX_CONNS", "LOG_FORMAT", "MIN_INTERVAL"}
		if got := issueKeys(t, err); !reflect.DeepEqual(got, want) {
			t.Fatalf("issue keys = %v, want %v (error: %v)", got, want, err)
		}
	})
}

func TestSummaryListsEveryKey(t *testing.T) {
	t.Parallel()

	attrs := validConfig().Summary()
	keys := registry()
	if len(attrs) != len(keys) {
		t.Fatalf("Summary has %d attrs, registry has %d keys", len(attrs), len(keys))
	}
	got := map[string]slog.Value{}
	for _, a := range attrs {
		got[a.Key] = a.Value
	}
	for _, k := range keys {
		if _, ok := got[k.yamlName()]; !ok {
			t.Errorf("Summary has no %s", k.yamlName())
		}
	}

	checks := map[string]string{
		"http_addr":        ":8080",
		"worker_count":     "50",
		"migrate_on_start": "true",
		"scheduler_tick":   "1s",
		"database_url":     testDSN,
	}
	for k, want := range checks {
		if s := got[k].String(); s != want {
			t.Errorf("Summary %s = %q, want %q", k, s, want)
		}
	}
	if got["scheduler_tick"].Kind() != slog.KindString {
		t.Errorf("durations must be rendered as strings, got kind %v", got["scheduler_tick"].Kind())
	}
}

// TestSummaryRedactsDatabasePassword is NFR-9 for DATABASE_URL (S-4).
func TestSummaryRedactsDatabasePassword(t *testing.T) {
	t.Parallel()

	// The DSNs are built from pw so no literal looks like a credential (gosec G101).
	const pw = "s3cret"
	tests := []struct {
		name string
		dsn  string
		want string // "" = only check the secret is gone
	}{
		{name: "url", dsn: "postgres://u:" + pw + "@h/db", want: "postgres://u:" + redactedValue + "@h/db"},
		{name: "key/value", dsn: "user=u password=" + pw + " host=h", want: "user=u password=xxxxx host=h"},
		{name: "key/value quoted", dsn: `user=u password='` + pw + ` with \' quote' host=h`, want: "user=u password=xxxxx host=h"},
		{name: "key/value spaces and case", dsn: "host=h PASSWORD = " + pw, want: "host=h PASSWORD = xxxxx"},
		{name: "key/value sslpassword", dsn: "host=h sslpassword=" + pw, want: "host=h sslpassword=xxxxx"},
		{name: "url query password", dsn: "postgres://u@h/db?sslmode=disable&password=" + pw},
		{name: "url escaped password", dsn: "postgresql://u:" + pw + "%40x@h:5432/db?sslmode=disable"},
		{name: "url fragment", dsn: "postgres://u:1@h/db#" + pw},
		{name: "url unparsable", dsn: "postgres://u:" + pw + "@h:port/db", want: "xxxxx"},
		{name: "url bad query", dsn: "postgres://u@h/db?password=" + pw + "%zz", want: "xxxxx"},
		{name: "url without password", dsn: "postgres://u@h/db", want: "postgres://u@h/db"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validConfig()
			c.DatabaseURL = tt.dsn

			var buf bytes.Buffer
			slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(context.Background(), slog.LevelInfo, "starting", c.Summary()...)
			if strings.Contains(buf.String(), pw) {
				t.Errorf("log line contains the password: %s", buf.String())
			}

			var got string
			for _, a := range c.Summary() {
				if a.Key == "database_url" {
					got = a.Value.String()
				}
			}
			if tt.want != "" && got != tt.want {
				t.Errorf("database_url = %q, want %q", got, tt.want)
			}
		})
	}
}

// NFR-9 (Telegram token): the summary masks TELEGRAM_BOT_TOKEN, and the
// "set together" error does not echo it.
func TestSummaryMasksTelegramToken(t *testing.T) {
	t.Parallel()

	// Built at run time so no literal looks like a credential (gosec G101).
	token := strings.Join([]string{"123456", "AAHs3cretT0ken"}, ":")
	c := validConfig()
	c.TelegramBotToken, c.TelegramChatID = token, "-100123"

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(context.Background(), slog.LevelInfo, "starting", c.Summary()...)
	if strings.Contains(buf.String(), token) || strings.Contains(buf.String(), "AAHs3cretT0ken") {
		t.Errorf("log line contains the bot token: %s", buf.String())
	}
	got := map[string]string{}
	for _, a := range c.Summary() {
		got[a.Key] = a.Value.String()
	}
	if got["telegram_bot_token"] != redactedValue {
		t.Errorf("telegram_bot_token = %q, want %q", got["telegram_bot_token"], redactedValue)
	}
	if got["telegram_chat_id"] != "-100123" {
		t.Errorf("telegram_chat_id = %q, want -100123", got["telegram_chat_id"])
	}

	c.TelegramChatID = ""
	err := Validate(c)
	if keys := issueKeys(t, err); !reflect.DeepEqual(keys, []string{"TELEGRAM_CHAT_ID"}) {
		t.Fatalf("issue keys = %v, want [TELEGRAM_CHAT_ID]", keys)
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("error %q echoes the bot token", err)
	}
}

// FR-29 AC2 and NFR-9 (API token): a token shorter than 32 characters is a
// configuration error (exit code 2 in the CLI) that does not echo the token;
// a valid token is masked in the startup summary.
func TestAPIToken(t *testing.T) {
	t.Parallel()

	// Built at run time so no literal looks like a credential (gosec G101).
	short := strings.Repeat("s3cr", 7) + "et!"    // 31 characters
	valid := strings.Repeat("v4lid-t0k", 4) + "!" // 37 characters
	if len(short) != 31 || len(valid) < 32 {
		t.Fatalf("test tokens have lengths %d and %d", len(short), len(valid))
	}

	t.Run("31 characters", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{
			"UPWATCH_DATABASE_URL": testDSN, "UPWATCH_API_TOKEN": short,
		})})
		if got := issueKeys(t, err); !reflect.DeepEqual(got, []string{"API_TOKEN"}) {
			t.Fatalf("issue keys = %v, want [API_TOKEN] (error: %v)", got, err)
		}
		if strings.Contains(err.Error(), short) {
			t.Errorf("error %q echoes the API token", err)
		}
		if !strings.Contains(err.Error(), "at least 32 characters") {
			t.Errorf("error %q does not name the constraint", err)
		}
	})

	t.Run("valid token is masked", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{
			"UPWATCH_DATABASE_URL": testDSN, "UPWATCH_API_TOKEN": valid,
		})})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.APIToken != valid {
			t.Fatalf("APIToken = %q, want the env value", cfg.APIToken)
		}
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(context.Background(), slog.LevelInfo, "starting", cfg.Summary()...)
		if strings.Contains(buf.String(), valid) {
			t.Errorf("log line contains the API token: %s", buf.String())
		}
		got := map[string]string{}
		for _, a := range cfg.Summary() {
			got[a.Key] = a.Value.String()
		}
		if got["api_token"] != redactedValue {
			t.Errorf("api_token = %q, want %q", got["api_token"], redactedValue)
		}
	})

	t.Run("default is empty", func(t *testing.T) {
		t.Parallel()
		if tok := Defaults().APIToken; tok != "" {
			t.Errorf("default API_TOKEN = %q, want empty", tok)
		}
	})
}

// FR-23 AC2 through Load: exactly one Telegram setting in the environment is
// a configuration error (exit code 2 in the CLI); both or neither is valid.
func TestLoadTelegramPair(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"neither", map[string]string{}, nil},
		{"both", map[string]string{"UPWATCH_TELEGRAM_BOT_TOKEN": "t", "UPWATCH_TELEGRAM_CHAT_ID": "@upwatch_alerts"}, nil},
		{"token only", map[string]string{"UPWATCH_TELEGRAM_BOT_TOKEN": "t"}, []string{"TELEGRAM_CHAT_ID"}},
		{"chat only", map[string]string{"UPWATCH_TELEGRAM_CHAT_ID": "42"}, []string{"TELEGRAM_BOT_TOKEN"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.env["UPWATCH_DATABASE_URL"] = testDSN
			cfg, err := Load(LoadOptions{LookupEnv: envMap(tt.env)})
			if got := issueKeys(t, err); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("issue keys = %v, want %v (error: %v)", got, tt.want, err)
			}
			if err == nil && cfg.TelegramEnabled() != (len(tt.env) == 3) {
				t.Errorf("TelegramEnabled() = %v with env %v", cfg.TelegramEnabled(), tt.env)
			}
		})
	}
}

func TestTelegramEnabled(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		token, chat string
		want        bool
	}{
		{"", "", false},
		{"t", "", false},
		{"", "1", false},
		{"t", "1", true},
	} {
		c := Config{TelegramBotToken: tt.token, TelegramChatID: tt.chat}
		if got := c.TelegramEnabled(); got != tt.want {
			t.Errorf("TelegramEnabled(token=%q, chat=%q) = %v, want %v", tt.token, tt.chat, got, tt.want)
		}
	}
}

func TestSummarySecretMasking(t *testing.T) {
	t.Parallel()

	whole := secretKey(stringKey("X", "", func(c *Config) *string { return &c.DatabaseURL }), nil)
	if v := summaryValue(whole, "tok").String(); v != redactedValue {
		t.Errorf("secret without redactor = %q, want %q", v, redactedValue)
	}
	if v := summaryValue(whole, "").String(); v != "" {
		t.Errorf("empty secret = %q, want empty", v)
	}
	if v := summaryValue(whole, 42).String(); v != redactedValue {
		t.Errorf("non-string secret = %q, want %q", v, redactedValue)
	}
	plain := stringKey("Y", "", func(c *Config) *string { return &c.HTTPAddr })
	if v := summaryValue(plain, 1.5).String(); v != "1.5" {
		t.Errorf("other kind = %q, want 1.5", v)
	}
}
