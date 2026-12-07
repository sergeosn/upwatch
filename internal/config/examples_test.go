package config

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The example files live at the repository root (SPEC §11: ".env.example lists
// all variables with defaults; config.example.yaml shows the YAML form").
const (
	repoRoot      = "../.."
	envExample    = ".env.example"
	yamlExample   = "config.example.yaml"
	composeFile   = "docker-compose.yml"
	composeDSNEnv = EnvPrefix + "DATABASE_URL"
)

func readExample(t *testing.T, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(repoRoot), name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

// parseEnvExample returns the KEY=VALUE assignments of a dotenv file, failing
// on malformed or duplicate lines.
func parseEnvExample(t *testing.T, data []byte) map[string]string {
	t.Helper()
	vars := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s:%d: want NAME=VALUE, got %q", envExample, n, line)
		}
		if _, dup := vars[name]; dup {
			t.Errorf("%s:%d: %s is set twice", envExample, n, name)
		}
		vars[name] = value
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", envExample, err)
	}
	return vars
}

// sameNames reports registry keys missing from got and names in got that are
// not in want.
func sameNames(t *testing.T, file string, want, got map[string]bool) {
	t.Helper()
	var missing, unknown []string
	for n := range want {
		if !got[n] {
			missing = append(missing, n)
		}
	}
	for n := range got {
		if !want[n] {
			unknown = append(unknown, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(unknown)
	if len(missing) > 0 {
		t.Errorf("%s is missing keys: %s", file, strings.Join(missing, ", "))
	}
	if len(unknown) > 0 {
		t.Errorf("%s names unknown keys: %s", file, strings.Join(unknown, ", "))
	}
}

// exampleDefaults is what loading either example file must produce: the
// built-in defaults plus the DATABASE_URL that docker-compose.yml gives the
// upwatch service (the key has no default, so the examples carry that one).
func exampleDefaults(t *testing.T) Config {
	t.Helper()
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(readExample(t, composeFile), &compose); err != nil {
		t.Fatalf("parse %s: %v", composeFile, err)
	}
	dsn := compose.Services["upwatch"].Environment[composeDSNEnv]
	if dsn == "" {
		t.Fatalf("%s: services.upwatch.environment.%s is not set", composeFile, composeDSNEnv)
	}
	c := Defaults()
	c.DatabaseURL = dsn
	return c
}

func TestEnvExampleListsEveryKeyWithItsDefault(t *testing.T) {
	t.Parallel()

	vars := parseEnvExample(t, readExample(t, envExample))

	want := map[string]bool{ConfigFileEnv: true} // env-only key, not in the registry
	for _, k := range registry() {
		want[k.envName()] = true
	}
	got := make(map[string]bool, len(vars))
	for n := range vars {
		got[n] = true
	}
	sameNames(t, envExample, want, got)

	if v := vars[ConfigFileEnv]; v != "" {
		t.Errorf("%s: %s = %q, want empty (no file by default)", envExample, ConfigFileEnv, v)
	}

	cfg, err := Load(LoadOptions{LookupEnv: func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}})
	if err != nil {
		t.Fatalf("Load(%s): %v", envExample, err)
	}
	if want := exampleDefaults(t); cfg != want {
		t.Errorf("Load(%s) differs from the defaults:\n got %+v\nwant %+v", envExample, cfg, want)
	}
}

func TestYAMLExampleListsEveryKeyWithItsDefault(t *testing.T) {
	t.Parallel()

	var doc map[string]any
	if err := yaml.Unmarshal(readExample(t, yamlExample), &doc); err != nil {
		t.Fatalf("parse %s: %v", yamlExample, err)
	}

	want := make(map[string]bool)
	for _, k := range registry() {
		want[k.yamlName()] = true
	}
	got := make(map[string]bool, len(doc))
	for n := range doc {
		got[n] = true
	}
	sameNames(t, yamlExample, want, got)

	cfg, err := Load(LoadOptions{
		File:      path.Join(repoRoot, yamlExample),
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("Load(%s): %v", yamlExample, err)
	}
	if want := exampleDefaults(t); cfg != want {
		t.Errorf("Load(%s) differs from the defaults:\n got %+v\nwant %+v", yamlExample, cfg, want)
	}
}
