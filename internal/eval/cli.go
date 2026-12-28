package eval

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/store"
	"softwares.drimotta.dev/ctx-builder/internal/workspace"
)

// CLIDeps injects streams, environment lookup, and embedder construction into
// the ctx-eval Cobra command tree so CLI workflows remain directly unit-testable.
type CLIDeps struct {
	Stdout          io.Writer
	Stderr          io.Writer
	LookupEnv       config.EnvLookup
	HomeDir         string
	EmbedderFactory func(spec config.ProviderSpec) (embedder.Embedder, error)
}

// NewRootCmd builds the ctx-eval developer CLI exposing record, replay, diff,
// validate, and static evaluation commands.
func NewRootCmd(deps CLIDeps) *cobra.Command {
	deps = normalizeCLIDeps(deps)

	root := &cobra.Command{
		Use:           "ctx-eval",
		Short:         "Record, replay, and diff deterministic evaluation snapshots for ctx-builder",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(deps.Stdout)
	root.SetErr(deps.Stderr)

	root.AddCommand(
		newRecordCmd(deps),
		newReplayCmd(deps),
		newDiffCmd(deps),
		newValidateCmd(deps),
		newStaticCmd(deps),
	)
	return root
}

func normalizeCLIDeps(deps CLIDeps) CLIDeps {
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
	if deps.EmbedderFactory == nil {
		deps.EmbedderFactory = func(spec config.ProviderSpec) (embedder.Embedder, error) {
			return embedder.NewFromSpec(spec, deps.LookupEnv, nil)
		}
	}
	return deps
}

func newRecordCmd(deps CLIDeps) *cobra.Command {
	var (
		configDir   string
		dataDir     string
		repoPath    string
		commit      string
		suitePath   string
		snapshotDir string
		provider    string
		allowRemote bool
		withOp      bool
		withStatic  bool
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "record",
		Short: "Record a frozen, replayable evaluation snapshot (manifest, embeddings.db, index.db, baseline)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(suitePath) == "" {
				return fmt.Errorf("--suite is required")
			}
			suite, err := LoadSuite(suitePath)
			if err != nil {
				return err
			}

			cfgDir := config.ResolveConfigDir(configDir, deps.LookupEnv, deps.HomeDir)
			appCfg, err := config.LoadAppConfig(filepath.Join(cfgDir, config.AppConfigFilename))
			if err != nil {
				return err
			}
			provCfg, err := config.LoadProvidersConfig(filepath.Join(cfgDir, config.ProvidersConfigFilename))
			if err != nil {
				return err
			}
			canonicalRepo, err := config.CanonicalRepoPath(repoPath)
			if err != nil {
				return err
			}
			var resolvedProv config.ResolvedProvider
			if multiTargets, mErr := resolveMultiRepoTargets(canonicalRepo, suite.Repos); mErr != nil {
				return mErr
			} else if len(multiTargets) > 0 {
				resolvedProv, err = config.ResolveWorkspaceProvider(appCfg, provCfg, multiTargets, provider, allowRemote)
			} else {
				resolvedProv, err = config.ResolveProvider(appCfg, provCfg, canonicalRepo, provider, allowRemote)
			}
			if err != nil {
				return err
			}
			emb, err := deps.EmbedderFactory(resolvedProv.Spec)
			if err != nil {
				return err
			}

			resolvedDataDir := config.ResolveDataDir(dataDir, appCfg, deps.LookupEnv, deps.HomeDir)
			if strings.TrimSpace(snapshotDir) == "" {
				sha := shortSHA(resolveGitCommit(canonicalRepo, "HEAD"))
				if sha == "" {
					sha = "working"
				}
				snapshotDir = filepath.Join(resolvedDataDir, "evals", fmt.Sprintf("%s-%s", suite.Name, sha))
			}

			report, err := Record(cmd.Context(), RecordOptions{
				RepoRoot:        canonicalRepo,
				Commit:          commit,
				SnapshotDir:     snapshotDir,
				Suite:           suite,
				ProviderName:    resolvedProv.Name,
				Embedder:        emb,
				SeedCachePath:   config.EmbeddingCachePath(resolvedDataDir),
				IncludeOperEval: withOp,
				IncludeStatic:   withStatic,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSONOutput(deps.Stdout, report)
			}
			fmt.Fprintf(deps.Stdout, "snapshot saved: %s\n\n%s", snapshotDir, FormatScorecard(report))
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&configDir, "config-dir", "", "override harness config directory")
	f.StringVar(&dataDir, "data-dir", "", "override external data directory")
	f.StringVar(&repoPath, "repo", ".", "target repository path")
	f.StringVar(&commit, "commit", "", "git commit SHA to pin (defaults to HEAD)")
	f.StringVar(&suitePath, "suite", "", "path to YAML evaluation suite")
	f.StringVar(&snapshotDir, "snapshot", "", "output snapshot directory (defaults to <data-dir>/evals/<suite>-<sha>)")
	f.StringVar(&provider, "provider", "", "named embedding provider from embedding-providers.yml")
	f.BoolVar(&allowRemote, "allow-remote", false, "explicitly permit non-local embedding providers")
	f.BoolVar(&withOp, "with-operational", false, "include operational/privacy invariant checks")
	f.BoolVar(&withStatic, "with-static", false, "include Layer 2 static parser/resolver evaluation")
	f.BoolVar(&asJSON, "json", false, "emit full JSON report to stdout")
	return cmd
}

func newReplayCmd(deps CLIDeps) *cobra.Command {
	var (
		repoPath         string
		suitePath        string
		snapshotDir      string
		mode             string
		outPath          string
		baselinePath     string
		showDiff         bool
		failOnRegression bool
		withOp           bool
		withStatic       bool
		asJSON           bool
	)

	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay an evaluation suite offline against a recorded snapshot with FailOnMissEmbedder",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(snapshotDir) == "" {
				return fmt.Errorf("--snapshot is required")
			}
			if strings.TrimSpace(suitePath) == "" {
				return fmt.Errorf("--suite is required")
			}
			suite, err := LoadSuite(suitePath)
			if err != nil {
				return err
			}

			report, err := Replay(cmd.Context(), ReplayOptions{
				RepoRoot:        repoPath,
				SnapshotDir:     snapshotDir,
				Suite:           suite,
				Mode:            ReplayMode(mode),
				IncludeOperEval: withOp,
				IncludeStatic:   withStatic,
			})
			if err != nil {
				return err
			}
			if strings.TrimSpace(outPath) != "" {
				if err := SaveReport(outPath, report); err != nil {
					return err
				}
			}

			var diffRes *DiffResult
			if showDiff || strings.TrimSpace(baselinePath) != "" {
				bp := baselinePath
				if strings.TrimSpace(bp) == "" {
					bp = filepath.Join(snapshotDir, baselineFilename)
				}
				baseReport, err := LoadReport(bp)
				if err != nil {
					return err
				}
				d := DiffReports(baseReport, report, DefaultDiffThresholds())
				diffRes = &d
			}

			if asJSON {
				payload := map[string]any{"report": report}
				if diffRes != nil {
					payload["diff"] = diffRes
				}
				if err := writeJSONOutput(deps.Stdout, payload); err != nil {
					return err
				}
			} else {
				fmt.Fprint(deps.Stdout, FormatScorecard(report))
				if diffRes != nil {
					fmt.Fprintf(deps.Stdout, "\n%s", FormatDiff(*diffRes))
				}
			}

			if failOnRegression && diffRes != nil && diffRes.HasRegression {
				return fmt.Errorf("eval replay detected %d regression(s)", len(diffRes.Regressions))
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&repoPath, "repo", "", "override repository path (defaults to manifest repo_root)")
	f.StringVar(&suitePath, "suite", "", "path to YAML evaluation suite")
	f.StringVar(&snapshotDir, "snapshot", "", "path to recorded snapshot directory")
	f.StringVar(&mode, "mode", string(ReplayModeQuery), "replay mode: query | full")
	f.StringVar(&outPath, "out", "", "optional path to write candidate JSON report")
	f.StringVar(&baselinePath, "baseline", "", "baseline report JSON to diff against (defaults to <snapshot>/baseline.json with --diff)")
	f.BoolVar(&showDiff, "diff", false, "compare replay metrics against snapshot baseline.json")
	f.BoolVar(&failOnRegression, "fail-on-regression", false, "exit non-zero if diff detects regressions")
	f.BoolVar(&withOp, "with-operational", false, "include operational/privacy invariant checks")
	f.BoolVar(&withStatic, "with-static", false, "include Layer 2 static parser/resolver evaluation")
	f.BoolVar(&asJSON, "json", false, "emit full JSON output")
	return cmd
}

