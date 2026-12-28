package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// LoadAppConfig reads and validates config.yml from path.
// If the file does not exist yet, DefaultAppConfig is returned without error so
// offline local usage works out of the box before running `ctx-builder init`.
func LoadAppConfig(path string) (AppConfig, error) {
	cfg := DefaultAppConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return AppConfig{}, fmt.Errorf("read app config %q: %w", path, err)
	}

	// Unmarshaling into a pre-populated defaults struct preserves default values
	// for omitted fields (including AutoIndex=true) while still respecting explicit
	// false overrides in YAML.
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return AppConfig{}, fmt.Errorf("parse app config %q: %w", path, err)
	}
	if cfg.Repos == nil {
		cfg.Repos = map[string]RepoRule{}
	}
	if cfg.Workspaces == nil {
		cfg.Workspaces = map[string]WorkspaceConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return AppConfig{}, fmt.Errorf("invalid app config %q: %w", path, err)
	}
	return cfg, nil
}

// LoadProvidersConfig reads and validates embedding-providers.yml from path.
// If the file does not exist yet, DefaultProvidersConfig is returned without error.
func LoadProvidersConfig(path string) (ProvidersConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultProvidersConfig(), nil
		}
		return ProvidersConfig{}, fmt.Errorf("read providers config %q: %w", path, err)
	}

	var cfg ProvidersConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return ProvidersConfig{}, fmt.Errorf("parse providers config %q: %w", path, err)
	}
	for name, spec := range cfg.Providers {
		if spec.BatchSize <= 0 {
			spec.BatchSize = 32
			cfg.Providers[name] = spec
		}
	}
	if err := cfg.Validate(); err != nil {
		return ProvidersConfig{}, fmt.Errorf("invalid providers config %q: %w", path, err)
	}
	return cfg, nil
}

// WriteDefaultFiles creates default config.yml and embedding-providers.yml inside
// configDir. Existing files are preserved unless force is true, returning the paths
// of files actually written.
func WriteDefaultFiles(configDir string, force bool) ([]string, error) {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return nil, fmt.Errorf("create config directory %q: %w", configDir, err)
	}

	files := []struct {
		name string
		val  any
	}{
		{name: AppConfigFilename, val: DefaultAppConfig()},
		{name: ProvidersConfigFilename, val: DefaultProvidersConfig()},
	}

	var written []string
	for _, f := range files {
		target := filepath.Join(configDir, f.name)
		if !force {
			if _, err := os.Stat(target); err == nil {
				continue
			}
		}
		encoded, err := yaml.Marshal(f.val)
		if err != nil {
			return nil, fmt.Errorf("marshal default %s: %w", f.name, err)
		}
		if err := os.WriteFile(target, encoded, 0o600); err != nil {
			return nil, fmt.Errorf("write %q: %w", target, err)
		}
		written = append(written, target)
	}
	return written, nil
}
