package config

import (
	"fmt"
	"os"

	"go.yaml.in/yaml/v3"
)

// ConfigFileEnv names the environment variable that gives the YAML file path
// when no -config flag is passed (FR-31 AC1).
const ConfigFileEnv = EnvPrefix + "CONFIG_FILE"

// configFileKey is the Issue key used for problems with the file itself.
const configFileKey = "CONFIG_FILE"

// LoadOptions are the inputs of Load.
type LoadOptions struct {
	// File is the YAML file path from the -config flag. When empty,
	// UPWATCH_CONFIG_FILE is used; when both are empty no file is read.
	File string
	// LookupEnv reads an environment variable. Nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
}

// Load builds the configuration: defaults, then the YAML file (if any), then
// UPWATCH_* environment variables, and validates the result (see Validate).
// Every problem found is returned in a single *Error.
func Load(opts LoadOptions) (Config, error) {
	cfg, issues := loadSources(opts)

	failed := make(map[string]bool, len(issues))
	for _, is := range issues {
		failed[is.Key] = true
	}
	issues = append(issues, validate(cfg, registry(), failed)...)

	if len(issues) > 0 {
		return Config{}, newError(issues)
	}
	return cfg, nil
}

// loadSources applies defaults, the YAML file and the environment without
// validating the result.
func loadSources(opts LoadOptions) (Config, []Issue) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}

	cfg := Defaults()
	keys := registry()

	var issues []Issue
	path := opts.File
	if path == "" {
		path, _ = lookup(ConfigFileEnv)
	}
	if path != "" {
		issues = append(issues, applyFile(&cfg, keys, path)...)
	}
	issues = append(issues, applyEnv(&cfg, keys, lookup)...)
	return cfg, issues
}

// applyFile reads the flat YAML file at path and applies every key in it.
func applyFile(cfg *Config, keys []key, path string) []Issue {
	data, err := os.ReadFile(path) //nolint:gosec // G304: reading the operator-supplied config file is the point.
	if err != nil {
		return []Issue{{Key: configFileKey, Err: fmt.Errorf("read config file: %w", err)}}
	}

	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return []Issue{{Key: configFileKey, Err: fmt.Errorf("parse config file %s: %w", path, err)}}
	}

	byYAML := make(map[string]key, len(keys))
	for _, k := range keys {
		byYAML[k.yamlName()] = k
	}

	var issues []Issue
	for name, node := range doc {
		k, ok := byYAML[name]
		if !ok {
			issues = append(issues, Issue{Key: name, Err: fmt.Errorf("unknown key %q in config file %s", name, path)})
			continue
		}
		if node.Kind != yaml.ScalarNode {
			issues = append(issues, Issue{Key: k.name, Err: fmt.Errorf("config file key %s: want a single %s value", name, k.kind)})
			continue
		}
		value := node.Value
		if node.Tag == "!!null" {
			value = ""
		}
		if err := k.set(cfg, value); err != nil {
			issues = append(issues, Issue{Key: k.name, Err: valueError("config file key "+name, k, value, err)})
		}
	}
	return issues
}

// applyEnv applies every UPWATCH_<NAME> variable that is set.
func applyEnv(cfg *Config, keys []key, lookup func(string) (string, bool)) []Issue {
	var issues []Issue
	for _, k := range keys {
		value, ok := lookup(k.envName())
		if !ok {
			continue
		}
		if err := k.set(cfg, value); err != nil {
			issues = append(issues, Issue{Key: k.name, Err: valueError("env "+k.envName(), k, value, err)})
		}
	}
	return issues
}

// valueError describes an unparsable value; secret values are never echoed.
func valueError(source string, k key, value string, err error) error {
	if k.secret {
		return fmt.Errorf("%s: invalid value: %w", source, err)
	}
	return fmt.Errorf("%s: invalid value %q: %w", source, value, err)
}
