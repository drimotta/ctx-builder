// Package cli defines the Cobra command hierarchy and I/O wiring for ctx-builder.
// Business logic lives in dedicated internal packages behind narrow service
// interfaces so every command stays thin, composable, and directly unit-testable.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"softwares.drimotta.dev/ctx-builder/internal/config"
)

// ErrNotImplemented indicates a subcommand whose backing pipeline belongs to a
// later delivery milestone.
var ErrNotImplemented = errors.New("command pipeline not yet implemented")

// WorkspaceMemberRuntime pairs one federated repository member with its
// resolved external SQLite index path.
type WorkspaceMemberRuntime struct {
	Alias       string
	RepoRoot    string
	IndexDBPath string
}

// RuntimeContext holds resolved harness paths and privacy-validated settings for
// a single CLI invocation (single-repo or federated multi-repo workspace).
type RuntimeContext struct {
	ConfigDir          string
	DataDir            string
	RepoRoot           string
	IndexDBPath        string
	WorkspaceName      string
	Members            []WorkspaceMemberRuntime
	EmbeddingCachePath string
	AppConfig          config.AppConfig
	ProvidersConfig    config.ProvidersConfig
	Provider           config.ResolvedProvider
}

// IndexRequest carries parameters for indexing a repository worktree.
type IndexRequest struct {
	Runtime RuntimeContext
	Full    bool
}

// QueryRequest carries parameters for building a token-budgeted context bundle.
// RawQuery is intentionally preserved verbatim so upstream or sibling tools own
// any log sanitization or auxiliary trace/database enrichment.
type QueryRequest struct {
	Runtime   RuntimeContext
	RawQuery  string
	Budget    int
	Format    string
	Depth     int
	Compact   bool
	AutoIndex bool
}

// Indexer executes repository AST parsing and incremental vector/FTS5 indexing.
type Indexer interface {
	Index(ctx context.Context, req IndexRequest) (string, error)
}

// Querier executes hybrid retrieval, AST graph expansion, packing, and formatting.
type Querier interface {
	Query(ctx context.Context, req QueryRequest) (string, error)
}

// Explainer reports detailed retrieval scores, RRF ranks, and budget cutoffs.
type Explainer interface {
	Explain(ctx context.Context, req QueryRequest) (string, error)
}

// StatusProvider inspects an existing worktree index for file, symbol, and staleness stats.
type StatusProvider interface {
	Status(ctx context.Context, rt RuntimeContext) (string, error)
}

// Dependencies injects I/O streams, environment hooks, and application services
// into the CLI command tree.
type Dependencies struct {
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	LookupEnv      config.EnvLookup
	HomeDir        string
	Indexer        Indexer
	Querier        Querier
	Explainer      Explainer
	StatusProvider StatusProvider
}

type globalFlags struct {
	configDir   string
	dataDir     string
	repoPath    string
	repos       []string
	workspace   string
	provider    string
	allowRemote bool
}

// NewRootCmd constructs the root ctx-builder Cobra command and all subcommands.
func NewRootCmd(deps Dependencies) *cobra.Command {
	deps = normalizeDeps(deps)
	var flags globalFlags

	root := &cobra.Command{
		Use:           "ctx-builder",
		Short:         "Build token-budgeted coding context from natural language work items",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetIn(deps.Stdin)
	root.SetOut(deps.Stdout)
	root.SetErr(deps.Stderr)

	pf := root.PersistentFlags()
	pf.StringVar(&flags.configDir, "config-dir", "", "override harness config directory")
	pf.StringVar(&flags.dataDir, "data-dir", "", "override external SQLite data directory")
	pf.StringVar(&flags.repoPath, "repo", ".", "target repository, git worktree, or multi-repo umbrella path")
	pf.StringSliceVar(&flags.repos, "repos", nil, "comma-separated or repeated repository paths for federated multi-repo queries")
	pf.StringVar(&flags.workspace, "workspace", "", "named multi-repo workspace declared in config.yml")
	pf.StringVar(&flags.provider, "provider", "", "named embedding provider from embedding-providers.yml")
	pf.BoolVar(&flags.allowRemote, "allow-remote", false, "explicitly permit non-local embedding providers for this run")

	root.AddCommand(
		newInitCmd(deps, &flags),
		newStatusCmd(deps, &flags),
		newIndexCmd(deps, &flags),
		newQueryCmd(deps, &flags),
		newExplainCmd(deps, &flags),
		newMCPCmd(deps, &flags),
	)
	return root
}

func normalizeDeps(deps Dependencies) Dependencies {
	if deps.Stdin == nil {
		deps.Stdin = os.Stdin
	}
	if deps.Stdout == nil {
		deps.Stdout = os.Stdout
	}
	if deps.Stderr == nil {
		deps.Stderr = os.Stderr
	}
	if deps.LookupEnv == nil {
		deps.LookupEnv = os.LookupEnv
	}
	if deps.HomeDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			deps.HomeDir = home
		}
	}
	return deps
}

