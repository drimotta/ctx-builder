package parser

import (
	"bufio"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

// WalkedFile describes a candidate source file discovered in a repository worktree.
type WalkedFile struct {
	RelPath  string
	AbsPath  string
	Language domain.Language
	MtimeNS  int64
	ByteSize int64
}

type ignoreRule struct {
	baseDir  string // POSIX relative dir where rule was declared ("" for root)
	pattern  string
	dirOnly  bool
	negated  bool
	anchored bool
}

// WalkRepo scans root for supported source files while honoring .git skipping,
// nested .gitignore rules, and extraIgnore glob patterns from config.yml.
// Returning sorted POSIX-relative paths guarantees deterministic indexing and tests.
func WalkRepo(root string, extraIgnore []string, registry *Registry) ([]WalkedFile, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}

	rules := make([]ignoreRule, 0, len(extraIgnore))
	for _, pat := range extraIgnore {
		if r, ok := parseIgnoreLine("", pat); ok {
			rules = append(rules, r)
		}
	}

	// Keep a stack of rule counts per directory depth so nested .gitignore files
	// apply strictly to their subtree.
	var files []WalkedFile
	err = walkDir(absRoot, "", rules, registry, &files)
	if err != nil {
		return nil, err
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files, nil
}

func walkDir(absRoot, relDir string, inherited []ignoreRule, registry *Registry, out *[]WalkedFile) error {
	currAbs := absRoot
	if relDir != "" {
		currAbs = filepath.Join(absRoot, filepath.FromSlash(relDir))
	}

	rules := inherited
	if localRules := loadGitignoreFile(filepath.Join(currAbs, ".gitignore"), relDir); len(localRules) > 0 {
		rules = append(append([]ignoreRule(nil), inherited...), localRules...)
	}

	entries, err := os.ReadDir(currAbs)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		isDir := entry.IsDir()
		// Skip hidden dot-directories (.git, .stubs, .venv, .cache, etc.) so
		// tool metadata and stub directories never pollute repository indexes.
		if isDir && strings.HasPrefix(name, ".") {
			continue
		}

		relPath := name
		if relDir != "" {
			relPath = relDir + "/" + name
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			// Skip symlinks to prevent directory cycles and out-of-repo traversal.
			continue
		}

		if isIgnored(relPath, isDir, rules) {
			continue
		}

		if isDir {
			if err := walkDir(absRoot, relPath, rules, registry, out); err != nil {
				return err
			}
			continue
		}

		pack, ok := registry.ForPath(relPath)
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		*out = append(*out, WalkedFile{
			RelPath:  relPath,
			AbsPath:  filepath.Join(absRoot, filepath.FromSlash(relPath)),
			Language: pack.Language(),
			MtimeNS:  info.ModTime().UnixNano(),
			ByteSize: info.Size(),
		})
	}
	return nil
}

func loadGitignoreFile(filePath, baseDir string) []ignoreRule {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	var rules []ignoreRule
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if r, ok := parseIgnoreLine(baseDir, scanner.Text()); ok {
			rules = append(rules, r)
		}
	}
	return rules
}

func parseIgnoreLine(baseDir, raw string) (ignoreRule, bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	r := ignoreRule{baseDir: baseDir}
	if strings.HasPrefix(line, "!") {
		r.negated = true
		line = strings.TrimPrefix(line, "!")
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	if strings.HasPrefix(line, "/") {
		r.anchored = true
		line = strings.TrimPrefix(line, "/")
	}
	if line == "" {
		return ignoreRule{}, false
	}
	r.pattern = line
	return r, true
}

func isIgnored(relPath string, isDir bool, rules []ignoreRule) bool {
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			// A directory rule like "ignored_dir/" skips the directory itself before
			// recursing, so individual files underneath never reach this check.
			continue
		}
		if matchIgnoreRule(relPath, r) {
			ignored = !r.negated
		}
	}
	return ignored
}

func matchIgnoreRule(relPath string, r ignoreRule) bool {
	target := relPath
	if r.baseDir != "" {
		prefix := r.baseDir + "/"
		if !strings.HasPrefix(relPath, prefix) {
			return false
		}
		target = strings.TrimPrefix(relPath, prefix)
	}

	pat := r.pattern
	if strings.Contains(pat, "**") {
		return matchDoubleStar(pat, target)
	}
	if r.anchored || strings.Contains(pat, "/") {
		matched, _ := path.Match(pat, target)
		return matched
	}
	matched, _ := path.Match(pat, path.Base(target))
	return matched
}

// matchDoubleStar evaluates gitignore/config globs containing "**" (such as "**/vendor/**")
// against POSIX-normalized relative paths.
func matchDoubleStar(pattern, target string) bool {
	// Normalize leading "**/" and trailing "/**" segments cleanly.
	p := pattern
	if strings.HasPrefix(p, "**/") {
		rest := strings.TrimPrefix(p, "**/")
		if matchDoubleStar(rest, target) {
			return true
		}
		parts := strings.Split(target, "/")
		for i := 1; i < len(parts); i++ {
			if matchDoubleStar(rest, strings.Join(parts[i:], "/")) {
				return true
			}
		}
		return false
	}
	if strings.HasSuffix(p, "/**") {
		prefix := strings.TrimSuffix(p, "/**")
		if target == prefix || strings.HasPrefix(target, prefix+"/") {
			return true
		}
		matched, _ := path.Match(prefix, target)
		return matched
	}
	if idx := strings.Index(p, "/**/"); idx >= 0 {
		head := p[:idx]
		tail := p[idx+4:]
		if !strings.HasPrefix(target, head+"/") {
			return false
		}
		rem := strings.TrimPrefix(target, head+"/")
		return matchDoubleStar("**/"+tail, rem)
	}
	matched, _ := path.Match(p, target)
	return matched
}
