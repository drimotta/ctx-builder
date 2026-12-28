package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

const (
	manifestFilename   = "manifest.json"
	baselineFilename   = "baseline.json"
	indexDBFilename    = "index.db"
	embedCacheFilename = "embeddings.db"
)

// LoadSuite reads and validates a YAML evaluation suite from path.
func LoadSuite(path string) (Suite, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Suite{}, fmt.Errorf("read eval suite %q: %w", path, err)
	}
	var s Suite
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return Suite{}, fmt.Errorf("parse eval suite %q: %w", path, err)
	}
	if len(s.Cases) == 0 {
		return Suite{}, fmt.Errorf("eval suite %q contains no cases", path)
	}
	if s.Name == "" {
		s.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if len(s.Budgets) == 0 {
		s.Budgets = []int{4000, 12000}
	}
	if len(s.Depths) == 0 {
		s.Depths = []int{1}
	}
	return s, nil
}

// ValidateSuiteAgainstStore checks that every must_have_symbol,
// must_have_collaborator, and must_have_file in suite exists in st so label
// typos or renamed symbols are caught before skewing metrics.
func ValidateSuiteAgainstStore(ctx context.Context, st store.Store, suite Suite) ([]string, error) {
	syms, err := st.ListAllSymbols(ctx)
	if err != nil {
		return nil, err
	}
	files, err := st.ListFiles(ctx)
	if err != nil {
		return nil, err
	}
	fileSet := make(map[string]bool, len(files))
	for _, f := range files {
		fileSet[f.Path] = true
	}

	var problems []string
	checkSym := func(caseID, field, label string) {
		for _, rec := range syms {
			if matchesSymbolLabel(rec.FilePath, rec.Symbol.QualifiedName, label) {
				return
			}
		}
		problems = append(problems, fmt.Sprintf("case %q %s: symbol %q not found in index", caseID, field, label))
	}

	for _, c := range suite.Cases {
		for _, s := range c.MustHaveSymbols {
			checkSym(c.ID, "must_have_symbols", s)
		}
		for _, s := range c.MustHaveCollaborators {
			checkSym(c.ID, "must_have_collaborators", s)
		}
		for _, f := range c.MustHaveFiles {
			if !fileSet[f] {
				problems = append(problems, fmt.Sprintf("case %q must_have_files: file %q not found in index", c.ID, f))
			}
		}
	}
	return problems, nil
}

