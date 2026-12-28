// Package app composes the parser registry, embedded SQLite store, embedding
// adapters, incremental indexer, hybrid retriever, graph expander, packer, and
// formatters into the application service backing the CLI subcommands.
package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/cli"
	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/formatter"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	csspack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/css"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/golang"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/jinja"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/python"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/rubytemplate"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/rust"
	sqlpack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/sql"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/templ"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/typescript"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// EmbedderFactory constructs an Embedder from a resolved ProviderSpec.
type EmbedderFactory func(spec config.ProviderSpec) (embedder.Embedder, error)

// Option customizes a Service instance (primarily for offline test injection).
type Option func(*Service)

// WithEmbedderFactory overrides the default HTTP embedder constructor.
func WithEmbedderFactory(fn EmbedderFactory) Option {
	return func(s *Service) {
		s.embedderFactory = fn
	}
}

// Service implements cli.Indexer, cli.Querier, cli.Explainer, and cli.StatusProvider.
type Service struct {
	registry        *parser.Registry
	embedderFactory EmbedderFactory
}

// NewDefaultRegistry returns a parser Registry loaded with all built-in
// language packs (Go, Ruby, Rust, TypeScript/JS/TSX, Python, Go Templ,
// Ruby ERB/HAML/Slim, Jinja2/Askama/Tera templates, SQL DDL, and authored CSS).
func NewDefaultRegistry() *parser.Registry {
	return parser.NewRegistry(
		golang.New(),
		ruby.New(),
		rust.New(),
		typescript.New(),
		python.New(),
		templ.New(),
		rubytemplate.New(),
		jinja.New(),
		sqlpack.New(),
		csspack.New(),
	)
}

