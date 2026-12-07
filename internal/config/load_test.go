package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// testDSN is the DATABASE_URL envMap supplies, since the key is required.
const testDSN = "postgres://upwatch@localhost:5432/upwatch"

// envMap returns a LookupEnv backed by m (no global env mutation). Unless m sets
// UPWATCH_DATABASE_URL, it is reported as testDSN so the config validates.
func envMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		if !ok && k == "UPWATCH_DATABASE_URL" {
			return testDSN, true
		}
		return v, ok
	}
}

// defaultsWithDSN is Defaults() with DATABASE_URL set as envMap sets it.
func defaultsWithDSN() Config {
	c := Defaults()
	c.DatabaseURL = testDSN
	return c
}

// writeFile writes a YAML file into a per-test temp dir and returns its path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	return p
}

// configIssues asserts err is a *Error and returns its issues.
func configIssues(t *testing.T, err error) []Issue {
	t.Helper()
	var cerr *Error
	if !errors.As(err, &cerr) {
		t.Fatalf("error %v (%T) is not a *config.Error", err, err)
	}
	return cerr.Issues
}

func TestDefaults(t *testing.T) {
	t.Parallel()

	want := Config{
		HTTPAddr:              ":8080",
		HTTPReadHeaderTimeout: 5 * time.Second,
		HTTPReadTimeout:       10 * time.Second,
		HTTPWriteTimeout:      30 * time.Second,
		HTTPIdleTimeout:       60 * time.Second,
		DatabaseURL:           "",
		DBMaxConns:            10,
		DBConnectTimeout:      30 * time.Second,
		MigrateOnStart:        true,
		LogLevel:              "info",
		LogFormat:             "json",
		SchedulerTick:         time.Second,
		WorkerCount:           50,
		MaxSites:              1000,
		DefaultInterval:       60 * time.Second,
		MinInterval:           30 * time.Second,
		MaxInterval:           time.Hour,
		DefaultTimeout:        10 * time.Second,
		MaxTimeout:            30 * time.Second,
		CheckRetries:          1,
		CheckRetryDelay:       2 * time.Second,
		CheckMaxRedirects:     5,
		CheckMaxBodyBytes:     1048576,
		FailureThreshold:      3,
		RecoveryThreshold:     2,
		FlapThreshold:         4,
		FlapWindow:            30 * time.Minute,
		SSRFAllowPrivate:      false,
		TelegramBotToken:      "",
		TelegramChatID:        "",
		TelegramAPIURL:        "https://api.telegram.org",
		TelegramTimeout:       10 * time.Second,
		NotifyPollInterval:    time.Second,
		NotifyBackoffBase:     5 * time.Second,
		NotifyBackoffMax:      5 * time.Minute,
		NotifyMaxAttempts:     20,
		NotifyMaxAge:          24 * time.Hour,
		Retention:             720 * time.Hour,
		RetentionInterval:     time.Hour,
		RetentionBatch:        10000,
		ShutdownTimeout:       30 * time.Second,
	}
	if got := Defaults(); got != want {
		t.Errorf("Defaults() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestRegistryCoversEveryFieldOnce(t *testing.T) {
	t.Parallel()

	keys := registry()
	if n := reflect.TypeFor[Config]().NumField(); len(keys) != n {
		t.Fatalf("registry has %d keys, Config has %d fields", len(keys), n)
	}

	names := make(map[string]bool, len(keys))
	for _, k := range keys {
		if names[k.name] {
			t.Errorf("duplicate key %s", k.name)
		}
		names[k.name] = true
		if k.name != strings.ToUpper(k.name) {
			t.Errorf("key %s is not upper case", k.name)
		}
	}

	// Each key must write a distinct field: setting every key from a zero
	// Config must leave no field at its zero value (all defaults are non-zero
	// except DATABASE_URL, API_TOKEN, SSRF_ALLOW_PRIVATE and the Telegram
	// token and chat, which are set explicitly here through their keys'
	// setters).
	var c Config
	for _, k := range keys {
		k.setDefault(&c)
		switch k.name {
		case "DATABASE_URL":
			if err := k.set(&c, "postgres://x"); err != nil {
				t.Fatal(err)
			}
		case "SSRF_ALLOW_PRIVATE":
			if err := k.set(&c, "true"); err != nil {
				t.Fatal(err)
			}
		case "API_TOKEN", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID":
			if err := k.set(&c, "x"); err != nil {
				t.Fatal(err)
			}
		}
	}
	v := reflect.ValueOf(c)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("field %s is not set by any registry key", v.Type().Field(i).Name)
		}
	}
}