// Record creates a frozen, replayable evaluation snapshot at opts.SnapshotDir
// containing manifest.json, embeddings.db, index.db, and baseline.json.
//
// Recording runs inside a temporary detached git worktree pinned to opts.Commit
// (defaulting to HEAD) so uncommitted edits in the live repo never taint the
// snapshot and the live repository remains completely untouched.
func Record(ctx context.Context, opts RecordOptions) (RunReport, error) {
	if opts.Embedder == nil {
		return RunReport{}, fmt.Errorf("Record requires a non-nil Embedder")
	}
	if strings.TrimSpace(opts.SnapshotDir) == "" {
		return RunReport{}, fmt.Errorf("Record requires SnapshotDir")
	}
	canonicalRepo := ""
	if strings.TrimSpace(opts.RepoRoot) != "" {
		var err error
		canonicalRepo, err = config.CanonicalRepoPath(opts.RepoRoot)
		if err != nil {
			return RunReport{}, err
		}
	}

	// Automatically switch to composite multi-repo recording when the suite
	// declares `repos:` or when RepoRoot is a non-git umbrella containing nested git repos.
	if multiTargets, err := resolveMultiRepoTargets(canonicalRepo, opts.Suite.Repos); err != nil {
		return RunReport{}, err
	} else if len(multiTargets) > 0 {
		opts.RepoRoot = canonicalRepo
		return recordComposite(ctx, opts, multiTargets)
	}

	commit := strings.TrimSpace(opts.Commit)
	if commit == "" {
		commit = resolveGitCommit(canonicalRepo, "HEAD")
	} else {
		commit = resolveGitCommit(canonicalRepo, commit)
	}

	workDir, cleanupWT, err := checkoutPinnedWorktree(canonicalRepo, commit)
	if err != nil {
		return RunReport{}, err
	}
	defer cleanupWT()

	if err := os.MkdirAll(opts.SnapshotDir, 0o755); err != nil {
		return RunReport{}, fmt.Errorf("create snapshot dir %q: %w", opts.SnapshotDir, err)
	}

	cachePath := filepath.Join(opts.SnapshotDir, embedCacheFilename)
	if opts.SeedCachePath != "" {
		if _, statErr := os.Stat(opts.SeedCachePath); statErr == nil {
			if err := copyFile(opts.SeedCachePath, cachePath); err != nil {
				return RunReport{}, fmt.Errorf("seed embedding cache: %w", err)
			}
		}
	}

	cache, err := store.OpenEmbeddingCache(cachePath)
	if err != nil {
		return RunReport{}, err
	}
	defer cache.Close()

	cachedEmb := embedder.NewCached(opts.Embedder, cache)
	indexPath := filepath.Join(opts.SnapshotDir, indexDBFilename)
	removeSQLite(indexPath)

	st, err := store.OpenSQLite(indexPath, cachedEmb.Dimensions())
	if err != nil {
		return RunReport{}, err
	}
	defer st.Close()

	reg := app.NewDefaultRegistry()
	if _, err := indexer.New(reg, st, cachedEmb).Index(ctx, indexer.Options{
		RepoRoot:    workDir,
		ExtraIgnore: opts.Suite.Ignore,
		Full:        true,
	}); err != nil {
		return RunReport{}, fmt.Errorf("index snapshot: %w", err)
	}

	snapID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}
	runID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}

	suite := normalizeSuite(opts.Suite)
	manifest := SnapshotManifest{
		ID:           snapID,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		SuiteName:    suite.Name,
		RepoRoot:     canonicalRepo,
		RepoCommit:   commit,
		ToolCommit:   resolveGitCommit(".", "HEAD"),
		ProviderName: opts.ProviderName,
		ModelID:      cachedEmb.ModelID(),
		Dimensions:   cachedEmb.Dimensions(),
		Ignore:       suite.Ignore,
		Budgets:      suite.Budgets,
		Depths:       suite.Depths,
	}

	report, err := evaluateSuite(ctx, st, cachedEmb, workDir, suite, manifest, runID, "record", opts.IncludeOperEval, opts.IncludeStatic, canonicalRepo)
	if err != nil {
		return RunReport{}, err
	}

	// Close SQLite handles before finalizing snapshot files on disk so WAL
	// buffers are flushed cleanly into the primary .db files.
	if err := st.Close(); err != nil {
		return RunReport{}, err
	}
	if err := cache.Close(); err != nil {
		return RunReport{}, err
	}

	if err := writeJSONFile(filepath.Join(opts.SnapshotDir, manifestFilename), manifest); err != nil {
		return RunReport{}, err
	}
	if err := writeJSONFile(filepath.Join(opts.SnapshotDir, baselineFilename), report); err != nil {
		return RunReport{}, err
	}
	return report, nil
}

