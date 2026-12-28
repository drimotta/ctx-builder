package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
	"softwares.drimotta.dev/ctx-builder/internal/workspace"
)

const compositeIndexesDir = "indexes"

// resolveMultiRepoTargets checks whether opts/suite declare explicit multi-repo
// members OR whether repoRoot is a non-git umbrella containing >=2 nested git repos.
func resolveMultiRepoTargets(repoRoot string, suiteRepos map[string]string) ([]config.WorkspaceMember, error) {
	if len(suiteRepos) > 0 {
		members := make([]config.WorkspaceMember, 0, len(suiteRepos))
		for alias, p := range suiteRepos {
			canon, err := config.CanonicalRepoPath(p)
			if err != nil {
				return nil, fmt.Errorf("suite repo %q: %w", alias, err)
			}
			members = append(members, config.WorkspaceMember{Alias: alias, RepoRoot: canon})
		}
		sort.Slice(members, func(i, j int) bool { return members[i].Alias < members[j].Alias })
		return members, nil
	}
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	nested, err := config.DiscoverNestedRepos(repoRoot)
	if err != nil || len(nested) < 2 {
		return nil, nil
	}
	return nested, nil
}

// ValidateSuiteAgainstWorkspace verifies every ground-truth symbol and file
// label across all members of a federated multi-repo workspace (matching
// `<alias>/<relPath>` file paths).
func ValidateSuiteAgainstWorkspace(ctx context.Context, members []workspace.Member, suite Suite) ([]string, error) {
	var allSyms []store.SymbolRecord
	fileSet := make(map[string]bool)
	for _, m := range members {
		syms, err := m.Store.ListAllSymbols(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range syms {
			r.FilePath = m.Alias + "/" + r.FilePath
			allSyms = append(allSyms, r)
		}
		files, err := m.Store.ListFiles(ctx)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			fileSet[m.Alias+"/"+f.Path] = true
		}
	}

	var problems []string
	checkSym := func(caseID, field, label string) {
		for _, rec := range allSyms {
			if matchesSymbolLabel(rec.FilePath, rec.Symbol.QualifiedName, label) {
				return
			}
		}
		problems = append(problems, fmt.Sprintf("case %q %s: symbol %q not found in workspace index", caseID, field, label))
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
				problems = append(problems, fmt.Sprintf("case %q must_have_files: file %q not found in workspace index", c.ID, f))
			}
		}
	}
	return problems, nil
}