// TestLoadPrecedence is FR-31 AC4: env > YAML > default for one key of each kind.
func TestLoadPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		yaml  string            // "" = no file
		env   map[string]string // nil = no env
		check func(Config) any
		want  any
	}{
		{
			name: "int env", yaml: "worker_count: 20\n",
			env:   map[string]string{"UPWATCH_WORKER_COUNT": "10"},
			check: func(c Config) any { return c.WorkerCount }, want: 10,
		},
		{
			name: "int yaml", yaml: "worker_count: 20\n",
			check: func(c Config) any { return c.WorkerCount }, want: 20,
		},
		{
			name:  "int default",
			check: func(c Config) any { return c.WorkerCount }, want: 50,
		},
		{
			name: "string env", yaml: "http_addr: \":9000\"\n",
			env:   map[string]string{"UPWATCH_HTTP_ADDR": "127.0.0.1:7000"},
			check: func(c Config) any { return c.HTTPAddr }, want: "127.0.0.1:7000",
		},
		{
			name: "string yaml", yaml: "http_addr: \":9000\"\n",
			check: func(c Config) any { return c.HTTPAddr }, want: ":9000",
		},
		{
			name:  "string default",
			check: func(c Config) any { return c.HTTPAddr }, want: ":8080",
		},
		{
			name: "bool env", yaml: "migrate_on_start: false\n",
			env:   map[string]string{"UPWATCH_MIGRATE_ON_START": "true"},
			check: func(c Config) any { return c.MigrateOnStart }, want: true,
		},
		{
			name: "bool yaml", yaml: "migrate_on_start: false\n",
			check: func(c Config) any { return c.MigrateOnStart }, want: false,
		},
		{
			name:  "bool default",
			check: func(c Config) any { return c.MigrateOnStart }, want: true,
		},
		// SSRF_ALLOW_PRIVATE (T-34): default false, YAML and env both set it.
		{
			name:  "ssrf_allow_private default",
			check: func(c Config) any { return c.SSRFAllowPrivate }, want: false,
		},
		{
			name: "ssrf_allow_private yaml", yaml: "ssrf_allow_private: true\n",
			check: func(c Config) any { return c.SSRFAllowPrivate }, want: true,
		},
		{
			name:  "ssrf_allow_private env",
			env:   map[string]string{"UPWATCH_SSRF_ALLOW_PRIVATE": "true"},
			check: func(c Config) any { return c.SSRFAllowPrivate }, want: true,
		},
		{
			name: "ssrf_allow_private env over yaml", yaml: "ssrf_allow_private: true\n",
			env:   map[string]string{"UPWATCH_SSRF_ALLOW_PRIVATE": "false"},
			check: func(c Config) any { return c.SSRFAllowPrivate }, want: false,
		},
		{
			name: "duration env", yaml: "scheduler_tick: 2s\n",
			env:   map[string]string{"UPWATCH_SCHEDULER_TICK": "500ms"},
			check: func(c Config) any { return c.SchedulerTick }, want: 500 * time.Millisecond,
		},
		{
			name: "duration yaml", yaml: "scheduler_tick: 2s\n",
			check: func(c Config) any { return c.SchedulerTick }, want: 2 * time.Second,
		},
		{
			name:  "duration default",
			check: func(c Config) any { return c.SchedulerTick }, want: time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := LoadOptions{LookupEnv: envMap(tt.env)}
			if tt.yaml != "" {
				opts.File = writeFile(t, tt.yaml)
			}
			cfg, err := Load(opts)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := tt.check(cfg); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadNoSourcesReturnsDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Load(LoadOptions{LookupEnv: envMap(nil)})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg != defaultsWithDSN() {
		t.Errorf("Load without sources = %+v, want Defaults() + DATABASE_URL", cfg)
	}
}

func TestLoadAllKeysFromYAMLAndEnv(t *testing.T) {
	t.Parallel()

	// Every key is settable both ways; the env value wins. The values are only
	// parseable, not valid, so the sources are applied without validation.
	var yml strings.Builder
	env := map[string]string{}
	for _, k := range registry() {
		var yv, ev string
		switch k.kind {
		case kindString:
			yv, ev = "y", "e"
		case kindInt:
			yv, ev = "7", "8"
		case kindBool:
			yv, ev = "false", "true"
		case kindDuration:
			yv, ev = "7s", "8s"
		}
		yml.WriteString(k.yamlName() + ": " + yv + "\n")
		env[k.envName()] = ev
	}
	cfg, issues := loadSources(LoadOptions{File: writeFile(t, yml.String()), LookupEnv: envMap(env)})
	if len(issues) > 0 {
		t.Fatalf("loadSources: %+v", issues)
	}
	if cfg.DatabaseURL != "e" || cfg.WorkerCount != 8 || !cfg.MigrateOnStart || cfg.ShutdownTimeout != 8*time.Second {
		t.Errorf("env did not win for every kind: %+v", cfg)
	}
}

// TestLoadUnknownYAMLKey is FR-31 AC2.
func TestLoadUnknownYAMLKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		yaml string
		key  string
	}{
		{name: "typo", yaml: "worker_count: 5\nworkers_count: 5\n", key: "workers_count"},
		{name: "upper case", yaml: "WORKER_COUNT: 5\n", key: "WORKER_COUNT"},
		{name: "config_file is env only", yaml: "config_file: other.yaml\n", key: "config_file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(LoadOptions{File: writeFile(t, tt.yaml), LookupEnv: envMap(nil)})
			issues := configIssues(t, err)
			if !strings.Contains(err.Error(), tt.key) {
				t.Errorf("error %q does not name key %q", err, tt.key)
			}
			if len(issues) != 1 || issues[0].Key != tt.key {
				t.Errorf("issues = %+v, want one issue for %q", issues, tt.key)
			}
		})
	}
}

