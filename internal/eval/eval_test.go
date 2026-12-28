package eval_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/eval"
)

func TestMetrics_IRAndBundleScoring(t *testing.T) {
	ranked := []eval.RankedItem{
		{QualifiedName: "pkg.Distractor", FilePath: "pkg/other.go"},
		{QualifiedName: "pkg.TargetA", FilePath: "pkg/a.go"},
		{QualifiedName: "pkg.TestHelper", FilePath: "pkg/a_test.go"},
		{QualifiedName: "Cascalho::TargetB", FilePath: "cascalho-server/app/b.rb"},
	}
	targets := []string{"pkg.TargetA", "cascalho-server/app/b.rb:Cascalho::TargetB"}

	ir := eval.ComputeIRMetrics(ranked, targets)
	// First hit at rank 2 => MRR = 0.5
	if ir.MRR < 0.499 || ir.MRR > 0.501 {
		t.Fatalf("MRR = %.4f, want 0.5000", ir.MRR)
	}
	// Both targets are inside top 10 => Recall@10 = 1.0
	if ir.RecallAt10 != 1.0 || ir.RecallAt30 != 1.0 {
		t.Fatalf("Recall@10=%.4f Recall@30=%.4f, want 1.0", ir.RecallAt10, ir.RecallAt30)
	}
	if ir.NDCGAt10 <= 0.5 || ir.NDCGAt10 >= 1.0 {
		t.Fatalf("expected nDCG@10 in (0.5, 1.0), got %.4f", ir.NDCGAt10)
	}

	// Empty targets (negative case) must not produce NaN.
	neg := eval.ComputeIRMetrics(ranked, nil)
	if neg.MRR != 0 || neg.RecallAt10 != 0 || neg.NDCGAt10 != 0 {
		t.Fatalf("expected zero IR metrics for negative case, got %+v", neg)
	}

	// Bundle scoring across Tier 1, Tier 2 collaborators, Tier 3 skeletons, and anti-targets.
	bundle := domain.ContextBundle{
		TokenBudget: 4000,
		TokenCount:  1200,
		Symbols: []domain.BundleSymbol{
			{
				Symbol:   domain.Symbol{QualifiedName: "pkg.TargetA", Signature: "func TargetA()"},
				FilePath: "pkg/a.go",
				Tier:     domain.TierFull,
				Source:   "func TargetA() {\n\tpkg.CollabHelper()\n}",
			},
			{
				Symbol:   domain.Symbol{QualifiedName: "pkg.CollabHelper", Signature: "func CollabHelper()"},
				FilePath: "pkg/helper.go",
				Tier:     domain.TierSignature,
				Source:   "func CollabHelper()",
			},
			{
				Symbol:   domain.Symbol{QualifiedName: "pkg.TestHelper", Signature: "func TestHelper()"},
				FilePath: "pkg/a_test.go",
				Tier:     domain.TierFull,
				Source:   "func TestHelper() {}",
			},
		},
		Skeletons: []domain.FileSkeleton{
			{
				FilePath: "pkg/a.go",
				Content:  "package pkg\nfunc TargetA() { ... }\n",
			},
			{
				FilePath: "pkg/b.go",
				Content:  "package pkg\nfunc TargetB() { ... }\n",
			},
		},
	}

	c := eval.Case{
		ID:                    "case-1",
		MustHaveSymbols:       []string{"pkg.TargetA", "pkg.TargetB"},
		MustHaveCollaborators: []string{"pkg.CollabHelper"},
		MustHaveFiles:         []string{"pkg/a.go", "pkg/b.go"},
		AntiTargets:           []string{"_test.go"},
	}
	bm := eval.ComputeBundleMetrics(bundle, c)
	if bm.Tier1Recall != 0.5 {
		t.Fatalf("Tier1Recall = %.4f, want 0.5", bm.Tier1Recall)
	}
	if bm.CollabRecall != 1.0 {
		t.Fatalf("CollabRecall = %.4f, want 1.0", bm.CollabRecall)
	}
	if bm.FileRecall != 1.0 {
		t.Fatalf("FileRecall = %.4f, want 1.0", bm.FileRecall)
	}
	if bm.AntiTargetRate <= 0 {
		t.Fatalf("expected positive AntiTargetRate for included _test.go symbol, got %.4f", bm.AntiTargetRate)
	}
	if !bm.BudgetAdhered {
		t.Fatal("expected BudgetAdhered=true when TokenCount <= TokenBudget")
	}
	if bm.RedundancyRatio <= 0 {
		t.Fatalf("expected positive RedundancyRatio when Tier 3 duplicates Tier 1 signature, got %.4f", bm.RedundancyRatio)
	}

	// AggregateReports should only average collaborator recall over cases that
	// actually declare must_have_collaborators.
	agg := eval.AggregateReports([]eval.CaseReport{
		{
			CaseID:           "with-collab",
			HasSymbols:       true,
			HasCollaborators: true,
			HasFiles:         true,
			GraphDeltaRecall: 0.5,
			Budgets:          map[string]eval.BudgetMetrics{"4000": {Tier1Recall: 1.0, CollabRecall: 1.0, FileRecall: 1.0}},
		},
		{
			CaseID:           "without-collab",
			HasSymbols:       true,
			HasCollaborators: false,
			HasFiles:         true,
			Budgets:          map[string]eval.BudgetMetrics{"4000": {Tier1Recall: 1.0, CollabRecall: 0.0, FileRecall: 1.0}},
		},
	})
	if agg.Budgets["4000"].CollabRecall != 1.0 {
		t.Fatalf("expected CollabRecall=1.0 (ignoring case without collaborators), got %.4f", agg.Budgets["4000"].CollabRecall)
	}
	if agg.GraphDeltaRecall != 0.5 {
		t.Fatalf("expected GraphDeltaRecall=0.5 over collab cases, got %.4f", agg.GraphDeltaRecall)
	}
}

