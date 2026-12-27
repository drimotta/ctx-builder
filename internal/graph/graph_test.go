package graph_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func TestGraphExpandPullsInUndocumentedCalleeTypeAndCaller(t *testing.T) {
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

	// Undocumented helper class/method that Song depends on.
	writeFile("app/services/audio_analyzer.rb", `
class AudioAnalyzer
  def self.fetch_bpm(url)
    url
  end
end
`)
	// Seed method.
	writeFile("app/models/song.rb", `require_relative "../services/audio_analyzer"

class Song
  # Re-fetches key and tempo when a new streaming link is attached.
  def refresh_key_and_tempo(link)
    AudioAnalyzer.fetch_bpm(link.url)
  end
end
`)
	// Caller controller invoking Song#refresh_key_and_tempo.
	writeFile("app/controllers/streaming_links_controller.rb", `require_relative "../models/song"

class StreamingLinksController
  def create(song, link)
    song.refresh_key_and_tempo(link)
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
	var seedRec store.SymbolRecord
	for _, r := range all {
		if r.Symbol.QualifiedName == "Song#refresh_key_and_tempo" {
			seedRec = r
		}
	}
	if seedRec.Symbol.ID.IsZero() {
		t.Fatal("failed to locate seed symbol")
	}

	exp, err := graph.Expand(ctx, st, []graph.Seed{
		{Record: seedRec, Score: 1.0, Reason: "seed"},
	}, graph.Options{Depth: 1, MaxSeeds: 5, MaxNodes: 20})
	if err != nil {
		t.Fatalf("Expand() error: %v", err)
	}

	found := make(map[string]graph.Node)
	for _, n := range exp.Nodes {
		found[n.Record.Symbol.QualifiedName] = n
	}

	for _, want := range []string{
		"Song#refresh_key_and_tempo",
		"AudioAnalyzer.fetch_bpm",
		"AudioAnalyzer",
		"StreamingLinksController#create",
	} {
		if _, ok := found[want]; !ok {
			t.Errorf("expected expanded graph to include %q; got nodes: %+v", want, found)
		}
	}
	if len(exp.Edges) == 0 {
		t.Error("expected connecting edges in ExpandedGraph")
	}
}
