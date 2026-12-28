package eval_test

import (
	"context"
	"path/filepath"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/eval"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func TestSelfSuite_LoadsValidatesAndRunsOffline(t *testing.T) {
	ctx := context.Background()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	suitePath := filepath.Join(repoRoot, "evals", "ctx-builder.yml")

	suite, err := eval.LoadSuite(suitePath)
	if err != nil {
		t.Fatalf("LoadSuite(%q) error: %v", suitePath, err)
	}
	if len(suite.Cases) < 15 {
		t.Fatalf("expected >= 15 self-hosted cases, got %d", len(suite.Cases))
	}

	// Validate every ground-truth symbol and file label against the real repo AST.
	st, err := store.OpenSQLite(":memory:", 32)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("self:hash:32", 32)
	if _, err := indexer.New(app.NewDefaultRegistry(), st, emb).Index(ctx, indexer.Options{
		RepoRoot:    repoRoot,
		ExtraIgnore: suite.Ignore,
		Full:        true,
	}); err != nil {
		t.Fatalf("index self repo: %v", err)
	}

	problems, err := eval.ValidateSuiteAgainstStore(ctx, st, suite)
	if err != nil {
		t.Fatalf("ValidateSuiteAgainstStore() error: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("self-hosted suite has invalid labels:\n%v", problems)
	}

	report, err := eval.RunOfflineSuite(ctx, repoRoot, suite, emb)
	if err != nil {
		t.Fatalf("RunOfflineSuite() error: %v", err)
	}
	if report.Summary.CaseCount != len(suite.Cases) {
		t.Fatalf("CaseCount = %d, want %d", report.Summary.CaseCount, len(suite.Cases))
	}
	for k, bm := range report.Summary.Budgets {
		if !bm.BudgetAdhered {
			t.Errorf("budget %s failed strict budget adherence (rate=%.2f)", k, bm.BudgetAdhereRate)
		}
	}
}