func TestRecordAndReplay_QueryOnlyAndFullModes(t *testing.T) {
	ctx := context.Background()
	repo := initEvalFixtureRepo(t)
	snapDir := filepath.Join(t.TempDir(), "snap-1")

	suite := eval.Suite{
		Name:    "fixture-suite",
		Budgets: []int{4000, 12000},
		Depths:  []int{1},
		Cases: []eval.Case{
			{
				ID:                    "refresh-tempo",
				Archetype:             "nl_ticket",
				Query:                 "re-fetch song key and tempo when attaching a streaming link",
				MustHaveSymbols:       []string{"music.RefreshTempo"},
				MustHaveCollaborators: []string{"music.normalizeURL"},
				MustHaveFiles:         []string{"music/song.go", "music/helper.go"},
				AntiTargets:           []string{"_test.go"},
			},
			{
				ID:                    "sentry-trace",
				Archetype:             "sentry_trace",
				Query:                 "panic at music/song.go:12 in RefreshTempo invalid streaming URL",
				MustHaveSymbols:       []string{"music.RefreshTempo"},
				MustHaveCollaborators: []string{"music.normalizeURL"},
				MustHaveFiles:         []string{"music/song.go"},
				AntiTargets:           []string{"_test.go"},
			},
		},
	}

	hashEmb := embedder.NewHashEmbedder("test:hash:32", 32)
	recReport, err := eval.Record(ctx, eval.RecordOptions{
		RepoRoot:     repo,
		SnapshotDir:  snapDir,
		Suite:        suite,
		ProviderName: "test-hash",
		Embedder:     hashEmb,
	})
	if err != nil {
		t.Fatalf("Record() error: %v", err)
	}
	if recReport.SnapshotID.IsZero() || recReport.RunID.IsZero() {
		t.Fatalf("expected UUIDv7 IDs in report, got snapshot=%q run=%q", recReport.SnapshotID, recReport.RunID)
	}
	if recReport.Summary.Hybrid.RecallAt10 < 1.0 {
		t.Fatalf("expected Hybrid Recall@10 = 1.0 on fixture, got %.4f", recReport.Summary.Hybrid.RecallAt10)
	}

	// Mutate working tree (dirty edit + new mtime) to prove replay uses the pinned commit
	// and never depends on or pollutes the live working tree.
	dirtyFile := filepath.Join(repo, "music", "song.go")
	origBytes, err := os.ReadFile(dirtyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirtyFile, append(origBytes, []byte("\n// dirty uncommitted edit\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Query-only replay (uses frozen index.db + frozen embeddings.db with FailOnMissEmbedder).
	qReport, err := eval.Replay(ctx, eval.ReplayOptions{
		RepoRoot:    repo,
		SnapshotDir: snapDir,
		Suite:       suite,
		Mode:        eval.ReplayModeQuery,
	})
	if err != nil {
		t.Fatalf("Replay(query) error: %v", err)
	}
	if qReport.Summary.Hybrid.MRR != recReport.Summary.Hybrid.MRR {
		t.Fatalf("query replay MRR drift: got %.6f want %.6f", qReport.Summary.Hybrid.MRR, recReport.Summary.Hybrid.MRR)
	}

	// 2. Full-pipeline replay (rebuilds index from pinned commit using frozen embeddings.db + FailOnMissEmbedder).
	fReport, err := eval.Replay(ctx, eval.ReplayOptions{
		RepoRoot:    repo,
		SnapshotDir: snapDir,
		Suite:       suite,
		Mode:        eval.ReplayModeFull,
	})
	if err != nil {
		t.Fatalf("Replay(full) error: %v", err)
	}
	if fReport.Summary.Hybrid.MRR != recReport.Summary.Hybrid.MRR {
		t.Fatalf("full replay MRR drift: got %.6f want %.6f", fReport.Summary.Hybrid.MRR, recReport.Summary.Hybrid.MRR)
	}
	if fReport.Summary.GraphDeltaRecall != recReport.Summary.GraphDeltaRecall {
		t.Fatalf("full replay GraphDeltaRecall drift: got %.6f want %.6f", fReport.Summary.GraphDeltaRecall, recReport.Summary.GraphDeltaRecall)
	}

	// 3. Replay with a modified query must fail loudly via FailOnMissEmbedder.
	driftedSuite := suite
	driftedSuite.Cases = append([]eval.Case(nil), suite.Cases...)
	driftedSuite.Cases[0].Query = "brand new uncached query text"
	if _, err := eval.Replay(ctx, eval.ReplayOptions{
		RepoRoot:    repo,
		SnapshotDir: snapDir,
		Suite:       driftedSuite,
		Mode:        eval.ReplayModeQuery,
	}); err == nil {
		t.Fatal("expected Replay() to fail on uncached query drift")
	} else if !strings.Contains(err.Error(), "cache miss") {
		t.Fatalf("expected cache miss error on drift, got: %v", err)
	}
}

func TestDiffReports_FlagsRegressionsAndPassesImprovements(t *testing.T) {
	base := eval.RunReport{
		Summary: eval.AggregateMetrics{
			Hybrid:           eval.IRMetrics{RecallAt10: 0.90, MRR: 0.85, NDCGAt10: 0.88},
			GraphDeltaRecall: 0.25,
			Budgets: map[string]eval.BudgetMetrics{
				"4000": {Tier1Recall: 0.80, CollabRecall: 0.70, AntiTargetRate: 0.05},
			},
		},
	}

	better := base
	better.Summary.Hybrid.MRR = 0.90
	better.Summary.Budgets = map[string]eval.BudgetMetrics{
		"4000": {Tier1Recall: 0.85, CollabRecall: 0.75, AntiTargetRate: 0.02},
	}
	okDiff := eval.DiffReports(base, better, eval.DefaultDiffThresholds())
	if okDiff.HasRegression {
		t.Fatalf("expected no regression for improved report, got: %+v", okDiff.Regressions)
	}

	worse := base
	worse.Summary.Hybrid.MRR = 0.70
	worse.Summary.Budgets = map[string]eval.BudgetMetrics{
		"4000": {Tier1Recall: 0.60, CollabRecall: 0.70, AntiTargetRate: 0.20},
	}
	badDiff := eval.DiffReports(base, worse, eval.DefaultDiffThresholds())
	if !badDiff.HasRegression || len(badDiff.Regressions) < 2 {
		t.Fatalf("expected regressions for MRR, Tier1Recall, and AntiTargetRate; got: %+v", badDiff)
	}
}

func TestOperationalInvariants_IncrementalCachePrivacyAndCleanRepo(t *testing.T) {
	ctx := context.Background()
	repo := initEvalFixtureRepo(t)

	op, err := eval.CheckOperationalInvariants(ctx, repo)
	if err != nil {
		t.Fatalf("CheckOperationalInvariants() error: %v", err)
	}
	if op.BodyEditEmbedCalls != 0 {
		t.Fatalf("expected 0 new embedder calls on body-only edit, got %d", op.BodyEditEmbedCalls)
	}
	if op.DeletedFileOrphanFTS != 0 || op.DeletedFileOrphanVec != 0 {
		t.Fatalf("expected 0 orphan rows after delete, got fts=%d vec=%d", op.DeletedFileOrphanFTS, op.DeletedFileOrphanVec)
	}
	if !op.RemoteBlockedByDefault {
		t.Fatal("expected remote embedding provider to be blocked by default")
	}
	if !op.TargetRepoUntouched {
		t.Fatal("expected target repository git status to remain untouched")
	}
}

func TestParserAndResolverEval_MultiLanguagePrecisionRecall(t *testing.T) {
	ctx := context.Background()
	report, err := eval.RunStaticParserEval(ctx)
	if err != nil {
		t.Fatalf("RunStaticParserEval() error: %v", err)
	}
	if len(report.Languages) < 8 {
		t.Fatalf("expected coverage across language packs, got %d languages", len(report.Languages))
	}
	if report.EdgePrecision < 0.90 {
		t.Fatalf("expected static edge precision >= 0.90, got %.3f", report.EdgePrecision)
	}
	if report.EdgeRecall < 0.85 {
		t.Fatalf("expected static edge recall >= 0.85, got %.3f", report.EdgeRecall)
	}
	if report.SkeletonCompressionRatio < 0.30 {
		t.Fatalf("expected skeleton compression ratio >= 0.30, got %.3f", report.SkeletonCompressionRatio)
	}
}

func TestCompositeMultiRepoRecordAndReplayOffline(t *testing.T) {
	ctx := context.Background()

	makeGitRepo := func(files map[string]string) string {
		dir := t.TempDir()
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		runGit := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Eval",
				"GIT_AUTHOR_EMAIL=eval@example.com",
				"GIT_COMMITTER_NAME=Eval",
				"GIT_COMMITTER_EMAIL=eval@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init", "-q")
		runGit("add", ".")
		runGit("commit", "-q", "--no-gpg-sign", "-m", "init")
		return dir
	}

	repoRust := makeGitRepo(map[string]string{
		"nfse-ffi/src/abi.rs": `/// Signs a DPS XML document over the C ABI.
#[no_mangle]
pub extern "C" fn nfse_sign_dps(req: *const u8) -> i32 {
    0
}
`,
	})
	repoC := makeGitRepo(map[string]string{
		"src/agent.c": `/* Local HTTP agent on port 1917 handling /issue signing requests. */
int agent_handle(const char *uri, const char *body) {
    if (strcmp(uri, "/issue") == 0) {
        return nfse_sign_dps(body);
    }
    return 0;
}
`,
	})

	suite := eval.Suite{
		Name: "multi-fixture",
		Repos: map[string]string{
			"libnfse":    repoRust,
			"nfse-agent": repoC,
		},
		Budgets: []int{4000, 12000},
		Depths:  []int{1},
		Cases: []eval.Case{
			{
				ID:                    "agent-to-ffi",
				Archetype:             "cross_layer",
				Query:                 "port 1917 agent_handle handling local HTTP /issue requests",
				MustHaveSymbols:       []string{"nfse-agent/src/agent.c:agent_handle"},
				MustHaveCollaborators: []string{"libnfse/nfse-ffi/src/abi.rs:nfse_sign_dps"},
				MustHaveFiles:         []string{"nfse-agent/src/agent.c", "libnfse/nfse-ffi/src/abi.rs"},
			},
		},
	}

	snapDir := filepath.Join(t.TempDir(), "multi-snap")
	rec, err := eval.Record(ctx, eval.RecordOptions{
		SnapshotDir:  snapDir,
		Suite:        suite,
		ProviderName: "test-hash",
		Embedder:     embedder.NewHashEmbedder("multi:hash:32", 32),
	})
	if err != nil {
		t.Fatalf("Record(composite) error: %v", err)
	}
	if len(rec.Manifest.Repos) != 2 || rec.Manifest.Repos["libnfse"].Commit == "" || rec.Manifest.Repos["nfse-agent"].Commit == "" {
		t.Fatalf("expected pinned commits for both repos in manifest, got %+v", rec.Manifest.Repos)
	}
	if rec.Summary.Budgets["4000"].CollabRecall < 1.0 {
		t.Fatalf("expected cross-repo FFI collaborator in 4000 bundle, got %.3f", rec.Summary.Budgets["4000"].CollabRecall)
	}

	// Replay offline in both query and full modes with FailOnMissEmbedder.
	for _, mode := range []eval.ReplayMode{eval.ReplayModeQuery, eval.ReplayModeFull} {
		rep, err := eval.Replay(ctx, eval.ReplayOptions{
			SnapshotDir: snapDir,
			Suite:       suite,
			Mode:        mode,
		})
		if err != nil {
			t.Fatalf("Replay(%s) composite error: %v", mode, err)
		}
		if rep.Summary.Hybrid.MRR != rec.Summary.Hybrid.MRR {
			t.Fatalf("composite replay(%s) MRR drift: got %.4f want %.4f", mode, rep.Summary.Hybrid.MRR, rec.Summary.Hybrid.MRR)
		}
	}
}

func initEvalFixtureRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()

	writeFile := func(rel, content string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("music/helper.go", `package music

import "strings"

func normalizeURL(raw string) string {
	return strings.TrimSpace(raw)
}
`)
	writeFile("music/song.go", `package music

// RefreshTempo re-fetches song key and tempo when attaching a streaming link.
func RefreshTempo(rawURL string) string {
	// Normalize URL before dispatching external lookup.
	return normalizeURL(rawURL)
}
`)
	writeFile("music/song_test.go", `package music

import "testing"

func TestRefreshTempo(t *testing.T) {
	if RefreshTempo(" https://example.com ") == "" {
		t.Fatal("empty")
	}
}
`)

	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Eval",
			"GIT_AUTHOR_EMAIL=eval@example.com",
			"GIT_COMMITTER_NAME=Eval",
			"GIT_COMMITTER_EMAIL=eval@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "--no-gpg-sign", "-m", "initial fixture")
	return repo
}