// Replay executes an evaluation suite offline against a previously recorded
// snapshot using FailOnMissEmbedder so zero live provider calls occur.
func Replay(ctx context.Context, opts ReplayOptions) (RunReport, error) {
	if opts.Mode == "" {
		opts.Mode = ReplayModeQuery
	}
	if opts.Mode != ReplayModeQuery && opts.Mode != ReplayModeFull {
		return RunReport{}, fmt.Errorf("unsupported replay mode %q (want %q or %q)", opts.Mode, ReplayModeQuery, ReplayModeFull)
	}

	manifest, err := LoadManifest(filepath.Join(opts.SnapshotDir, manifestFilename))
	if err != nil {
		return RunReport{}, err
	}
	if len(manifest.Repos) > 0 {
		return replayComposite(ctx, opts, manifest)
	}

	repoRoot := opts.RepoRoot
	if strings.TrimSpace(repoRoot) == "" {
		repoRoot = manifest.RepoRoot
	}
	canonicalRepo, err := config.CanonicalRepoPath(repoRoot)
	if err != nil {
		return RunReport{}, err
	}

	workDir, cleanupWT, err := checkoutPinnedWorktree(canonicalRepo, manifest.RepoCommit)
	if err != nil {
		return RunReport{}, err
	}
	defer cleanupWT()

	// Copy the frozen embedding cache to a temp directory so replay is strictly
	// read-only and never modifies WAL/SHM files inside the recorded snapshot.
	tmpDir, err := os.MkdirTemp("", "ctx-eval-replay-*")
	if err != nil {
		return RunReport{}, err
	}
	defer os.RemoveAll(tmpDir)

	tmpCachePath := filepath.Join(tmpDir, embedCacheFilename)
	if err := copyFile(filepath.Join(opts.SnapshotDir, embedCacheFilename), tmpCachePath); err != nil {
		return RunReport{}, fmt.Errorf("copy snapshot embedding cache: %w", err)
	}
	cache, err := store.OpenEmbeddingCache(tmpCachePath)
	if err != nil {
		return RunReport{}, err
	}
	defer cache.Close()

	replayEmb := embedder.NewCached(embedder.NewFailOnMiss(manifest.ModelID, manifest.Dimensions), cache)

	var st *store.SQLiteStore
	switch opts.Mode {
	case ReplayModeQuery:
		tmpIndexPath := filepath.Join(tmpDir, indexDBFilename)
		if err := copyFile(filepath.Join(opts.SnapshotDir, indexDBFilename), tmpIndexPath); err != nil {
			return RunReport{}, fmt.Errorf("copy snapshot index.db: %w", err)
		}
		st, err = store.OpenSQLite(tmpIndexPath, manifest.Dimensions)
		if err != nil {
			return RunReport{}, err
		}
	case ReplayModeFull:
		st, err = store.OpenSQLite(filepath.Join(tmpDir, "rebuilt.db"), manifest.Dimensions)
		if err != nil {
			return RunReport{}, err
		}
		reg := app.NewDefaultRegistry()
		if _, err := indexer.New(reg, st, replayEmb).Index(ctx, indexer.Options{
			RepoRoot:    workDir,
			ExtraIgnore: manifest.Ignore,
			Full:        true,
		}); err != nil {
			_ = st.Close()
			return RunReport{}, fmt.Errorf("replay full index: %w", err)
		}
	}
	defer st.Close()

	runID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}

	suite := normalizeSuite(opts.Suite)
	return evaluateSuite(ctx, st, replayEmb, workDir, suite, manifest, runID, "replay-"+string(opts.Mode), opts.IncludeOperEval, opts.IncludeStatic, canonicalRepo)
}

// RunOfflineSuite indexes repoRoot into an in-memory SQLite store using emb
// (such as HashEmbedder) and evaluates suite without writing snapshot files.
func RunOfflineSuite(ctx context.Context, repoRoot string, suite Suite, emb embedder.Embedder) (RunReport, error) {
	canonicalRepo, err := config.CanonicalRepoPath(repoRoot)
	if err != nil {
		return RunReport{}, err
	}
	st, err := store.OpenSQLite(":memory:", emb.Dimensions())
	if err != nil {
		return RunReport{}, err
	}
	defer st.Close()

	suite = normalizeSuite(suite)
	reg := app.NewDefaultRegistry()
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{
		RepoRoot:    canonicalRepo,
		ExtraIgnore: suite.Ignore,
		Full:        true,
	}); err != nil {
		return RunReport{}, fmt.Errorf("index offline suite: %w", err)
	}

	snapID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}
	runID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}
	manifest := SnapshotManifest{
		ID:           snapID,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		SuiteName:    suite.Name,
		RepoRoot:     canonicalRepo,
		RepoCommit:   resolveGitCommit(canonicalRepo, "HEAD"),
		ProviderName: "offline",
		ModelID:      emb.ModelID(),
		Dimensions:   emb.Dimensions(),
		Ignore:       suite.Ignore,
		Budgets:      suite.Budgets,
		Depths:       suite.Depths,
	}
	return evaluateSuite(ctx, st, emb, canonicalRepo, suite, manifest, runID, "offline", false, false, canonicalRepo)
}

