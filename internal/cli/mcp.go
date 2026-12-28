package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"softwares.drimotta.dev/ctx-builder/internal/mcp"
)

const (
	mcpServerVersion = "0.1.0"
	// defaultMCPQueryBudget caps omitted MCP budgets at 4000 tokens so coding
	// harnesses keep context bundles inline instead of offloading 1500-line
	// outputs to temporary files that agents skip reading.
	defaultMCPQueryBudget = 4000
)

func newMCPCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run a stdio Model Context Protocol (MCP) server exposing ctx-builder tools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			backend := &mcpBackend{
				deps:     deps,
				defaults: *flags,
			}
			srv := mcp.NewServer(backend, mcpServerVersion)
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

// mcpBackend adapts the CLI's dependency-injected services and privacy-checked
// runtime resolution to the internal/mcp.Backend interface.
//
// RuntimeContext is resolved per tool call rather than once at server startup
// so a single long-lived MCP process can serve multiple repositories/worktrees
// and immediately pick up changes to config.yml or embedding-providers.yml.
type mcpBackend struct {
	deps     Dependencies
	defaults globalFlags
}

func (b *mcpBackend) resolve(repo string, repos []string, workspace, provider string, allowRemote bool) (RuntimeContext, error) {
	f := b.defaults
	if strings.TrimSpace(repo) != "" {
		f.repoPath = repo
	}
	if len(repos) > 0 {
		f.repos = repos
	}
	if strings.TrimSpace(workspace) != "" {
		f.workspace = workspace
	}
	if strings.TrimSpace(provider) != "" {
		f.provider = provider
	}
	if allowRemote {
		f.allowRemote = true
	}
	return resolveRuntime(b.deps, f)
}

func (b *mcpBackend) Query(ctx context.Context, p mcp.QueryParams) (string, error) {
	rt, err := b.resolve(p.Repo, p.Repos, p.Workspace, p.Provider, p.AllowRemote)
	if err != nil {
		return "", err
	}
	if b.deps.Querier == nil {
		return "", fmt.Errorf("%w: query", ErrNotImplemented)
	}
	return b.deps.Querier.Query(ctx, buildQueryRequest(rt, p))
}

func (b *mcpBackend) Explain(ctx context.Context, p mcp.QueryParams) (string, error) {
	rt, err := b.resolve(p.Repo, p.Repos, p.Workspace, p.Provider, p.AllowRemote)
	if err != nil {
		return "", err
	}
	if b.deps.Explainer == nil {
		return "", fmt.Errorf("%w: explain", ErrNotImplemented)
	}
	return b.deps.Explainer.Explain(ctx, buildQueryRequest(rt, p))
}

func (b *mcpBackend) Index(ctx context.Context, p mcp.IndexParams) (string, error) {
	rt, err := b.resolve(p.Repo, p.Repos, p.Workspace, p.Provider, p.AllowRemote)
	if err != nil {
		return "", err
	}
	if b.deps.Indexer == nil {
		return "", fmt.Errorf("%w: index", ErrNotImplemented)
	}
	return b.deps.Indexer.Index(ctx, IndexRequest{
		Runtime: rt,
		Full:    p.Full,
	})
}

func (b *mcpBackend) Status(ctx context.Context, p mcp.StatusParams) (string, error) {
	rt, err := b.resolve(p.Repo, p.Repos, p.Workspace, p.Provider, p.AllowRemote)
	if err != nil {
		return "", err
	}
	return formatStatus(ctx, b.deps, rt)
}

func buildQueryRequest(rt RuntimeContext, p mcp.QueryParams) QueryRequest {
	budget := rt.AppConfig.Defaults.Budget
	if budget <= 0 || budget > defaultMCPQueryBudget {
		budget = defaultMCPQueryBudget
	}
	if p.Budget > 0 {
		budget = p.Budget
	}
	format := rt.AppConfig.Defaults.Format
	if strings.TrimSpace(p.Format) != "" {
		format = p.Format
	}
	depth := rt.AppConfig.Defaults.Depth
	if p.Depth > 0 {
		depth = p.Depth
	}
	autoIndex := rt.AppConfig.Defaults.AutoIndex
	if p.AutoIndex != nil {
		autoIndex = *p.AutoIndex
	}

	return QueryRequest{
		Runtime:   rt,
		RawQuery:  p.Query,
		Budget:    budget,
		Format:    format,
		Depth:     depth,
		Compact:   p.Compact,
		AutoIndex: autoIndex,
	}
}