// NewService constructs a Service wired with all built-in language packs.
func NewService(opts ...Option) *Service {
	s := &Service{
		registry: NewDefaultRegistry(),
		embedderFactory: func(spec config.ProviderSpec) (embedder.Embedder, error) {
			return embedder.NewFromSpec(spec, os.LookupEnv, nil)
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Index runs an incremental (or --full) indexing pass over req.Runtime.RepoRoot.
func (s *Service) Index(ctx context.Context, req cli.IndexRequest) (string, error) {
	if req.Full {
		removeSQLiteFiles(req.Runtime.IndexDBPath)
	}

	st, emb, cleanup, err := s.openPipeline(req.Runtime)
	if err != nil {
		return "", err
	}
	defer cleanup()

	runner := indexer.New(s.registry, st, emb)
	sum, err := runner.Index(ctx, indexer.Options{
		RepoRoot:    req.Runtime.RepoRoot,
		ExtraIgnore: effectiveIgnores(req.Runtime),
		Full:        req.Full,
	})
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(
		"indexed %s: files_scanned=%d files_indexed=%d files_skipped=%d files_pruned=%d symbols_indexed=%d edges_resolved=%d\n",
		req.Runtime.RepoRoot,
		sum.FilesScanned, sum.FilesIndexed, sum.FilesSkipped, sum.FilesPruned,
		sum.SymbolsIndexed, sum.EdgesResolved,
	), nil
}

// Query executes auto-indexing (when enabled), hybrid retrieval, AST graph
// expansion, token-budgeted packing, and formatting.
func (s *Service) Query(ctx context.Context, req cli.QueryRequest) (string, error) {
	_, _, packed, err := s.runQueryPipeline(ctx, req)
	if err != nil {
		return "", err
	}
	return formatter.Format(packed.Bundle, req.Format)
}

// Explain runs the full retrieval + graph + packing pipeline and returns a
// transparent diagnostic breakdown of scores, hops, and budget cutoffs.
func (s *Service) Explain(ctx context.Context, req cli.QueryRequest) (string, error) {
	ret, exp, packed, err := s.runQueryPipeline(ctx, req)
	if err != nil {
		return "", err
	}
	return formatter.FormatExplain(req.RawQuery, ret, exp, packed), nil
}

// Status inspects an existing external worktree index database and reports file,
// symbol, documentation coverage, edge, and stale-file counts.
func (s *Service) Status(ctx context.Context, rt cli.RuntimeContext) (string, error) {
	if _, err := os.Stat(rt.IndexDBPath); os.IsNotExist(err) {
		return "", nil
	}
	st, err := store.OpenSQLite(rt.IndexDBPath, 0)
	if err != nil {
		// Fall back cleanly if the DB was built with a different provider's dimensions.
		return fmt.Sprintf("index_warning:   %v\n", err), nil
	}
	defer st.Close()

	stats, err := st.Stats(ctx)
	if err != nil {
		return "", err
	}
	runner := indexer.New(s.registry, st, nil)
	stale, err := runner.CountStale(ctx, rt.RepoRoot, effectiveIgnores(rt))
	if err != nil {
		return "", err
	}

	docPct := 0.0
	if stats.Symbols > 0 {
		docPct = float64(stats.DocumentedSymbols) * 100.0 / float64(stats.Symbols)
	}
	return fmt.Sprintf(
		"stats:           files=%d symbols=%d documented=%d (%.1f%%) edges=%d vectors=%d stale=%d\n",
		stats.Files, stats.Symbols, stats.DocumentedSymbols, docPct, stats.Edges, stats.Vectors, stale,
	), nil
}

func (s *Service) runQueryPipeline(
	ctx context.Context,
	req cli.QueryRequest,
) (retriever.Result, graph.ExpandedGraph, packer.Result, error) {
	st, emb, cleanup, err := s.openPipeline(req.Runtime)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}
	defer cleanup()

	runner := indexer.New(s.registry, st, emb)
	ignores := effectiveIgnores(req.Runtime)
	if req.AutoIndex {
		stale, staleErr := runner.CountStale(ctx, req.Runtime.RepoRoot, ignores)
		if staleErr != nil {
			return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, staleErr
		}
		if stale > 0 {
			if _, err := runner.Index(ctx, indexer.Options{
				RepoRoot:    req.Runtime.RepoRoot,
				ExtraIgnore: ignores,
			}); err != nil {
				return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, fmt.Errorf("auto-index: %w", err)
			}
		}
	}

	ret := retriever.New(st, emb)
	retRes, err := ret.Search(ctx, req.RawQuery, retriever.DefaultOptions())
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}

	seeds := make([]graph.Seed, len(retRes.Candidates))
	for i, c := range retRes.Candidates {
		seeds[i] = graph.Seed{
			Record: c.Record,
			Score:  c.RRFScore,
			Reason: fmt.Sprintf("seed (rrf=%.4f, vec=#%d, fts=#%d)", c.RRFScore, c.VecRank, c.FTSRank),
		}
	}

	gOpts := graph.DefaultOptions()
	gOpts.Depth = req.Depth
	gOpts.IncludeTests = retriever.QueryTargetsTests(req.RawQuery)
	expanded, err := graph.Expand(ctx, st, seeds, gOpts)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}

	branch, commit := readGitHead(req.Runtime.RepoRoot)
	packed, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot:  req.Runtime.RepoRoot,
		GitBranch: branch,
		GitCommit: commit,
		Query:     req.RawQuery,
		Expanded:  expanded,
		Budget:    req.Budget,
		Compact:   req.Compact,
	})
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}
	return retRes, expanded, packed, nil
}

func (s *Service) openPipeline(rt cli.RuntimeContext) (store.Store, embedder.Embedder, func(), error) {
	rawEmb, err := s.embedderFactory(rt.Provider.Spec)
	if err != nil {
		return nil, nil, nil, err
	}
	cache, err := store.OpenEmbeddingCache(rt.EmbeddingCachePath)
	if err != nil {
		return nil, nil, nil, err
	}
	st, err := store.OpenSQLite(rt.IndexDBPath, rawEmb.Dimensions())
	if err != nil {
		_ = cache.Close()
		return nil, nil, nil, err
	}
	cleanup := func() {
		_ = st.Close()
		_ = cache.Close()
	}
	return st, embedder.NewCached(rawEmb, cache), cleanup, nil
}

func effectiveIgnores(rt cli.RuntimeContext) []string {
	out := append([]string(nil), rt.AppConfig.Defaults.Ignore...)
	if rule, ok := rt.AppConfig.Repos[rt.RepoRoot]; ok {
		out = append(out, rule.Ignore...)
	}
	return out
}

func removeSQLiteFiles(dbPath string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + suffix)
	}
}

func readGitHead(repoRoot string) (branch string, commit string) {
	if out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		branch = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--short", "HEAD").Output(); err == nil {
		commit = strings.TrimSpace(string(out))
	}
	return branch, commit
}