// LoadManifest reads a SnapshotManifest JSON file.
func LoadManifest(path string) (SnapshotManifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("read manifest %q: %w", path, err)
	}
	var m SnapshotManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return SnapshotManifest{}, fmt.Errorf("parse manifest %q: %w", path, err)
	}
	return m, nil
}

// LoadReport reads a serialized RunReport JSON file.
func LoadReport(path string) (RunReport, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return RunReport{}, fmt.Errorf("read report %q: %w", path, err)
	}
	var r RunReport
	if err := json.Unmarshal(b, &r); err != nil {
		return RunReport{}, fmt.Errorf("parse report %q: %w", path, err)
	}
	return r, nil
}

// SaveReport writes a formatted RunReport JSON file.
func SaveReport(path string, report RunReport) error {
	return writeJSONFile(path, report)
}

// CheckOperationalInvariants validates incremental embedding cache reuse on
// body-only edits, zero orphaned FTS/vector rows after file deletion, remote
// privacy guard fail-closed behavior, and target-repo cleanliness.
func CheckOperationalInvariants(ctx context.Context, targetRepo string) (OperationalReport, error) {
	var rep OperationalReport

	// 1. Snapshot git status on targetRepo before and after read-only indexing.
	beforeStatus := gitPorcelainStatus(targetRepo)

	tmpWork, err := os.MkdirTemp("", "ctx-eval-op-*")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmpWork)

	sampleFile := filepath.Join(tmpWork, "svc.go")
	v1 := "package svc\n\n// Compute calculates totals.\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	v2 := "package svc\n\n// Compute calculates totals.\nfunc Compute(x int) int {\n\treturn x * 2 + 10\n}\n"
	extraFile := filepath.Join(tmpWork, "temp.go")
	extra := "package svc\n\n// Ephemeral helper.\nfunc Ephemeral() string { return \"bye\" }\n"

	if err := os.WriteFile(sampleFile, []byte(v1), 0o600); err != nil {
		return rep, err
	}
	if err := os.WriteFile(extraFile, []byte(extra), 0o600); err != nil {
		return rep, err
	}

	cache, err := store.OpenEmbeddingCache(":memory:")
	if err != nil {
		return rep, err
	}
	defer cache.Close()

	counter := &embedCallCounter{inner: embedder.NewHashEmbedder("op:hash:16", 16)}
	cached := embedder.NewCached(counter, cache)

	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		return rep, err
	}
	defer st.Close()

	runner := indexer.New(app.NewDefaultRegistry(), st, cached)
	if _, err := runner.Index(ctx, indexer.Options{RepoRoot: tmpWork}); err != nil {
		return rep, err
	}

	// Body-only edit: signature and doc comment are unchanged so EmbedHash stays
	// identical and the embedding cache must satisfy the re-index with 0 misses.
	callsBeforeEdit := counter.calls
	if err := os.WriteFile(sampleFile, []byte(v2), 0o600); err != nil {
		return rep, err
	}
	// Advance mtime explicitly so fast filesystems do not share identical timestamps.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(sampleFile, future, future)

	if _, err := runner.Index(ctx, indexer.Options{RepoRoot: tmpWork}); err != nil {
		return rep, err
	}
	rep.BodyEditEmbedCalls = counter.calls - callsBeforeEdit

	// Delete extraFile and verify neither FTS nor vector search returns any ghost hits.
	if err := os.Remove(extraFile); err != nil {
		return rep, err
	}
	if _, err := runner.Index(ctx, indexer.Options{RepoRoot: tmpWork}); err != nil {
		return rep, err
	}
	ftsHits, err := st.SearchFTS(ctx, "Ephemeral", 10)
	if err != nil {
		return rep, err
	}
	rep.DeletedFileOrphanFTS = len(ftsHits)
	stats, err := st.Stats(ctx)
	if err != nil {
		return rep, err
	}
	if stats.Vectors != stats.Symbols {
		rep.DeletedFileOrphanVec = absInt(stats.Vectors - stats.Symbols)
	}

	// Verify privacy guard rejects a remote provider when allow_remote is false.
	provCfg := config.ProvidersConfig{
		DefaultProvider: "remote-test",
		Providers: map[string]config.ProviderSpec{
			"remote-test": {
				Type:       "gemini",
				Endpoint:   "https://example.invalid",
				Model:      "text-embedding-004",
				Dimensions: 768,
				LocalOnly:  false,
			},
		},
	}
	_, privacyErr := config.ResolveProvider(config.DefaultAppConfig(), provCfg, targetRepo, "remote-test", false)
	rep.RemoteBlockedByDefault = privacyErr != nil

	afterStatus := gitPorcelainStatus(targetRepo)
	rep.TargetRepoUntouched = beforeStatus == afterStatus
	return rep, nil
}

