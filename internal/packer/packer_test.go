package packer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/golang"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func TestPackEnforcesTokenBudgetTiersAndSkeletons(t *testing.T) {
	ctx := context.Background()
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

	writeFile("app/models/song.rb", `class Song
  # Re-fetches musical key and tempo when a new streaming link is attached.
  def refresh_key_and_tempo(link)
    AudioAnalyzer.fetch_bpm(link.url)
  end

  def other_helper
    42
  end
end
`)
	writeFile("app/services/audio_analyzer.rb", `class AudioAnalyzer
  # Calls external audio metadata service to detect BPM and musical key.
  def self.fetch_bpm(url)
    # Long body to test tier demotion under tight budgets.
    step1 = url.strip
    step2 = step1.downcase
    step3 = step2 + "?analyze=true"
    step4 = step3 + "&fields=key,tempo"
    step4
  end
end
`)

	reg := parser.NewRegistry(ruby.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:16", 16)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListAllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var nodes []graph.Node
	for i, r := range all {
		nodes = append(nodes, graph.Node{
			Record: r,
			Score:  float64(len(all)-i) / float64(len(all)),
			Hop:    0,
			Reason: "seed",
		})
	}

	// Generous budget should include full code and file skeletons.
	resGenerous, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot: repo,
		Query:    "re-fetch key and tempo",
		Expanded: graph.ExpandedGraph{Nodes: nodes},
		Budget:   4000,
	})
	if err != nil {
		t.Fatalf("Pack(generous) error: %v", err)
	}
	if resGenerous.Bundle.TokenCount > 4000 {
		t.Fatalf("generous bundle exceeded budget: %d > 4000", resGenerous.Bundle.TokenCount)
	}
	var hasFull bool
	for _, s := range resGenerous.Bundle.Symbols {
		if s.Tier == domain.TierFull && strings.Contains(s.Source, "def ") {
			hasFull = true
		}
	}
	if !hasFull {
		t.Fatalf("expected at least one TierFull symbol with source code, got %+v", resGenerous.Bundle.Symbols)
	}
	if len(resGenerous.Bundle.Skeletons) == 0 {
		t.Fatal("expected file skeletons to be included under generous budget")
	}

	// Tight budget must strictly respect TokenCount <= Budget and track dropped items or demote tiers.
	resTight, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot: repo,
		Query:    "re-fetch key and tempo",
		Expanded: graph.ExpandedGraph{Nodes: nodes},
		Budget:   140,
	})
	if err != nil {
		t.Fatalf("Pack(tight) error: %v", err)
	}
	if resTight.Bundle.TokenCount > 140 {
		t.Fatalf("tight bundle exceeded budget: %d > 140", resTight.Bundle.TokenCount)
	}
	if len(resTight.Bundle.Symbols) == 0 {
		t.Fatal("expected tight bundle to still fit at least one symbol")
	}
	if len(resTight.Dropped) == 0 && len(resTight.Bundle.Symbols) == len(nodes) {
		var sawSig bool
		for _, s := range resTight.Bundle.Symbols {
			if s.Tier == domain.TierSignature {
				sawSig = true
			}
		}
		if !sawSig {
			t.Fatalf("expected tight budget to either demote to TierSignature or drop overflow symbols")
		}
	}
}