func resolveRuntime(deps Dependencies, flags globalFlags) (RuntimeContext, error) {
	cfgDir := config.ResolveConfigDir(flags.configDir, deps.LookupEnv, deps.HomeDir)
	appCfg, err := config.LoadAppConfig(filepath.Join(cfgDir, config.AppConfigFilename))
	if err != nil {
		return RuntimeContext{}, err
	}
	provCfg, err := config.LoadProvidersConfig(filepath.Join(cfgDir, config.ProvidersConfigFilename))
	if err != nil {
		return RuntimeContext{}, err
	}
	dataDir := config.ResolveDataDir(flags.dataDir, appCfg, deps.LookupEnv, deps.HomeDir)

	repoInputs := flags.repos
	if len(repoInputs) == 0 {
		repoInputs = []string{flags.repoPath}
	}
	members, err := config.ResolveWorkspaceMembers(appCfg, flags.workspace, repoInputs)
	if err != nil {
		return RuntimeContext{}, err
	}
	resolvedProv, err := config.ResolveWorkspaceProvider(appCfg, provCfg, members, flags.provider, flags.allowRemote)
	if err != nil {
		return RuntimeContext{}, err
	}

	memberRuntimes := make([]WorkspaceMemberRuntime, len(members))
	for i, m := range members {
		idxPath, err := config.WorktreeIndexPath(dataDir, m.RepoRoot)
		if err != nil {
			return RuntimeContext{}, err
		}
		memberRuntimes[i] = WorkspaceMemberRuntime{
			Alias:       m.Alias,
			RepoRoot:    m.RepoRoot,
			IndexDBPath: idxPath,
		}
	}

	primaryRepo := memberRuntimes[0].RepoRoot
	primaryDB := memberRuntimes[0].IndexDBPath
	wsName := strings.TrimSpace(flags.workspace)
	if len(memberRuntimes) > 1 {
		if wsName == "" {
			if len(flags.repos) > 0 {
				wsName = "federated"
			} else if canon, err := config.CanonicalRepoPath(flags.repoPath); err == nil {
				primaryRepo = canon
				wsName = filepath.Base(canon)
			}
		}
	}

	return RuntimeContext{
		ConfigDir:          cfgDir,
		DataDir:            dataDir,
		RepoRoot:           primaryRepo,
		IndexDBPath:        primaryDB,
		WorkspaceName:      wsName,
		Members:            memberRuntimes,
		EmbeddingCachePath: config.EmbeddingCachePath(dataDir),
		AppConfig:          appCfg,
		ProvidersConfig:    provCfg,
		Provider:           resolvedProv,
	}, nil
}

func newInitCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create default harness config.yml and embedding-providers.yml",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgDir := config.ResolveConfigDir(flags.configDir, deps.LookupEnv, deps.HomeDir)
			written, err := config.WriteDefaultFiles(cfgDir, force)
			if err != nil {
				return err
			}
			if len(written) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "config already initialized in %s (use --force to overwrite)\n", cfgDir)
				return nil
			}
			for _, p := range written {
				fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n", p)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing configuration files")
	return cmd
}

func newStatusCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show resolved repository paths, external DB status, and embedding provider",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rt, err := resolveRuntime(deps, *flags)
			if err != nil {
				return err
			}
			text, err := formatStatus(cmd.Context(), deps, rt)
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), text)
			return err
		},
	}
}

func formatStatus(ctx context.Context, deps Dependencies, rt RuntimeContext) (string, error) {
	var out strings.Builder
	if len(rt.Members) > 1 {
		fmt.Fprintf(&out, "workspace:       %s (%d repos)\n", rt.WorkspaceName, len(rt.Members))
		for _, m := range rt.Members {
			idxStatus := "not indexed"
			if info, statErr := os.Stat(m.IndexDBPath); statErr == nil {
				idxStatus = fmt.Sprintf("indexed (%d bytes)", info.Size())
			}
			fmt.Fprintf(&out, "  - %-16s %s -> %s (%s)\n", m.Alias, m.RepoRoot, m.IndexDBPath, idxStatus)
		}
		fmt.Fprintf(&out, "config_dir:      %s\n", rt.ConfigDir)
		fmt.Fprintf(&out, "embedding_cache: %s\n", rt.EmbeddingCachePath)
		fmt.Fprintf(&out, "provider:        %s (type=%s, model=%s, local_only=%t)\n",
			rt.Provider.Name, rt.Provider.Spec.Type, rt.Provider.Spec.Model, rt.Provider.Spec.LocalOnly)
	} else {
		indexStatus := "not indexed"
		if info, statErr := os.Stat(rt.IndexDBPath); statErr == nil {
			indexStatus = fmt.Sprintf("indexed (%d bytes)", info.Size())
		}
		fmt.Fprintf(&out, "repo:            %s\n", rt.RepoRoot)
		fmt.Fprintf(&out, "config_dir:      %s\n", rt.ConfigDir)
		fmt.Fprintf(&out, "index_db:        %s (%s)\n", rt.IndexDBPath, indexStatus)
		fmt.Fprintf(&out, "embedding_cache: %s\n", rt.EmbeddingCachePath)
		fmt.Fprintf(&out, "provider:        %s (type=%s, model=%s, local_only=%t)\n",
			rt.Provider.Name, rt.Provider.Spec.Type, rt.Provider.Spec.Model, rt.Provider.Spec.LocalOnly)
	}
	if deps.StatusProvider != nil {
		extra, err := deps.StatusProvider.Status(ctx, rt)
		if err != nil {
			return "", err
		}
		if extra != "" {
			out.WriteString(extra)
		}
	}
	return out.String(), nil
}

func newIndexCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	var full bool
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Incrementally parse and embed the target repository",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rt, err := resolveRuntime(deps, *flags)
			if err != nil {
				return err
			}
			if deps.Indexer == nil {
				return fmt.Errorf("%w: index", ErrNotImplemented)
			}
			summary, err := deps.Indexer.Index(cmd.Context(), IndexRequest{
				Runtime: rt,
				Full:    full,
			})
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), summary)
			return err
		},
	}
	cmd.Flags().BoolVar(&full, "full", false, "rebuild the repository index from scratch")
	return cmd
}

func newQueryCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	var (
		filePath  string
		budget    int
		format    string
		depth     int
		compact   bool
		autoIndex bool
	)
	cmd := &cobra.Command{
		Use:   "query [text]",
		Short: "Build a token-budgeted context bundle from stdin, a file, or inline text",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := resolveRuntime(deps, *flags)
			if err != nil {
				return err
			}
			rawQuery, err := readRawQuery(cmd.InOrStdin(), filePath, args)
			if err != nil {
				return err
			}

			effectiveBudget := rt.AppConfig.Defaults.Budget
			if cmd.Flags().Changed("budget") {
				effectiveBudget = budget
			}
			effectiveFormat := rt.AppConfig.Defaults.Format
			if cmd.Flags().Changed("format") {
				effectiveFormat = format
			}
			effectiveDepth := rt.AppConfig.Defaults.Depth
			if cmd.Flags().Changed("depth") {
				effectiveDepth = depth
			}
			effectiveAutoIndex := rt.AppConfig.Defaults.AutoIndex
			if cmd.Flags().Changed("auto-index") {
				effectiveAutoIndex = autoIndex
			}

			if deps.Querier == nil {
				return fmt.Errorf("%w: query", ErrNotImplemented)
			}
			output, err := deps.Querier.Query(cmd.Context(), QueryRequest{
				Runtime:   rt,
				RawQuery:  rawQuery,
				Budget:    effectiveBudget,
				Format:    effectiveFormat,
				Depth:     effectiveDepth,
				Compact:   compact,
				AutoIndex: effectiveAutoIndex,
			})
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), output)
			return err
		},
	}
	cmd.Flags().StringVarP(&filePath, "file", "f", "", "read raw query text from a file")
	cmd.Flags().IntVar(&budget, "budget", 0, "maximum token budget for the output context bundle")
	cmd.Flags().StringVar(&format, "format", "", "output format: xml, md, or json")
	cmd.Flags().IntVar(&depth, "depth", 0, "AST graph expansion hop depth")
	cmd.Flags().BoolVar(&compact, "compact", false, "emit symbol map, dependency edges, and signatures only (omit full bodies and skeletons)")
	cmd.Flags().BoolVar(&autoIndex, "auto-index", true, "refresh stale files before querying")
	return cmd
}

func newExplainCmd(deps Dependencies, flags *globalFlags) *cobra.Command {
	var filePath string
	cmd := &cobra.Command{
		Use:   "explain [text]",
		Short: "Inspect retrieval scores, graph hops, and token budget cutoffs for a query",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := resolveRuntime(deps, *flags)
			if err != nil {
				return err
			}
			rawQuery, err := readRawQuery(cmd.InOrStdin(), filePath, args)
			if err != nil {
				return err
			}
			if deps.Explainer == nil {
				return fmt.Errorf("%w: explain", ErrNotImplemented)
			}
			output, err := deps.Explainer.Explain(cmd.Context(), QueryRequest{
				Runtime:   rt,
				RawQuery:  rawQuery,
				Budget:    rt.AppConfig.Defaults.Budget,
				Format:    rt.AppConfig.Defaults.Format,
				Depth:     rt.AppConfig.Defaults.Depth,
				AutoIndex: rt.AppConfig.Defaults.AutoIndex,
			})
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), output)
			return err
		},
	}
	cmd.Flags().StringVarP(&filePath, "file", "f", "", "read raw query text from a file")
	return cmd
}

// readRawQuery resolves query input from --file, positional arguments, or stdin
// without stripping or altering content (timestamps, trace IDs, and stack traces
// are kept intact for callers and non-destructive lexical scanning).
func readRawQuery(stdin io.Reader, filePath string, args []string) (string, error) {
	var raw string
	switch {
	case strings.TrimSpace(filePath) != "":
		data, err := os.ReadFile(filePath)
		if err != nil {
			return "", fmt.Errorf("read query file %q: %w", filePath, err)
		}
		raw = string(data)
	case len(args) > 0:
		raw = strings.Join(args, " ")
	default:
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", fmt.Errorf("read query from stdin: %w", err)
		}
		raw = string(data)
	}

	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("query input is empty; pass text as an argument, via -f/--file, or on stdin")
	}
	return raw, nil
}
