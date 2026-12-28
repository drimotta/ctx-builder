package graph_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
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

func TestGraphExpandEdgeOrderAndReasonsDeterministicAcrossReindex(t *testing.T) {
	ctx := context.Background()

	runOnce := func(reverseInsert bool) ([]string, []string) {
		st, err := store.OpenSQLite(":memory:", 4)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		newID := func() domain.ID {
			id, err := domain.NewID()
			if err != nil {
				t.Fatal(err)
			}
			return id
		}

		fShared := newID()
		sShared := newID()
		if err := st.ReplaceFile(ctx, store.FileReplacement{
			File: domain.File{ID: fShared, Path: "pkg/shared.go", Language: domain.LangGo, ContentHash: "s"},
			Symbols: []domain.Symbol{{
				ID: sShared, FileID: fShared, Kind: domain.SymbolFunction,
				Name: "Helper", QualifiedName: "pkg.Helper", Signature: "func Helper()",
				ASTHash: "a", EmbedHash: "e",
			}},
			Vectors: map[domain.ID][]float32{sShared: {1, 0, 0, 0}},
		}); err != nil {
			t.Fatal(err)
		}

		// Two equal-score seeds both call pkg.Helper.
		type seedSpec struct {
			path string
			qn   string
		}
		specs := []seedSpec{
			{path: "pkg/a.go", qn: "pkg.Alpha"},
			{path: "pkg/b.go", qn: "pkg.Beta"},
		}
		if reverseInsert {
			specs[0], specs[1] = specs[1], specs[0]
		}

		var seeds []graph.Seed
		for _, sp := range specs {
			fid := newID()
			sid := newID()
			eid := newID()
			if err := st.ReplaceFile(ctx, store.FileReplacement{
				File: domain.File{ID: fid, Path: sp.path, Language: domain.LangGo, ContentHash: sp.qn},
				Symbols: []domain.Symbol{{
					ID: sid, FileID: fid, Kind: domain.SymbolFunction,
					Name: sp.qn, QualifiedName: sp.qn, Signature: "func " + sp.qn + "()",
					ASTHash: "a", EmbedHash: "e",
				}},
				Edges: []domain.Edge{{
					ID: eid, FromSymbolID: sid, ToSymbolID: sShared,
					ToName: "Helper", Kind: domain.EdgeCalls, Confidence: 1.0,
				}},
				Vectors: map[domain.ID][]float32{sid: {0, 1, 0, 0}},
			}); err != nil {
				t.Fatal(err)
			}
			recs, err := st.GetSymbolsByIDs(ctx, []domain.ID{sid})
			if err != nil || len(recs) != 1 {
				t.Fatal(err)
			}
			seeds = append(seeds, graph.Seed{Record: recs[0], Score: 0.5, Reason: "seed"})
		}

		exp, err := graph.Expand(ctx, st, seeds, graph.Options{Depth: 1, MaxSeeds: 5, MaxNodes: 10})
		if err != nil {
			t.Fatalf("Expand error: %v", err)
		}
		qnByID := make(map[domain.ID]string, len(exp.Nodes))
		var nodeSigs []string
		for _, n := range exp.Nodes {
			qnByID[n.Record.Symbol.ID] = n.Record.Symbol.QualifiedName
			nodeSigs = append(nodeSigs, n.Record.Symbol.QualifiedName+"|"+n.Reason)
		}
		var edgeSigs []string
		for _, e := range exp.Edges {
			edgeSigs = append(edgeSigs, qnByID[e.FromSymbolID]+"->"+qnByID[e.ToSymbolID]+":"+string(e.Kind))
		}
		return nodeSigs, edgeSigs
	}

	nodes1, edges1 := runOnce(false)
	nodes2, edges2 := runOnce(true)

	if len(nodes1) != len(nodes2) || len(edges1) != len(edges2) {
		t.Fatalf("count mismatch: (%v,%v) vs (%v,%v)", nodes1, edges1, nodes2, edges2)
	}
	for i := range nodes1 {
		if nodes1[i] != nodes2[i] {
			t.Fatalf("node/reason order differed at %d: %v vs %v", i, nodes1, nodes2)
		}
	}
	for i := range edges1 {
		if edges1[i] != edges2[i] {
			t.Fatalf("edge order differed at %d: %v vs %v", i, edges1, edges2)
		}
	}
}

func TestGraphExpandSkipsTestCallersUnlessIncludeTestsEnabled(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	newID := func() domain.ID {
		id, err := domain.NewID()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	fProd, sProd := newID(), newID()
	fTest, sTest, eTest := newID(), newID(), newID()
	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fProd, Path: "internal/config/privacy.go", Language: domain.LangGo, ContentHash: "p"},
		Symbols: []domain.Symbol{{
			ID: sProd, FileID: fProd, Kind: domain.SymbolFunction,
			Name: "ResolveProvider", QualifiedName: "config.ResolveProvider", Signature: "func ResolveProvider()",
		}},
		Vectors: map[domain.ID][]float32{sProd: {1, 0, 0, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fTest, Path: "internal/config/config_test.go", Language: domain.LangGo, ContentHash: "t"},
		Symbols: []domain.Symbol{{
			ID: sTest, FileID: fTest, Kind: domain.SymbolFunction,
			Name: "TestResolveProvider", QualifiedName: "config_test.TestResolveProvider", Signature: "func TestResolveProvider(t *testing.T)",
		}},
		Edges: []domain.Edge{{
			ID: eTest, FromSymbolID: sTest, ToSymbolID: sProd,
			ToName: "ResolveProvider", Kind: domain.EdgeCalls, Confidence: 1.0,
		}},
		Vectors: map[domain.ID][]float32{sTest: {0, 1, 0, 0}},
	}); err != nil {
		t.Fatal(err)
	}

	recs, err := st.GetSymbolsByIDs(ctx, []domain.ID{sProd})
	if err != nil || len(recs) != 1 {
		t.Fatal(err)
	}
	seeds := []graph.Seed{{Record: recs[0], Score: 1.0, Reason: "seed"}}

	// Default (IncludeTests=false): test caller must be excluded.
	prodExp, err := graph.Expand(ctx, st, seeds, graph.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range prodExp.Nodes {
		if n.Record.FilePath == "internal/config/config_test.go" {
			t.Fatalf("expected test caller to be excluded when IncludeTests=false; got %+v", prodExp.Nodes)
		}
	}

	// IncludeTests=true: test caller should be expanded normally.
	testOpts := graph.DefaultOptions()
	testOpts.IncludeTests = true
	testExp, err := graph.Expand(ctx, st, seeds, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	foundTest := false
	for _, n := range testExp.Nodes {
		if n.Record.Symbol.QualifiedName == "config_test.TestResolveProvider" {
			foundTest = true
		}
	}
	if !foundTest {
		t.Fatalf("expected test caller when IncludeTests=true; got %+v", testExp.Nodes)
	}
}