func TestPackSuppressesRedundantMethodReceiverEdges(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	src := `package tracker

// Issue is a canonical issue record.
type Issue struct {
	Key string
}

// Client talks to a tracker API.
type Client struct {
	BaseURL string
}

// Fetch retrieves an issue by key.
func (c *Client) Fetch(key string) Issue {
	return c.decode(key)
}

func (c *Client) decode(key string) Issue {
	return Issue{Key: key}
}
`
	full := filepath.Join(repo, "tracker.go")
	if err := os.WriteFile(full, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := parser.NewRegistry(golang.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:16", 16)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListAllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}
	edges, err := st.ListAllEdges(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var nodes []graph.Node
	symByID := make(map[domain.ID]store.SymbolRecord, len(all))
	for i, r := range all {
		symByID[r.Symbol.ID] = r
		nodes = append(nodes, graph.Node{
			Record: r,
			Score:  float64(len(all)-i) / float64(len(all)),
			Reason: "seed",
		})
	}

	res, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot: repo,
		Query:    "fetch tracker issue",
		Expanded: graph.ExpandedGraph{Nodes: nodes, Edges: edges},
		Budget:   4000,
	})
	if err != nil {
		t.Fatalf("Pack() error: %v", err)
	}

	var hasTypeIssue, hasCallDecode bool
	for _, e := range res.Bundle.Edges {
		from := symByID[e.FromSymbolID].Symbol.QualifiedName
		to := symByID[e.ToSymbolID].Symbol.QualifiedName
		if e.Kind == domain.EdgeReferencesType && from == "tracker.Client.Fetch" && to == "tracker.Client" {
			t.Errorf("redundant receiver edge should be suppressed: %s -> %s", from, to)
		}
		if e.Kind == domain.EdgeReferencesType && from == "tracker.Client.Fetch" && to == "tracker.Issue" {
			hasTypeIssue = true
		}
		if e.Kind == domain.EdgeCalls && from == "tracker.Client.Fetch" && to == "tracker.Client.decode" {
			hasCallDecode = true
		}
	}
	if !hasTypeIssue || !hasCallDecode {
		t.Errorf("expected non-receiver edges preserved (issue=%v decode=%v); edges=%+v", hasTypeIssue, hasCallDecode, res.Bundle.Edges)
	}
}

func TestPackCompactModeEmitsOnlySignaturesAndNoSkeletons(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	src := `package tracker

// Fetch retrieves an issue by key.
func Fetch(key string) string {
	return "issue:" + key
}
`
	if err := os.WriteFile(filepath.Join(repo, "tracker.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := parser.NewRegistry(golang.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:16", 16)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListAllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []graph.Node
	for _, r := range all {
		nodes = append(nodes, graph.Node{Record: r, Score: 1.0, Reason: "seed"})
	}

	res, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot: repo,
		Query:    "fetch issue",
		Expanded: graph.ExpandedGraph{Nodes: nodes},
		Budget:   4000,
		Compact:  true,
	})
	if err != nil {
		t.Fatalf("Pack(compact) error: %v", err)
	}
	if len(res.Bundle.Symbols) == 0 {
		t.Fatal("expected symbols in compact bundle")
	}
	for _, s := range res.Bundle.Symbols {
		if s.Tier != domain.TierSignature {
			t.Errorf("symbol %s tier = %q, want %q in compact mode", s.Symbol.QualifiedName, s.Tier, domain.TierSignature)
		}
		if strings.Contains(s.Source, `"issue:"`) {
			t.Errorf("compact mode should omit full body, got:\n%s", s.Source)
		}
		if !strings.Contains(s.Source, "// Doc: Fetch retrieves an issue by key.") {
			t.Errorf("expected Go Tier 2 snippet to use '// Doc:' comment prefix, got:\n%s", s.Source)
		}
		if strings.Contains(s.Source, "# Doc:") {
			t.Errorf("Go Tier 2 snippet must not use '# Doc:', got:\n%s", s.Source)
		}
	}
	if len(res.Bundle.Skeletons) != 0 {
		t.Errorf("expected 0 file skeletons in compact mode, got %d", len(res.Bundle.Skeletons))
	}
}

func TestPackPromotesTopSeedOperationClassIntoTier1WhenUnderSoftCap(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	// Build a realistic ~550-token Ruby operation class (>350 largeContainerTokenThreshold,
	// <=1100 soft cap) whose doc comment is on the class itself, not #call.
	var bodyLines strings.Builder
	bodyLines.WriteString("# Builds and numbers a DPS for the agent to sign and attaches it to a payment.\n")
	bodyLines.WriteString("class CreateFiscalStatement\n")
	bodyLines.WriteString("  def call(user_id:, params:)\n")
	for i := 0; i < 45; i++ {
		bodyLines.WriteString("    step_result = validate_field_value(params, :amount, :competence, :payer)\n")
	}
	bodyLines.WriteString("    step_result\n")
	bodyLines.WriteString("  end\n")
	bodyLines.WriteString("end\n")
	src := bodyLines.String()

	if err := os.WriteFile(filepath.Join(repo, "create.rb"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := parser.NewRegistry(ruby.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:16", 16)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListAllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var classRec store.SymbolRecord
	for _, r := range all {
		if r.Symbol.Kind == domain.SymbolClass {
			classRec = r
		}
	}
	if classRec.Symbol.ID.IsZero() {
		t.Fatal("failed to locate Ruby class symbol")
	}

	res, err := packer.Pack(ctx, st, packer.Request{
		RepoRoot: repo,
		Query:    "build and number a DPS for signing",
		Expanded: graph.ExpandedGraph{
			Nodes: []graph.Node{{Record: classRec, Score: 0.95, Hop: 0, Reason: "seed"}},
		},
		Budget: 4000,
	})
	if err != nil {
		t.Fatalf("Pack() error: %v", err)
	}
	if len(res.Bundle.Symbols) != 1 || res.Bundle.Symbols[0].Tier != domain.TierFull {
		t.Fatalf("expected top-ranked class seed (~550 tokens) to pack as TierFull, got %+v", res.Bundle.Symbols)
	}
}