func evaluateSuite(
	ctx context.Context,
	st store.Store,
	emb embedder.Embedder,
	workDir string,
	suite Suite,
	manifest SnapshotManifest,
	runID domain.ID,
	mode string,
	includeOp bool,
	includeStatic bool,
	targetRepo string,
) (RunReport, error) {
	ret := retriever.New(st, emb)
	defaultRetOpts := retriever.DefaultOptions()

	caseReports := make([]CaseReport, 0, len(suite.Cases))
	for _, c := range suite.Cases {
		cr, err := evaluateOneCase(ctx, st, emb, ret, defaultRetOpts, workDir, suite, c)
		if err != nil {
			return RunReport{}, fmt.Errorf("evaluate case %q: %w", c.ID, err)
		}
		caseReports = append(caseReports, cr)
	}

	report := RunReport{
		RunID:      runID,
		SnapshotID: manifest.ID,
		Mode:       mode,
		Manifest:   manifest,
		Summary:    AggregateReports(caseReports),
		Cases:      caseReports,
	}

	if includeOp {
		op, err := CheckOperationalInvariants(ctx, targetRepo)
		if err != nil {
			return RunReport{}, err
		}
		report.Operational = &op
	}
	if includeStatic {
		sp, err := RunStaticParserEval(ctx)
		if err != nil {
			return RunReport{}, err
		}
		report.StaticParser = &sp
	}
	return report, nil
}

