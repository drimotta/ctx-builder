// Package config manages harness-level YAML configuration, externalized database
// path resolution, and the local-only embedding privacy guard.
// Keeping all configuration and index storage outside target repositories avoids
// .gitignore churn and lets sibling git worktrees coexist cleanly.
package config

import (
	"fmt"
	"strings"
)

const (
	// AppConfigFilename is the main harness configuration file inside the config directory.
	AppConfigFilename = "config.yml"
	// ProvidersConfigFilename is the embedding provider registry file inside the config directory.
	ProvidersConfigFilename = "embedding-providers.yml"
)

// AppConfig represents the harness-level settings loaded from config.yml.
type AppConfig struct {
	Storage    StorageConfig              `yaml:"storage"`
	Defaults   DefaultsConfig             `yaml:"defaults"`
	Repos      map[string]RepoRule        `yaml:"repos,omitempty"`
	Workspaces map[string]WorkspaceConfig `yaml:"workspaces,omitempty"`
}

// WorkspaceConfig declares a named group of cooperating repositories (such as
// backend, frontend, and native FFI libraries) queried as one federated bundle.
type WorkspaceConfig struct {
	Repos map[string]string `yaml:"repos"`
}

// WorkspaceMember identifies one repository participating in a federated workspace.
type WorkspaceMember struct {
	Alias    string
	RepoRoot string
}

// StorageConfig controls where external SQLite indexes and embedding caches live.
type StorageConfig struct {
	DataDir string `yaml:"data_dir,omitempty"`
}

// DefaultsConfig holds default query and indexing parameters applied unless overridden.
type DefaultsConfig struct {
	Budget    int      `yaml:"budget"`
	Format    string   `yaml:"format"`
	Depth     int      `yaml:"depth"`
	AutoIndex bool     `yaml:"auto_index"`
	Ignore    []string `yaml:"ignore,omitempty"`
}

// RepoRule defines per-repository overrides keyed by canonical absolute repo path.
type RepoRule struct {
	AllowRemote bool     `yaml:"allow_remote,omitempty"`
	Provider    string   `yaml:"provider,omitempty"`
	Ignore      []string `yaml:"ignore,omitempty"`
}

// ProvidersConfig represents the named embedding providers loaded from embedding-providers.yml.
type ProvidersConfig struct {
	DefaultProvider string                  `yaml:"default_provider"`
	Providers       map[string]ProviderSpec `yaml:"providers"`
}

// ProviderSpec configures a single embedding adapter profile.
// Secrets are always referenced indirectly via APIKeyEnv so credentials never live in YAML.
type ProviderSpec struct {
	Type       string `yaml:"type"`
	Endpoint   string `yaml:"endpoint"`
	Model      string `yaml:"model"`
	Dimensions int    `yaml:"dimensions"`
	BatchSize  int    `yaml:"batch_size,omitempty"`
	APIKeyEnv  string `yaml:"api_key_env,omitempty"`
	LocalOnly  bool   `yaml:"local_only"`
}

// DefaultAppConfig returns sensible offline-first defaults when config.yml is absent.
func DefaultAppConfig() AppConfig {
	return AppConfig{
		Defaults: DefaultsConfig{
			Budget:    12000,
			Format:    "xml",
			Depth:     1,
			AutoIndex: true,
			Ignore: []string{
				"**/vendor/**",
				"**/node_modules/**",
				"**/target/**",
				"**/dist/**",
				"**/*_templ.go",
				"**/*.min.css",
				"**/*.min.js",
			},
		},
		Repos:      map[string]RepoRule{},
		Workspaces: map[string]WorkspaceConfig{},
	}
}

// DefaultProvidersConfig returns the built-in offline-first provider registry.
// Local Ollama is selected by default so private or red-team repositories never
// transmit code comments off-machine unless explicitly opted in.
func DefaultProvidersConfig() ProvidersConfig {
	return ProvidersConfig{
		DefaultProvider: "local-ollama",
		Providers: map[string]ProviderSpec{
			"local-ollama": {
				Type:       "ollama",
				Endpoint:   "http://localhost:11434",
				Model:      "nomic-embed-text",
				Dimensions: 768,
				BatchSize:  32,
				LocalOnly:  true,
			},
			"gemini-public": {
				Type:       "gemini",
				Endpoint:   "https://generativelanguage.googleapis.com/v1beta",
				Model:      "text-embedding-004",
				Dimensions: 768,
				BatchSize:  32,
				APIKeyEnv:  "GEMINI_API_KEY",
				LocalOnly:  false,
			},
			"openai-public": {
				Type:       "openai-compat",
				Endpoint:   "https://api.openai.com/v1",
				Model:      "text-embedding-3-small",
				Dimensions: 1536,
				BatchSize:  32,
				APIKeyEnv:  "OPENAI_API_KEY",
				LocalOnly:  false,
			},
		},
	}
}

// Validate checks that AppConfig fields contain supported, coherent values.
func (c AppConfig) Validate() error {
	if c.Defaults.Budget <= 0 {
		return fmt.Errorf("defaults.budget must be positive, got %d", c.Defaults.Budget)
	}
	switch c.Defaults.Format {
	case "xml", "md", "json":
	default:
		return fmt.Errorf("defaults.format must be one of xml, md, json; got %q", c.Defaults.Format)
	}
	if c.Defaults.Depth < 0 {
		return fmt.Errorf("defaults.depth must be >= 0, got %d", c.Defaults.Depth)
	}
	return nil
}

// Validate checks that ProvidersConfig references a valid default provider and
// that every configured provider uses a known built-in adapter type.
func (c ProvidersConfig) Validate() error {
	if len(c.Providers) == 0 {
		return fmt.Errorf("embedding-providers.yml must define at least one provider")
	}
	if strings.TrimSpace(c.DefaultProvider) == "" {
		return fmt.Errorf("default_provider must not be empty")
	}
	if _, ok := c.Providers[c.DefaultProvider]; !ok {
		return fmt.Errorf("default_provider %q is not defined in providers", c.DefaultProvider)
	}

	for name, spec := range c.Providers {
		switch spec.Type {
		case "ollama", "openai-compat", "gemini":
		default:
			return fmt.Errorf("provider %q: unsupported type %q (want ollama, openai-compat, or gemini)", name, spec.Type)
		}
		if strings.TrimSpace(spec.Endpoint) == "" {
			return fmt.Errorf("provider %q: endpoint must not be empty", name)
		}
		if strings.TrimSpace(spec.Model) == "" {
			return fmt.Errorf("provider %q: model must not be empty", name)
		}
		if spec.Dimensions <= 0 {
			return fmt.Errorf("provider %q: dimensions must be positive, got %d", name, spec.Dimensions)
		}
	}
	return nil
}
