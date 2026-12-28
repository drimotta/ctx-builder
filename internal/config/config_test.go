package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/config"
)

func fakeEnv(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := vars[k]
		return v, ok
	}
}

func TestResolveConfigDirPrecedence(t *testing.T) {
	home := "/Users/dev"

	cases := []struct {
		name     string
		override string
		env      map[string]string
		want     string
	}{
		{
			name:     "flag override wins",
			override: "/custom/cfg",
			env:      map[string]string{"CTX_BUILDER_CONFIG_DIR": "/env/cfg", "XDG_CONFIG_HOME": "/xdg/cfg"},
			want:     "/custom/cfg",
		},
		{
			name: "CTX_BUILDER_CONFIG_DIR beats XDG",
			env:  map[string]string{"CTX_BUILDER_CONFIG_DIR": "/env/cfg", "XDG_CONFIG_HOME": "/xdg/cfg"},
			want: "/env/cfg",
		},
		{
			name: "XDG_CONFIG_HOME beats home default",
			env:  map[string]string{"XDG_CONFIG_HOME": "/xdg/cfg"},
			want: filepath.Join("/xdg/cfg", "ctx-builder"),
		},
		{
			name: "falls back to ~/.config/ctx-builder",
			env:  map[string]string{},
			want: filepath.Join(home, ".config", "ctx-builder"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := config.ResolveConfigDir(tc.override, fakeEnv(tc.env), home)
			if got != tc.want {
				t.Fatalf("ResolveConfigDir() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveDataDirPrecedence(t *testing.T) {
	home := "/Users/dev"
	cfgWithDataDir := config.AppConfig{Storage: config.StorageConfig{DataDir: "/yaml/data"}}
	cfgEmpty := config.AppConfig{}

	cases := []struct {
		name     string
		override string
		cfg      config.AppConfig
		env      map[string]string
		want     string
	}{
		{
			name:     "flag override wins",
			override: "/flag/data",
			cfg:      cfgWithDataDir,
			env:      map[string]string{"CTX_BUILDER_DATA_DIR": "/env/data", "XDG_DATA_HOME": "/xdg/data"},
			want:     "/flag/data",
		},
		{
			name: "env override beats yaml",
			cfg:  cfgWithDataDir,
			env:  map[string]string{"CTX_BUILDER_DATA_DIR": "/env/data", "XDG_DATA_HOME": "/xdg/data"},
			want: "/env/data",
		},
		{
			name: "yaml storage.data_dir beats XDG",
			cfg:  cfgWithDataDir,
			env:  map[string]string{"XDG_DATA_HOME": "/xdg/data"},
			want: "/yaml/data",
		},
		{
			name: "XDG_DATA_HOME beats home default",
			cfg:  cfgEmpty,
			env:  map[string]string{"XDG_DATA_HOME": "/xdg/data"},
			want: filepath.Join("/xdg/data", "ctx-builder"),
		},
		{
			name: "falls back to ~/.local/share/ctx-builder",
			cfg:  cfgEmpty,
			env:  map[string]string{},
			want: filepath.Join(home, ".local", "share", "ctx-builder"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := config.ResolveDataDir(tc.override, tc.cfg, fakeEnv(tc.env), home)
			if got != tc.want {
				t.Fatalf("ResolveDataDir() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWorktreeIndexPathIsExternalDeterministicAndCollisionFree(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	worktreeA := filepath.Join(tmp, "proj-a", "src")
	worktreeB := filepath.Join(tmp, "proj-b", "src")
	if err := os.MkdirAll(worktreeA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktreeB, 0o755); err != nil {
		t.Fatal(err)
	}

	pathA1, err := config.WorktreeIndexPath(dataDir, worktreeA)
	if err != nil {
		t.Fatalf("WorktreeIndexPath(A) error: %v", err)
	}
	pathA2, err := config.WorktreeIndexPath(dataDir, worktreeA)
	if err != nil {
		t.Fatalf("WorktreeIndexPath(A repeat) error: %v", err)
	}
	pathB, err := config.WorktreeIndexPath(dataDir, worktreeB)
	if err != nil {
		t.Fatalf("WorktreeIndexPath(B) error: %v", err)
	}

	if pathA1 != pathA2 {
		t.Fatalf("expected deterministic path, got %q vs %q", pathA1, pathA2)
	}
	if pathA1 == pathB {
		t.Fatalf("expected distinct DB paths for same-named dirs, both got %q", pathA1)
	}
	if !strings.HasPrefix(pathA1, filepath.Join(dataDir, "indexes")+string(filepath.Separator)) {
		t.Fatalf("expected index DB under dataDir/indexes, got %q", pathA1)
	}
	if !strings.HasSuffix(pathA1, ".db") {
		t.Fatalf("expected .db extension, got %q", pathA1)
	}
	if strings.HasPrefix(pathA1, worktreeA) {
		t.Fatalf("index DB must live outside target repository, got %q", pathA1)
	}
	if !strings.HasPrefix(filepath.Base(pathA1), "proj-a-src-") {
		t.Fatalf("expected src worktree slug to include parent dir name, got %q", filepath.Base(pathA1))
	}

	cachePath := config.EmbeddingCachePath(dataDir)
	wantCache := filepath.Join(dataDir, "embeddings.db")
	if cachePath != wantCache {
		t.Fatalf("EmbeddingCachePath() = %q, want %q", cachePath, wantCache)
	}
}

func TestLoadAppConfigMissingFileUsesDefaults(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "config.yml")
	cfg, err := config.LoadAppConfig(missing)
	if err != nil {
		t.Fatalf("LoadAppConfig(missing) unexpected error: %v", err)
	}
	if cfg.Defaults.Budget != 12000 {
		t.Errorf("default budget = %d, want 12000", cfg.Defaults.Budget)
	}
	if cfg.Defaults.Format != "xml" {
		t.Errorf("default format = %q, want xml", cfg.Defaults.Format)
	}
	if cfg.Defaults.Depth != 1 {
		t.Errorf("default depth = %d, want 1", cfg.Defaults.Depth)
	}
	if !cfg.Defaults.AutoIndex {
		t.Error("expected default AutoIndex to be true")
	}
}

func TestLoadAppConfigParsesYAMLAndValidates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	content := `
storage:
  data_dir: /tmp/ctx-data
defaults:
  budget: 8000
  format: md
  depth: 2
  auto_index: false
repos:
  /Users/dev/repertorio:
    allow_remote: true
    provider: gemini-public
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadAppConfig(path)
	if err != nil {
		t.Fatalf("LoadAppConfig() error: %v", err)
	}
	if cfg.Storage.DataDir != "/tmp/ctx-data" {
		t.Errorf("DataDir = %q, want /tmp/ctx-data", cfg.Storage.DataDir)
	}
	if cfg.Defaults.Budget != 8000 || cfg.Defaults.Format != "md" || cfg.Defaults.Depth != 2 || cfg.Defaults.AutoIndex {
		t.Errorf("unexpected defaults parsed: %+v", cfg.Defaults)
	}
	rule, ok := cfg.Repos["/Users/dev/repertorio"]
	if !ok || !rule.AllowRemote || rule.Provider != "gemini-public" {
		t.Errorf("unexpected repo rule: %+v (ok=%v)", rule, ok)
	}

	badPath := filepath.Join(dir, "bad.yml")
	if err := os.WriteFile(badPath, []byte("defaults:\n  format: html\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadAppConfig(badPath); err == nil {
		t.Fatal("expected invalid format to return error")
	}
}

func TestLoadProvidersConfigAndPrivacyGuard(t *testing.T) {
	dir := t.TempDir()
	repoPrivate := filepath.Join(dir, "redteam-repo")
	repoPublic := filepath.Join(dir, "repertorio")
	if err := os.MkdirAll(repoPrivate, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoPublic, 0o755); err != nil {
		t.Fatal(err)
	}

	provPath := filepath.Join(dir, "embedding-providers.yml")
	provYAML := `
default_provider: local-ollama
providers:
  local-ollama:
    type: ollama
    endpoint: http://localhost:11434
    model: nomic-embed-text
    dimensions: 768
    local_only: true
  gemini-public:
    type: gemini
    endpoint: https://generativelanguage.googleapis.com/v1beta
    model: text-embedding-004
    dimensions: 768
    api_key_env: GEMINI_API_KEY
    local_only: false
`
	if err := os.WriteFile(provPath, []byte(provYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	provCfg, err := config.LoadProvidersConfig(provPath)
	if err != nil {
		t.Fatalf("LoadProvidersConfig() error: %v", err)
	}

	canonicalPublic, err := filepath.EvalSymlinks(repoPublic)
	if err != nil {
		t.Fatal(err)
	}

	appCfg := config.DefaultAppConfig()
	appCfg.Repos = map[string]config.RepoRule{
		canonicalPublic: {
			AllowRemote: true,
			Provider:    "gemini-public",
		},
	}

	t.Run("private repo defaults to local provider", func(t *testing.T) {
		res, err := config.ResolveProvider(appCfg, provCfg, repoPrivate, "", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Name != "local-ollama" || !res.Spec.LocalOnly {
			t.Fatalf("got %+v, want local-ollama", res)
		}
	})

	t.Run("private repo blocks remote provider without opt-in", func(t *testing.T) {
		_, err := config.ResolveProvider(appCfg, provCfg, repoPrivate, "gemini-public", false)
		if !errors.Is(err, config.ErrRemoteProviderBlocked) {
			t.Fatalf("expected ErrRemoteProviderBlocked, got %v", err)
		}
	})

	t.Run("private repo allows remote provider when --allow-remote passed", func(t *testing.T) {
		res, err := config.ResolveProvider(appCfg, provCfg, repoPrivate, "gemini-public", true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Name != "gemini-public" {
			t.Fatalf("got provider %q, want gemini-public", res.Name)
		}
	})

	t.Run("public repo configured with allow_remote uses its configured remote provider", func(t *testing.T) {
		res, err := config.ResolveProvider(appCfg, provCfg, repoPublic, "", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Name != "gemini-public" {
			t.Fatalf("got provider %q, want gemini-public", res.Name)
		}
	})
}

func TestWriteDefaultFilesCreatesAndRespectsForceFlag(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "ctx-builder")

	written, err := config.WriteDefaultFiles(cfgDir, false)
	if err != nil {
		t.Fatalf("WriteDefaultFiles() error: %v", err)
	}
	if len(written) != 2 {
		t.Fatalf("expected 2 files written, got %d (%v)", len(written), written)
	}

	// Verify generated files parse cleanly back through loaders.
	if _, err := config.LoadAppConfig(filepath.Join(cfgDir, config.AppConfigFilename)); err != nil {
		t.Fatalf("generated config.yml failed to load: %v", err)
	}
	if _, err := config.LoadProvidersConfig(filepath.Join(cfgDir, config.ProvidersConfigFilename)); err != nil {
		t.Fatalf("generated embedding-providers.yml failed to load: %v", err)
	}

	// Second call without force should skip existing files without overwriting.
	writtenAgain, err := config.WriteDefaultFiles(cfgDir, false)
	if err != nil {
		t.Fatalf("second WriteDefaultFiles(force=false) error: %v", err)
	}
	if len(writtenAgain) != 0 {
		t.Fatalf("expected 0 files overwritten without force, got %v", writtenAgain)
	}

	// With force=true, both files should be rewritten.
	forced, err := config.WriteDefaultFiles(cfgDir, true)
	if err != nil {
		t.Fatalf("WriteDefaultFiles(force=true) error: %v", err)
	}
	if len(forced) != 2 {
		t.Fatalf("expected 2 files rewritten with force, got %v", forced)
	}
}

func TestWorkspacesDiscoverNestedAndEnforceStrictPrivacyAcrossMembers(t *testing.T) {
	umbrella := t.TempDir()
	repoA := filepath.Join(umbrella, "service-a")
	repoB := filepath.Join(umbrella, "lib-b")
	if err := os.MkdirAll(filepath.Join(repoA, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoB, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Hidden dot-directory with .git must be ignored.
	if err := os.MkdirAll(filepath.Join(umbrella, ".stubs", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	discovered, err := config.DiscoverNestedRepos(umbrella)
	if err != nil {
		t.Fatalf("DiscoverNestedRepos() error: %v", err)
	}
	if len(discovered) != 2 || discovered[0].Alias != "lib-b" || discovered[1].Alias != "service-a" {
		t.Fatalf("unexpected discovered repos: %+v", discovered)
	}

	// Single-repo path pointing at a real git repo returns nil from DiscoverNestedRepos.
	singleDisc, err := config.DiscoverNestedRepos(repoA)
	if err != nil || len(singleDisc) != 0 {
		t.Fatalf("expected 0 nested repos for git root, got %+v err=%v", singleDisc, err)
	}

	// Privacy guard must fail closed if even ONE member lacks allow_remote.
	canonA, _ := config.CanonicalRepoPath(repoA)
	appCfg := config.DefaultAppConfig()
	appCfg.Repos = map[string]config.RepoRule{
		canonA: {AllowRemote: true},
	}
	provCfg := config.DefaultProvidersConfig()
	if _, err := config.ResolveWorkspaceProvider(appCfg, provCfg, discovered, "gemini-public", false); !errors.Is(err, config.ErrRemoteProviderBlocked) {
		t.Fatalf("expected ErrRemoteProviderBlocked when one workspace member is local_only, got %v", err)
	}
	if res, err := config.ResolveWorkspaceProvider(appCfg, provCfg, discovered, "local-ollama", false); err != nil || res.Name != "local-ollama" {
		t.Fatalf("expected local-ollama allowed for workspace, got %+v err=%v", res, err)
	}
}