func evaluateOneCase(
	ctx context.Context,
	st store.Store,
	emb embedder.Embedder,
	ret *retriever.Retriever,
	retOpts retriever.Options,
	workDir string,
	suite Suite,
	c Case,
) (CaseReport, error) {
	isNeg := len(c.MustHaveSymbols) == 0 && len(c.MustHaveCollaborators) == 0 && len(c.MustHaveFiles) == 0

	// Embed the raw query once; CachedEmbedder also ensures the raw query vector
	// is stored in embeddings.db during record and served offline during replay.
	start := time.Now()
	qVecs, err := emb.Embed(ctx, []string{c.Query})
	if err != nil {
		return CaseReport{}, err
	}
	retRes, err := ret.Search(ctx, c.Query, retOpts)
	if err != nil {
		return CaseReport{}, err
	}
	queryMS := float64(time.Since(start).Microseconds()) / 1000.0

	// Compute Vector-only and FTS-only ablation rankings directly against the store.
	vecHits, err := st.SearchVector(ctx, qVecs[0], retOpts.TopKVector)
	if err != nil {
		return CaseReport{}, err
	}
	ftsHits, err := st.SearchFTS(ctx, c.Query, retOpts.TopKFTS)
	if err != nil {
		return CaseReport{}, err
	}

	vecRanked, err := hydrateHits(ctx, st, vecHits)
	if err != nil {
		return CaseReport{}, err
	}
	ftsRanked, err := hydrateHits(ctx, st, ftsHits)
	if err != nil {
		return CaseReport{}, err
	}
	hybridRanked := make([]RankedItem, len(retRes.Candidates))
	for i, cand := range retRes.Candidates {
		hybridRanked[i] = RankedItem{
			QualifiedName: cand.Record.Symbol.QualifiedName,
			FilePath:      cand.Record.FilePath,
			Score:         cand.RRFScore,
		}
	}

	seeds := make([]graph.Seed, len(retRes.Candidates))
	for i, cand := range retRes.Candidates {
		seeds[i] = graph.Seed{
			Record: cand.Record,
			Score:  cand.RRFScore,
			Reason: fmt.Sprintf("seed (rrf=%.4f, vec=#%d, fts=#%d)", cand.RRFScore, cand.VecRank, cand.FTSRank),
		}
	}

	depth := suite.Depths[0]
	if c.Depth != nil {
		depth = *c.Depth
	}
	d0Opts := graph.DefaultOptions()
	d0Opts.Depth = 0
	d0Opts.IncludeTests = retriever.QueryTargetsTests(c.Query)
	exp0, err := graph.Expand(ctx, st, seeds, d0Opts)
	if err != nil {
		return CaseReport{}, err
	}

	dOpts := graph.DefaultOptions()
	dOpts.Depth = depth
	dOpts.IncludeTests = retriever.QueryTargetsTests(c.Query)
	expN, err := graph.Expand(ctx, st, seeds, dOpts)
	if err != nil {
		return CaseReport{}, err
	}

	deltaRecall, noiseRate := ComputeGraphMetrics(exp0, expN, c)

	budgetResults := make(map[string]BudgetMetrics)
	var missingTier1, missingCollabs []string
	primaryBudget := suite.Budgets[len(suite.Budgets)-1]

	for _, b := range suite.Budgets {
		packed, err := packer.Pack(ctx, st, packer.Request{
			RepoRoot: workDir,
			Query:    c.Query,
			Expanded: expN,
			Budget:   b,
		})
		if err != nil {
			return CaseReport{}, err
		}
		bKey := strconv.Itoa(b)
		budgetResults[bKey] = ComputeBundleMetrics(packed.Bundle, c)

		if b == primaryBudget {
			missingTier1, missingCollabs = findMissingLabels(packed.Bundle, c)
		}

		// Also evaluate MCP inline compact mode for the 4000-token budget.
		if b == 4000 {
			compactPacked, err := packer.Pack(ctx, st, packer.Request{
				RepoRoot: workDir,
				Query:    c.Query,
				Expanded: expN,
				Budget:   b,
				Compact:  true,
			})
			if err != nil {
				return CaseReport{}, err
			}
			budgetResults[bKey+"-compact"] = ComputeBundleMetrics(compactPacked.Bundle, c)
		}
	}

	topN := 5
	if len(hybridRanked) < topN {
		topN = len(hybridRanked)
	}
	topSyms := make([]string, topN)
	for i := 0; i < topN; i++ {
		topSyms[i] = hybridRanked[i].QualifiedName
	}

	return CaseReport{
		CaseID:           c.ID,
		Archetype:        c.Archetype,
		IsNegative:       isNeg,
		HasSymbols:       len(c.MustHaveSymbols) > 0,
		HasCollaborators: len(c.MustHaveCollaborators) > 0,
		HasFiles:         len(c.MustHaveFiles) > 0,
		HasAntiTargets:   len(c.AntiTargets) > 0,
		QueryMS:          queryMS,
		VectorOnly:       ComputeIRMetrics(vecRanked, c.MustHaveSymbols),
		FTSOnly:          ComputeIRMetrics(ftsRanked, c.MustHaveSymbols),
		Hybrid:           ComputeIRMetrics(hybridRanked, c.MustHaveSymbols),
		GraphDeltaRecall: deltaRecall,
		GraphNoiseRate:   noiseRate,
		Budgets:          budgetResults,
		TopHybridSymbols: topSyms,
		MissingTier1:     missingTier1,
		MissingCollabs:   missingCollabs,
	}, nil
}

