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
	cpack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/c"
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
	vuepack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/vue"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
	"softwares.drimotta.dev/ctx-builder/internal/workspace"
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
// Ruby ERB/HAML/Slim, Jinja2/Askama/Tera templates, SQL DDL, authored CSS,
// Vue SFCs, and C/Objective-C).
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
		vuepack.New(),
		cpack.New(),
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

// Index runs an incremental (or --full) indexing pass over req.Runtime.RepoRoot
// or every member repository in a federated multi-repo workspace.
func (s *Service) Index(ctx context.Context, req cli.IndexRequest) (string, error) {
	if len(req.Runtime.Members) > 1 {
		return s.indexFederated(ctx, req)
	}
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

// Status inspects an existing external worktree index database (or all member
// databases in a federated workspace) and reports file, symbol, documentation
// coverage, edge, and stale-file counts.
func (s *Service) Status(ctx context.Context, rt cli.RuntimeContext) (string, error) {
	if len(rt.Members) > 1 {
		return s.statusFederated(ctx, rt)
	}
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
	if len(req.Runtime.Members) > 1 {
		return s.runFederatedQueryPipeline(ctx, req)
	}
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

func effectiveIgnoresForRepo(rt cli.RuntimeContext, repoRoot string) []string {
	out := append([]string(nil), rt.AppConfig.Defaults.Ignore...)
	if rule, ok := rt.AppConfig.Repos[repoRoot]; ok {
		out = append(out, rule.Ignore...)
	}
	return out
}

func (s *Service) indexFederated(ctx context.Context, req cli.IndexRequest) (string, error) {
	rawEmb, err := s.embedderFactory(req.Runtime.Provider.Spec)
	if err != nil {
		return "", err
	}
	cache, err := store.OpenEmbeddingCache(req.Runtime.EmbeddingCachePath)
	if err != nil {
		return "", err
	}
	defer cache.Close()
	cachedEmb := embedder.NewCached(rawEmb, cache)

	var out strings.Builder
	for _, m := range req.Runtime.Members {
		if req.Full {
			removeSQLiteFiles(m.IndexDBPath)
		}
		st, err := store.OpenSQLite(m.IndexDBPath, cachedEmb.Dimensions())
		if err != nil {
			return "", fmt.Errorf("open index for %q: %w", m.Alias, err)
		}
		runner := indexer.New(s.registry, st, cachedEmb)
		sum, idxErr := runner.Index(ctx, indexer.Options{
			RepoRoot:    m.RepoRoot,
			ExtraIgnore: effectiveIgnoresForRepo(req.Runtime, m.RepoRoot),
			Full:        req.Full,
		})
		_ = st.Close()
		if idxErr != nil {
			return "", fmt.Errorf("index member %q: %w", m.Alias, idxErr)
		}
		fmt.Fprintf(&out,
			"indexed [%s] %s: files_scanned=%d files_indexed=%d files_skipped=%d files_pruned=%d symbols_indexed=%d edges_resolved=%d\n",
			m.Alias, m.RepoRoot, sum.FilesScanned, sum.FilesIndexed, sum.FilesSkipped, sum.FilesPruned, sum.SymbolsIndexed, sum.EdgesResolved,
		)
	}
	return out.String(), nil
}

func (s *Service) statusFederated(ctx context.Context, rt cli.RuntimeContext) (string, error) {
	var totalFiles, totalSyms, totalDocs, totalEdges, totalVecs, totalStale int
	for _, m := range rt.Members {
		if _, err := os.Stat(m.IndexDBPath); os.IsNotExist(err) {
			continue
		}
		st, err := store.OpenSQLite(m.IndexDBPath, 0)
		if err != nil {
			continue
		}
		stats, sErr := st.Stats(ctx)
		if sErr == nil {
			totalFiles += stats.Files
			totalSyms += stats.Symbols
			totalDocs += stats.DocumentedSymbols
			totalEdges += stats.Edges
			totalVecs += stats.Vectors
		}
		runner := indexer.New(s.registry, st, nil)
		if stale, stErr := runner.CountStale(ctx, m.RepoRoot, effectiveIgnoresForRepo(rt, m.RepoRoot)); stErr == nil {
			totalStale += stale
		}
		_ = st.Close()
	}
	docPct := 0.0
	if totalSyms > 0 {
		docPct = float64(totalDocs) * 100.0 / float64(totalSyms)
	}
	return fmt.Sprintf(
		"stats (total):   files=%d symbols=%d documented=%d (%.1f%%) edges=%d vectors=%d stale=%d\n",
		totalFiles, totalSyms, totalDocs, docPct, totalEdges, totalVecs, totalStale,
	), nil
}

func (s *Service) runFederatedQueryPipeline(
	ctx context.Context,
	req cli.QueryRequest,
) (retriever.Result, graph.ExpandedGraph, packer.Result, error) {
	rawEmb, err := s.embedderFactory(req.Runtime.Provider.Spec)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}
	cache, err := store.OpenEmbeddingCache(req.Runtime.EmbeddingCachePath)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}
	defer cache.Close()
	cachedEmb := embedder.NewCached(rawEmb, cache)

	members := make([]workspace.Member, 0, len(req.Runtime.Members))
	defer func() {
		for _, m := range members {
			_ = m.Store.Close()
		}
	}()

	for _, mr := range req.Runtime.Members {
		st, err := store.OpenSQLite(mr.IndexDBPath, cachedEmb.Dimensions())
		if err != nil {
			return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, fmt.Errorf("open index %q: %w", mr.Alias, err)
		}
		if req.AutoIndex {
			runner := indexer.New(s.registry, st, cachedEmb)
			ignores := effectiveIgnoresForRepo(req.Runtime, mr.RepoRoot)
			stale, staleErr := runner.CountStale(ctx, mr.RepoRoot, ignores)
			if staleErr != nil {
				_ = st.Close()
				return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, staleErr
			}
			if stale > 0 {
				if _, err := runner.Index(ctx, indexer.Options{
					RepoRoot:    mr.RepoRoot,
					ExtraIgnore: ignores,
				}); err != nil {
					_ = st.Close()
					return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, fmt.Errorf("auto-index member %q: %w", mr.Alias, err)
				}
			}
		}
		members = append(members, workspace.Member{
			Alias:    mr.Alias,
			RepoRoot: mr.RepoRoot,
			Store:    st,
		})
	}

	sr, err := workspace.Search(ctx, members, cachedEmb, req.RawQuery, retriever.DefaultOptions())
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}

	gOpts := graph.DefaultOptions()
	gOpts.Depth = req.Depth
	gOpts.IncludeTests = retriever.QueryTargetsTests(req.RawQuery)
	expanded, err := workspace.Expand(ctx, members, sr, gOpts)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}

	wsLabel := req.Runtime.WorkspaceName
	if wsLabel == "" {
		wsLabel = req.Runtime.RepoRoot
	}
	packed, err := workspace.Pack(ctx, "workspace:"+wsLabel, req.RawQuery, sr, expanded, req.Budget, req.Compact)
	if err != nil {
		return retriever.Result{}, graph.ExpandedGraph{}, packer.Result{}, err
	}
	return sr.Result, expanded, packed, nil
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