// TestLoadConfigFile is FR-31 AC1.
func TestLoadConfigFile(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "absent.yaml")

	t.Run("missing explicit file", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{File: missing, LookupEnv: envMap(nil)})
		configIssues(t, err)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error %v does not wrap fs.ErrNotExist", err)
		}
		if !strings.Contains(err.Error(), missing) {
			t.Errorf("error %q does not name the file", err)
		}
	})

	t.Run("missing file from env", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{"UPWATCH_CONFIG_FILE": missing})})
		configIssues(t, err)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error %v does not wrap fs.ErrNotExist", err)
		}
	})

	t.Run("file from env is read", func(t *testing.T) {
		t.Parallel()
		p := writeFile(t, "worker_count: 20\n")
		cfg, err := Load(LoadOptions{LookupEnv: envMap(map[string]string{"UPWATCH_CONFIG_FILE": p})})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.WorkerCount != 20 {
			t.Errorf("WorkerCount = %d, want 20", cfg.WorkerCount)
		}
	})

	t.Run("flag wins over env", func(t *testing.T) {
		t.Parallel()
		flagFile := writeFile(t, "worker_count: 20\n")
		cfg, err := Load(LoadOptions{
			File:      flagFile,
			LookupEnv: envMap(map[string]string{"UPWATCH_CONFIG_FILE": missing}),
		})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.WorkerCount != 20 {
			t.Errorf("WorkerCount = %d, want 20", cfg.WorkerCount)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(LoadOptions{File: writeFile(t, ""), LookupEnv: envMap(nil)})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg != defaultsWithDSN() {
			t.Errorf("empty file changed config: %+v", cfg)
		}
	})

	t.Run("not a mapping", func(t *testing.T) {
		t.Parallel()
		_, err := Load(LoadOptions{File: writeFile(t, "- a\n- b\n"), LookupEnv: envMap(nil)})
		issues := configIssues(t, err)
		if issues[0].Key != "CONFIG_FILE" {
			t.Errorf("issue key = %q, want CONFIG_FILE", issues[0].Key)
		}
	})
}

func TestLoadInvalidValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantKey string
		wantMsg []string
	}{
		{name: "env int", env: map[string]string{"UPWATCH_WORKER_COUNT": "ten"}, wantKey: "WORKER_COUNT", wantMsg: []string{"UPWATCH_WORKER_COUNT", `"ten"`}},
		{name: "env bool", env: map[string]string{"UPWATCH_MIGRATE_ON_START": "maybe"}, wantKey: "MIGRATE_ON_START", wantMsg: []string{"UPWATCH_MIGRATE_ON_START"}},
		{name: "env duration", env: map[string]string{"UPWATCH_SCHEDULER_TICK": "5"}, wantKey: "SCHEDULER_TICK", wantMsg: []string{"UPWATCH_SCHEDULER_TICK"}},
		{name: "env empty int", env: map[string]string{"UPWATCH_DB_MAX_CONNS": ""}, wantKey: "DB_MAX_CONNS", wantMsg: []string{"UPWATCH_DB_MAX_CONNS"}},
		{name: "yaml int", yaml: "worker_count: many\n", wantKey: "WORKER_COUNT", wantMsg: []string{"worker_count", `"many"`}},
		{name: "yaml bool", yaml: "migrate_on_start: 3\n", wantKey: "MIGRATE_ON_START", wantMsg: []string{"migrate_on_start"}},
		{name: "env ssrf_allow_private", env: map[string]string{"UPWATCH_SSRF_ALLOW_PRIVATE": "yes"}, wantKey: "SSRF_ALLOW_PRIVATE", wantMsg: []string{"UPWATCH_SSRF_ALLOW_PRIVATE"}},
		{name: "yaml duration", yaml: "shutdown_timeout: soon\n", wantKey: "SHUTDOWN_TIMEOUT", wantMsg: []string{"shutdown_timeout"}},
		{name: "yaml null int", yaml: "worker_count:\n", wantKey: "WORKER_COUNT", wantMsg: []string{"worker_count"}},
		{name: "yaml list value", yaml: "worker_count: [1, 2]\n", wantKey: "WORKER_COUNT", wantMsg: []string{"worker_count"}},
		{name: "yaml map value", yaml: "http_addr:\n  host: x\n", wantKey: "HTTP_ADDR", wantMsg: []string{"http_addr"}},
		{name: "malformed yaml", yaml: "worker_count: [\n", wantKey: "CONFIG_FILE", wantMsg: []string{"parse config file"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := LoadOptions{LookupEnv: envMap(tt.env)}
			if tt.yaml != "" {
				opts.File = writeFile(t, tt.yaml)
			}
			cfg, err := Load(opts)
			issues := configIssues(t, err)
			if cfg != (Config{}) {
				t.Errorf("Load returned a non-zero Config with an error: %+v", cfg)
			}
			if len(issues) != 1 || issues[0].Key != tt.wantKey {
				t.Fatalf("issues = %+v, want one for %s", issues, tt.wantKey)
			}
			for _, m := range append(tt.wantMsg, tt.wantKey) {
				if !strings.Contains(err.Error(), m) {
					t.Errorf("error %q does not contain %q", err, m)
				}
			}
		})
	}
}

func TestLoadReportsAllIssuesSorted(t *testing.T) {
	t.Parallel()

	_, err := Load(LoadOptions{
		File: writeFile(t, "worker_count: x\nzzz: 1\n"),
		LookupEnv: envMap(map[string]string{
			"UPWATCH_SCHEDULER_TICK": "x",
			"UPWATCH_DB_MAX_CONNS":   "x",
		}),
	})
	issues := configIssues(t, err)
	var keys []string
	for _, is := range issues {
		keys = append(keys, is.Key)
	}
	want := []string{"DB_MAX_CONNS", "SCHEDULER_TICK", "WORKER_COUNT", "zzz"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("issue keys = %v, want %v", keys, want)
	}
}

func TestLoadNilLookupEnvUsesProcessEnv(t *testing.T) {
	t.Parallel()

	// Only checks that a nil LookupEnv does not crash; the process env of the
	// test runner is not controlled, so the result is not asserted.
	_, _ = Load(LoadOptions{File: writeFile(t, "worker_count: 1\n")})
}

func TestErrorUnwrap(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("boom")
	err := error(newError([]Issue{{Key: "B", Err: errors.New("b")}, {Key: "A", Err: sentinel}}))
	if !errors.Is(err, sentinel) {
		t.Error("errors.Is does not find a wrapped issue error")
	}
	if got, want := err.Error(), "invalid configuration: A: boom; B: b"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestValueErrorHidesSecrets(t *testing.T) {
	t.Parallel()

	base := errors.New("bad")
	for _, k := range registry() {
		err := valueError("src", k, "s3cret", base)
		if !errors.Is(err, base) {
			t.Errorf("%s: error does not wrap the parse error", k.name)
		}
		if got := strings.Contains(err.Error(), "s3cret"); got == k.secret {
			t.Errorf("%s (secret=%v): message %q", k.name, k.secret, err)
		}
	}
}
