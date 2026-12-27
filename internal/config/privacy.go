package config

import (
	"errors"
	"fmt"
	"strings"
)

// ErrRemoteProviderBlocked is returned when a non-local embedding provider is
// selected for a repository that has not explicitly opted into remote embeddings.
var ErrRemoteProviderBlocked = errors.New("remote embedding provider blocked by local_only privacy guard")

// ResolvedProvider pairs the selected provider profile name with its specification.
type ResolvedProvider struct {
	Name string
	Spec ProviderSpec
}

// ResolveProvider selects the effective embedding provider for repoPath and enforces
// the local_only privacy guard.
// Selection precedence: explicit providerFlag > per-repo config rule > providers default_provider.
// Any provider with LocalOnly == false requires either a matching repo rule with
// AllowRemote == true or an explicit allowRemoteFlag from the caller so private or
// red-team repositories cannot accidentally exfiltrate code comments.
func ResolveProvider(
	appCfg AppConfig,
	provCfg ProvidersConfig,
	repoPath string,
	providerFlag string,
	allowRemoteFlag bool,
) (ResolvedProvider, error) {
	canonicalRepo, err := CanonicalRepoPath(repoPath)
	if err != nil {
		return ResolvedProvider{}, err
	}

	rule := lookupRepoRule(appCfg.Repos, canonicalRepo)

	name := strings.TrimSpace(providerFlag)
	if name == "" {
		name = strings.TrimSpace(rule.Provider)
	}
	if name == "" {
		name = strings.TrimSpace(provCfg.DefaultProvider)
	}

	spec, ok := provCfg.Providers[name]
	if !ok {
		return ResolvedProvider{}, fmt.Errorf("unknown embedding provider %q", name)
	}

	if !spec.LocalOnly && !allowRemoteFlag && !rule.AllowRemote {
		return ResolvedProvider{}, fmt.Errorf(
			"%w: provider %q (type=%s) is not local_only; opt in via repos[%q].allow_remote=true in config.yml or pass --allow-remote",
			ErrRemoteProviderBlocked,
			name,
			spec.Type,
			canonicalRepo,
		)
	}

	return ResolvedProvider{
		Name: name,
		Spec: spec,
	}, nil
}

// lookupRepoRule matches a canonical repo path against configured rules, also
// canonicalizing rule keys so symlink aliases (like /var vs /private/var) match reliably.
func lookupRepoRule(repos map[string]RepoRule, canonicalRepo string) RepoRule {
	if rule, ok := repos[canonicalRepo]; ok {
		return rule
	}
	for k, rule := range repos {
		if ck, err := CanonicalRepoPath(k); err == nil && ck == canonicalRepo {
			return rule
		}
	}
	return RepoRule{}
}
