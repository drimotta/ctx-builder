package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DiscoverNestedRepos inspects dir and, if dir itself is not a git repository,
// returns any immediate non-hidden child directories that contain a `.git`
// directory or worktree pointer file.
//
// Auto-discovering nested git repositories lets umbrella directories (like a
// folder containing sibling services and libraries) participate in federated
// multi-repo indexing and composite eval snapshots without extra config.
func DiscoverNestedRepos(dir string) ([]WorkspaceMember, error) {
	canonical, err := CanonicalRepoPath(dir)
	if err != nil {
		return nil, err
	}
	if hasGitMarker(canonical) {
		return nil, nil
	}
	entries, err := os.ReadDir(canonical)
	if err != nil {
		return nil, err
	}
	var members []WorkspaceMember
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		child := filepath.Join(canonical, name)
		if hasGitMarker(child) {
			canonChild, err := CanonicalRepoPath(child)
			if err != nil {
				return nil, err
			}
			members = append(members, WorkspaceMember{
				Alias:    name,
				RepoRoot: canonChild,
			})
		}
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].Alias < members[j].Alias
	})
	return members, nil
}

// ResolveWorkspaceMembers resolves the target repositories from a named
// workspace in config.yml, an explicit multi-repo list, or a single repo/umbrella
// path (auto-discovering nested git repos when the path is a non-git umbrella).
func ResolveWorkspaceMembers(appCfg AppConfig, workspaceName string, repoPaths []string) ([]WorkspaceMember, error) {
	if strings.TrimSpace(workspaceName) != "" {
		ws, ok := appCfg.Workspaces[workspaceName]
		if !ok {
			return nil, fmt.Errorf("unknown workspace %q in config.yml", workspaceName)
		}
		if len(ws.Repos) == 0 {
			return nil, fmt.Errorf("workspace %q defines no repositories", workspaceName)
		}
		members := make([]WorkspaceMember, 0, len(ws.Repos))
		for alias, p := range ws.Repos {
			canon, err := CanonicalRepoPath(p)
			if err != nil {
				return nil, fmt.Errorf("workspace %q repo %q: %w", workspaceName, alias, err)
			}
			members = append(members, WorkspaceMember{Alias: alias, RepoRoot: canon})
		}
		sort.Slice(members, func(i, j int) bool {
			return members[i].Alias < members[j].Alias
		})
		return members, nil
	}

	if len(repoPaths) == 0 {
		repoPaths = []string{"."}
	}
	if len(repoPaths) == 1 {
		nested, err := DiscoverNestedRepos(repoPaths[0])
		if err == nil && len(nested) >= 2 {
			return nested, nil
		}
		canon, err := CanonicalRepoPath(repoPaths[0])
		if err != nil {
			return nil, err
		}
		return []WorkspaceMember{{Alias: defaultAliasForPath(canon), RepoRoot: canon}}, nil
	}

	usedAliases := make(map[string]int)
	members := make([]WorkspaceMember, 0, len(repoPaths))
	for _, raw := range repoPaths {
		canon, err := CanonicalRepoPath(raw)
		if err != nil {
			return nil, err
		}
		alias := defaultAliasForPath(canon)
		usedAliases[alias]++
		if usedAliases[alias] > 1 {
			alias = fmt.Sprintf("%s-%d", alias, usedAliases[alias])
		}
		members = append(members, WorkspaceMember{Alias: alias, RepoRoot: canon})
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].Alias < members[j].Alias
	})
	return members, nil
}

// ResolveWorkspaceProvider selects the embedding provider for a multi-repo
// workspace while enforcing fail-closed privacy across every member repository:
// a non-local provider is rejected unless allowRemoteFlag is true or every
// member repo explicitly opts in via config.yml.
func ResolveWorkspaceProvider(
	appCfg AppConfig,
	provCfg ProvidersConfig,
	members []WorkspaceMember,
	providerFlag string,
	allowRemoteFlag bool,
) (ResolvedProvider, error) {
	if len(members) == 0 {
		return ResolvedProvider{}, fmt.Errorf("workspace has no repositories")
	}
	var resolved ResolvedProvider
	for i, m := range members {
		res, err := ResolveProvider(appCfg, provCfg, m.RepoRoot, providerFlag, allowRemoteFlag)
		if err != nil {
			return ResolvedProvider{}, fmt.Errorf("workspace member %q (%s): %w", m.Alias, m.RepoRoot, err)
		}
		if i == 0 {
			resolved = res
		}
	}
	return resolved, nil
}

func hasGitMarker(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func defaultAliasForPath(canonical string) string {
	base := filepath.Base(canonical)
	if strings.EqualFold(base, "src") {
		parent := filepath.Base(filepath.Dir(canonical))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			return parent
		}
	}
	return base
}
