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