func hydrateHits(ctx context.Context, st store.Store, hits []store.SearchHit) ([]RankedItem, error) {
	if len(hits) == 0 {
		return nil, nil
	}
	ids := make([]domain.ID, len(hits))
	for i, h := range hits {
		ids[i] = h.SymbolID
	}
	recs, err := st.GetSymbolsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.ID]store.SymbolRecord, len(recs))
	for _, r := range recs {
		byID[r.Symbol.ID] = r
	}
	out := make([]RankedItem, 0, len(hits))
	for _, h := range hits {
		if r, ok := byID[h.SymbolID]; ok {
			out = append(out, RankedItem{
				QualifiedName: r.Symbol.QualifiedName,
				FilePath:      r.FilePath,
				Score:         h.Score,
			})
		}
	}
	return out, nil
}

func findMissingLabels(bundle domain.ContextBundle, c Case) (missingTier1, missingCollabs []string) {
	for _, want := range c.MustHaveSymbols {
		found := false
		for _, s := range bundle.Symbols {
			if s.Tier == domain.TierFull && matchesSymbolLabel(s.FilePath, s.Symbol.QualifiedName, want) {
				found = true
				break
			}
		}
		if !found {
			missingTier1 = append(missingTier1, want)
		}
	}
	for _, want := range c.MustHaveCollaborators {
		found := false
		for _, s := range bundle.Symbols {
			if matchesSymbolLabel(s.FilePath, s.Symbol.QualifiedName, want) {
				found = true
				break
			}
		}
		if !found {
			missingCollabs = append(missingCollabs, want)
		}
	}
	return missingTier1, missingCollabs
}

func normalizeSuite(s Suite) Suite {
	if len(s.Budgets) == 0 {
		s.Budgets = []int{4000, 12000}
	}
	if len(s.Depths) == 0 {
		s.Depths = []int{1}
	}
	return s
}

func resolveGitCommit(repoRoot, ref string) string {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitPorcelainStatus(repoRoot string) string {
	out, err := exec.Command("git", "-C", repoRoot, "status", "--porcelain").Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// checkoutPinnedWorktree materializes commit in a temporary directory via
// `git archive` so the target repository's worktree list and index remain
// completely untouched (even across concurrent replays).
func checkoutPinnedWorktree(repoRoot, commit string) (string, func(), error) {
	if commit == "" {
		return repoRoot, func() {}, nil
	}
	tmpDir, err := os.MkdirTemp("", "ctx-eval-checkout-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	// Using `git archive | tar -x` avoids registering a worktree inside the
	// target repo's `.git/worktrees` directory, honoring zero-footprint rules.
	archive := exec.Command("git", "-C", repoRoot, "archive", "--format=tar", commit)
	extract := exec.Command("tar", "-x", "-C", tmpDir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		cleanup()
		return "", nil, err
	}
	extract.Stdin = pipe

	var archiveErr, extractErr strings.Builder
	archive.Stderr = &archiveErr
	extract.Stderr = &extractErr

	if err := extract.Start(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("start tar extract: %w", err)
	}
	if err := archive.Run(); err != nil {
		_ = extract.Wait()
		cleanup()
		return "", nil, fmt.Errorf("git archive %s: %w (%s)", commit, err, strings.TrimSpace(archiveErr.String()))
	}
	if err := extract.Wait(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("extract archive %s: %w (%s)", commit, err, strings.TrimSpace(extractErr.String()))
	}
	return tmpDir, cleanup, nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

func writeJSONFile(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func removeSQLite(dbPath string) {
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + s)
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

type embedCallCounter struct {
	inner embedder.Embedder
	calls int
}

func (e *embedCallCounter) ModelID() string { return e.inner.ModelID() }
func (e *embedCallCounter) Dimensions() int { return e.inner.Dimensions() }
func (e *embedCallCounter) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls++
	return e.inner.Embed(ctx, texts)
}