func newDiffCmd(deps CLIDeps) *cobra.Command {
	var (
		baselinePath     string
		candidatePath    string
		failOnRegression bool
		asJSON           bool
	)

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Compare two saved RunReport JSON files and flag regressions",
		RunE: func(_ *cobra.Command, _ []string) error {
			if strings.TrimSpace(baselinePath) == "" || strings.TrimSpace(candidatePath) == "" {
				return fmt.Errorf("--baseline and --candidate are required")
			}
			base, err := LoadReport(baselinePath)
			if err != nil {
				return err
			}
			cand, err := LoadReport(candidatePath)
			if err != nil {
				return err
			}
			res := DiffReports(base, cand, DefaultDiffThresholds())
			if asJSON {
				if err := writeJSONOutput(deps.Stdout, res); err != nil {
					return err
				}
			} else {
				fmt.Fprint(deps.Stdout, FormatDiff(res))
			}
			if failOnRegression && res.HasRegression {
				return fmt.Errorf("eval diff detected %d regression(s)", len(res.Regressions))
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&baselinePath, "baseline", "", "path to baseline RunReport JSON")
	f.StringVar(&candidatePath, "candidate", "", "path to candidate RunReport JSON")
	f.BoolVar(&failOnRegression, "fail-on-regression", false, "exit non-zero if regressions are detected")
	f.BoolVar(&asJSON, "json", false, "emit JSON diff output")
	return cmd
}

func newValidateCmd(deps CLIDeps) *cobra.Command {
	var (
		repoPath  string
		suitePath string
	)

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Verify that every ground-truth symbol and file label in a suite exists in the repository AST index",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(suitePath) == "" {
				return fmt.Errorf("--suite is required")
			}
			suite, err := LoadSuite(suitePath)
			if err != nil {
				return err
			}
			canonicalRepo, err := config.CanonicalRepoPath(repoPath)
			if err != nil {
				return err
			}
			if multiTargets, mErr := resolveMultiRepoTargets(canonicalRepo, suite.Repos); mErr != nil {
				return mErr
			} else if len(multiTargets) > 0 {
				emb := embedder.NewHashEmbedder("validate:16", 16)
				reg := app.NewDefaultRegistry()
				members := make([]workspace.Member, 0, len(multiTargets))
				defer func() {
					for _, m := range members {
						_ = m.Store.Close()
					}
				}()
				for _, t := range multiTargets {
					st, err := store.OpenSQLite(":memory:", 16)
					if err != nil {
						return err
					}
					if _, err := indexer.New(reg, st, emb).Index(cmd.Context(), indexer.Options{
						RepoRoot:    t.RepoRoot,
						ExtraIgnore: suite.Ignore,
						Full:        true,
					}); err != nil {
						_ = st.Close()
						return err
					}
					members = append(members, workspace.Member{Alias: t.Alias, RepoRoot: t.RepoRoot, Store: st})
				}
				problems, err := ValidateSuiteAgainstWorkspace(cmd.Context(), members, suite)
				if err != nil {
					return err
				}
				if len(problems) > 0 {
					for _, p := range problems {
						fmt.Fprintln(deps.Stderr, p)
					}
					return fmt.Errorf("suite validation failed with %d invalid label(s)", len(problems))
				}
				fmt.Fprintf(deps.Stdout, "suite %q is valid (%d cases checked across %d federated repos)\n", suite.Name, len(suite.Cases), len(members))
				return nil
			}
			st, err := store.OpenSQLite(":memory:", 16)
			if err != nil {
				return err
			}
			defer st.Close()

			if _, err := indexer.New(app.NewDefaultRegistry(), st, embedder.NewHashEmbedder("validate:16", 16)).Index(cmd.Context(), indexer.Options{
				RepoRoot:    canonicalRepo,
				ExtraIgnore: suite.Ignore,
				Full:        true,
			}); err != nil {
				return err
			}
			problems, err := ValidateSuiteAgainstStore(cmd.Context(), st, suite)
			if err != nil {
				return err
			}
			if len(problems) > 0 {
				for _, p := range problems {
					fmt.Fprintln(deps.Stderr, p)
				}
				return fmt.Errorf("suite validation failed with %d invalid label(s)", len(problems))
			}
			fmt.Fprintf(deps.Stdout, "suite %q is valid (%d cases checked against %s)\n", suite.Name, len(suite.Cases), canonicalRepo)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&repoPath, "repo", ".", "target repository path")
	f.StringVar(&suitePath, "suite", "", "path to YAML evaluation suite")
	return cmd
}

func newStaticCmd(deps CLIDeps) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "static",
		Short: "Run Layer 2 static multi-language AST parser and edge-resolver accuracy evals",
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := RunStaticParserEval(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSONOutput(deps.Stdout, report)
			}
			fmt.Fprintf(deps.Stdout, "=== Static Parser & Edge Resolver Eval (%d languages) ===\n", len(report.Languages))
			fmt.Fprintf(deps.Stdout, "edge_precision=%.3f  edge_recall=%.3f  forbidden_collisions=%d  undoc_cov=%.3f  skel_compress=%.1f%%\n\n",
				report.EdgePrecision, report.EdgeRecall, report.ForbiddenCollisions,
				report.UndocumentedCoverageRate, report.SkeletonCompressionRatio*100)
			for _, ls := range report.Languages {
				fmt.Fprintf(deps.Stdout, "  %-14s  syms=%-3d  undoc=%-3d  edges=%d/%d  false=%d  compress=%.1f%%\n",
					ls.Language, ls.SymbolsParsed, ls.UndocumentedSymbols, ls.MatchedEdges, ls.ExpectedEdges, ls.FalseEdges, ls.CompressionRatio*100)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON output")
	return cmd
}

func writeJSONOutput(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
