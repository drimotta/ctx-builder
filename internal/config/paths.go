package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
)

// EnvLookup abstracts os.LookupEnv so path precedence rules are deterministically
// unit-tested without mutating process-wide environment variables.
type EnvLookup func(key string) (string, bool)

// ResolveConfigDir determines where config.yml and embedding-providers.yml live.
// Precedence: explicit flag override > CTX_BUILDER_CONFIG_DIR > XDG_CONFIG_HOME > ~/.config/ctx-builder.
func ResolveConfigDir(override string, env EnvLookup, home string) string {
	if strings.TrimSpace(override) != "" {
		return filepath.Clean(override)
	}
	if v, ok := env("CTX_BUILDER_CONFIG_DIR"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(v)
	}
	if xdg, ok := env("XDG_CONFIG_HOME"); ok && strings.TrimSpace(xdg) != "" {
		return filepath.Join(filepath.Clean(xdg), "ctx-builder")
	}
	return filepath.Join(home, ".config", "ctx-builder")
}

// ResolveDataDir determines the external directory that stores per-worktree SQLite
// indexes and the shared embedding cache.
// Precedence: flag override > CTX_BUILDER_DATA_DIR > config.yml storage.data_dir > XDG_DATA_HOME > ~/.local/share/ctx-builder.
func ResolveDataDir(override string, cfg AppConfig, env EnvLookup, home string) string {
	if strings.TrimSpace(override) != "" {
		return filepath.Clean(override)
	}
	if v, ok := env("CTX_BUILDER_DATA_DIR"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(v)
	}
	if strings.TrimSpace(cfg.Storage.DataDir) != "" {
		return filepath.Clean(cfg.Storage.DataDir)
	}
	if xdg, ok := env("XDG_DATA_HOME"); ok && strings.TrimSpace(xdg) != "" {
		return filepath.Join(filepath.Clean(xdg), "ctx-builder")
	}
	return filepath.Join(home, ".local", "share", "ctx-builder")
}

// CanonicalRepoPath resolves repoPath to a cleaned absolute path and follows
// symlinks when the directory exists on disk.
// Resolving symlinks (for example /var -> /private/var on macOS) ensures the same
// worktree always hashes to the same database filename and matches config.yml repo rules.
func CanonicalRepoPath(repoPath string) (string, error) {
	if strings.TrimSpace(repoPath) == "" {
		return "", fmt.Errorf("repository path must not be empty")
	}
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path for %q: %w", repoPath, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Fall back to cleaned absolute path if the path does not exist yet
		// (e.g. unit tests or pre-creation config rules).
		return filepath.Clean(abs), nil
	}
	return filepath.Clean(resolved), nil
}

// WorktreeIndexPath returns the external SQLite database path for a specific repository
// or git worktree: <dataDir>/indexes/<slug>-<sha256(canonicalPath)[:12]>.db.
// Including a 12-hex-character path hash prevents collisions between sibling worktrees
// or distinct repositories that share the same leaf directory name (such as "src").
func WorktreeIndexPath(dataDir, repoPath string) (string, error) {
	canonical, err := CanonicalRepoPath(repoPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	shortHash := hex.EncodeToString(sum[:])[:12]
	base := filepath.Base(canonical)
	// When repositories follow the `<project>/src` layout, prefixing the parent
	// directory name makes external SQLite filenames human-identifiable.
	if strings.EqualFold(base, "src") {
		parent := filepath.Base(filepath.Dir(canonical))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			base = parent + "-" + base
		}
	}
	slug := sanitizeSlug(base)
	filename := fmt.Sprintf("%s-%s.db", slug, shortHash)
	return filepath.Join(filepath.Clean(dataDir), "indexes", filename), nil
}

// EmbeddingCachePath returns the path to the shared content-addressed embedding cache
// database used across all repositories and sibling git worktrees.
func EmbeddingCachePath(dataDir string) string {
	return filepath.Join(filepath.Clean(dataDir), "embeddings.db")
}

// sanitizeSlug converts a directory basename into a safe, readable filename prefix.
func sanitizeSlug(base string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "repo"
	}
	return slug
}