func recordComposite(ctx context.Context, opts RecordOptions, targets []config.WorkspaceMember) (RunReport, error) {
	if err := os.MkdirAll(filepath.Join(opts.SnapshotDir, compositeIndexesDir), 0o755); err != nil {
		return RunReport{}, err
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

	reg := app.NewDefaultRegistry()
	suite := normalizeSuite(opts.Suite)

	repoSnaps := make(map[string]RepoSnapshot, len(targets))
	members := make([]workspace.Member, 0, len(targets))
	var cleanups []func()
	defer func() {
		for _, m := range members {
			_ = m.Store.Close()
		}
		for _, fn := range cleanups {
			fn()
		}
	}()

	for _, t := range targets {
		commit := resolveGitCommit(t.RepoRoot, "HEAD")
		workDir, cleanupWT, err := checkoutPinnedWorktree(t.RepoRoot, commit)
		if err != nil {
			return RunReport{}, fmt.Errorf("checkout member %q: %w", t.Alias, err)
		}
		cleanups = append(cleanups, cleanupWT)

		dbPath := filepath.Join(opts.SnapshotDir, compositeIndexesDir, t.Alias+".db")
		removeSQLite(dbPath)
		st, err := store.OpenSQLite(dbPath, cachedEmb.Dimensions())
		if err != nil {
			return RunReport{}, fmt.Errorf("open index %q: %w", t.Alias, err)
		}
		if _, err := indexer.New(reg, st, cachedEmb).Index(ctx, indexer.Options{
			RepoRoot:    workDir,
			ExtraIgnore: suite.Ignore,
			Full:        true,
		}); err != nil {
			_ = st.Close()
			return RunReport{}, fmt.Errorf("index member %q: %w", t.Alias, err)
		}

		repoSnaps[t.Alias] = RepoSnapshot{Root: t.RepoRoot, Commit: commit}
		members = append(members, workspace.Member{
			Alias:    t.Alias,
			RepoRoot: workDir,
			Store:    st,
		})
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
		RepoRoot:     opts.RepoRoot,
		Repos:        repoSnaps,
		ToolCommit:   resolveGitCommit(".", "HEAD"),
		ProviderName: opts.ProviderName,
		ModelID:      cachedEmb.ModelID(),
		Dimensions:   cachedEmb.Dimensions(),
		Ignore:       suite.Ignore,
		Budgets:      suite.Budgets,
		Depths:       suite.Depths,
	}

	report, err := evaluateFederatedSuite(ctx, members, cachedEmb, suite, manifest, runID, "record", opts.IncludeOperEval, opts.IncludeStatic)
	if err != nil {
		return RunReport{}, err
	}

	for _, m := range members {
		if err := m.Store.Close(); err != nil {
			return RunReport{}, err
		}
	}
	members = nil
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

func replayComposite(ctx context.Context, opts ReplayOptions, manifest SnapshotManifest) (RunReport, error) {
	tmpDir, err := os.MkdirTemp("", "ctx-eval-replay-multi-*")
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
	reg := app.NewDefaultRegistry()

	aliases := make([]string, 0, len(manifest.Repos))
	for a := range manifest.Repos {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)

	members := make([]workspace.Member, 0, len(aliases))
	var cleanups []func()
	defer func() {
		for _, m := range members {
			_ = m.Store.Close()
		}
		for _, fn := range cleanups {
			fn()
		}
	}()

	for _, alias := range aliases {
		rs := manifest.Repos[alias]
		workDir, cleanupWT, err := checkoutPinnedWorktree(rs.Root, rs.Commit)
		if err != nil {
			return RunReport{}, fmt.Errorf("checkout replay member %q: %w", alias, err)
		}
		cleanups = append(cleanups, cleanupWT)

		var st *store.SQLiteStore
		switch opts.Mode {
		case ReplayModeQuery:
			tmpIdx := filepath.Join(tmpDir, alias+".db")
			if err := copyFile(filepath.Join(opts.SnapshotDir, compositeIndexesDir, alias+".db"), tmpIdx); err != nil {
				return RunReport{}, fmt.Errorf("copy snapshot index for %q: %w", alias, err)
			}
			st, err = store.OpenSQLite(tmpIdx, manifest.Dimensions)
			if err != nil {
				return RunReport{}, err
			}
		case ReplayModeFull:
			st, err = store.OpenSQLite(filepath.Join(tmpDir, alias+"-rebuilt.db"), manifest.Dimensions)
			if err != nil {
				return RunReport{}, err
			}
			if _, err := indexer.New(reg, st, replayEmb).Index(ctx, indexer.Options{
				RepoRoot:    workDir,
				ExtraIgnore: manifest.Ignore,
				Full:        true,
			}); err != nil {
				_ = st.Close()
				return RunReport{}, fmt.Errorf("replay full index member %q: %w", alias, err)
			}
		}

		members = append(members, workspace.Member{
			Alias:    alias,
			RepoRoot: workDir,
			Store:    st,
		})
	}

	runID, err := domain.NewID()
	if err != nil {
		return RunReport{}, err
	}
	suite := normalizeSuite(opts.Suite)
	return evaluateFederatedSuite(ctx, members, replayEmb, suite, manifest, runID, "replay-"+string(opts.Mode), opts.IncludeOperEval, opts.IncludeStatic)
}

func evaluateFederatedSuite(
	ctx context.Context,
	members []workspace.Member,
	emb embedder.Embedder,
	suite Suite,
	manifest SnapshotManifest,
	runID domain.ID,
	mode string,
	includeOp bool,
	includeStatic bool,
) (RunReport, error) {
	retOpts := retriever.DefaultOptions()
	caseReports := make([]CaseReport, 0, len(suite.Cases))
	for _, c := range suite.Cases {
		cr, err := evaluateOneFederatedCase(ctx, members, emb, retOpts, suite, c)
		if err != nil {
			return RunReport{}, fmt.Errorf("evaluate federated case %q: %w", c.ID, err)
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
	if includeOp && len(members) > 0 {
		op, err := CheckOperationalInvariants(ctx, members[0].RepoRoot)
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

func evaluateOneFederatedCase(
	ctx context.Context,
	members []workspace.Member,
	emb embedder.Embedder,
	retOpts retriever.Options,
	suite Suite,
	c Case,
) (CaseReport, error) {
	isNeg := len(c.MustHaveSymbols) == 0 && len(c.MustHaveCollaborators) == 0 && len(c.MustHaveFiles) == 0

	start := time.Now()
	sr, err := workspace.Search(ctx, members, emb, c.Query, retOpts)
	if err != nil {
		return CaseReport{}, err
	}
	queryMS := float64(time.Since(start).Microseconds()) / 1000.0

	toRanked := func(recs []store.SymbolRecord) []RankedItem {
		out := make([]RankedItem, len(recs))
		for i, r := range recs {
			out[i] = RankedItem{QualifiedName: r.Symbol.QualifiedName, FilePath: r.FilePath}
		}
		return out
	}
	hybridRanked := make([]RankedItem, len(sr.Result.Candidates))
	for i, cand := range sr.Result.Candidates {
		hybridRanked[i] = RankedItem{
			QualifiedName: cand.Record.Symbol.QualifiedName,
			FilePath:      cand.Record.FilePath,
			Score:         cand.RRFScore,
		}
	}

	depth := suite.Depths[0]
	if c.Depth != nil {
		depth = *c.Depth
	}
	d0Opts := graph.DefaultOptions()
	d0Opts.Depth = 0
	d0Opts.IncludeTests = retriever.QueryTargetsTests(c.Query)
	exp0, err := workspace.Expand(ctx, members, sr, d0Opts)
	if err != nil {
		return CaseReport{}, err
	}

	dOpts := graph.DefaultOptions()
	dOpts.Depth = depth
	dOpts.IncludeTests = retriever.QueryTargetsTests(c.Query)
	expN, err := workspace.Expand(ctx, members, sr, dOpts)
	if err != nil {
		return CaseReport{}, err
	}

	deltaRecall, noiseRate := ComputeGraphMetrics(exp0, expN, c)

	budgetResults := make(map[string]BudgetMetrics)
	var missingTier1, missingCollabs []string
	primaryBudget := suite.Budgets[len(suite.Budgets)-1]

	for _, b := range suite.Budgets {
		packed, err := workspace.Pack(ctx, "workspace:"+suite.Name, c.Query, sr, expN, b, false)
		if err != nil {
			return CaseReport{}, err
		}
		bKey := strconv.Itoa(b)
		budgetResults[bKey] = ComputeBundleMetrics(packed.Bundle, c)
		if b == primaryBudget {
			missingTier1, missingCollabs = findMissingLabels(packed.Bundle, c)
		}
		if b == 4000 {
			compactPacked, err := workspace.Pack(ctx, "workspace:"+suite.Name, c.Query, sr, expN, b, true)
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
		VectorOnly:       ComputeIRMetrics(toRanked(sr.VectorRanked), c.MustHaveSymbols),
		FTSOnly:          ComputeIRMetrics(toRanked(sr.FTSRanked), c.MustHaveSymbols),
		Hybrid:           ComputeIRMetrics(hybridRanked, c.MustHaveSymbols),
		GraphDeltaRecall: deltaRecall,
		GraphNoiseRate:   noiseRate,
		Budgets:          budgetResults,
		TopHybridSymbols: topSyms,
		MissingTier1:     missingTier1,
		MissingCollabs:   missingCollabs,
	}, nil
}
