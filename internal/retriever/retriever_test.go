package retriever_test

import (
	"context"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"

	"os"
	"path/filepath"
)

func TestScanHintsExtractsPathsAndIdentifiersWithoutMutatingQuery(t *testing.T) {
	raw := "2026-12-27T11:00:00Z trace=019555aa error in app/models/song.rb at Song#refresh_key_and_tempo calling AudioAnalyzer"
	hints := retriever.ScanHints(raw)

	var foundPath, foundIdent bool
	for _, p := range hints.FilePaths {
		if p == "app/models/song.rb" {
			foundPath = true
		}
	}
	for _, id := range hints.Identifiers {
		if id == "AudioAnalyzer" || id == "refresh_key_and_tempo" {
			foundIdent = true
		}
	}
	if !foundPath {
		t.Errorf("expected file path hint app/models/song.rb, got %+v", hints.FilePaths)
	}
	if !foundIdent {
		t.Errorf("expected identifier hints, got %+v", hints.Identifiers)
	}
}

func TestHybridRetrieverRanksRelevantSymbolFirstWithRRF(t *testing.T) {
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

	writeFile("app/models/song.rb", `
class Song
  # Re-fetches musical key and tempo for an existing song when a new streaming link is added.
  def refresh_key_and_tempo(link)
    AudioAnalyzer.fetch(link.url)
  end
end
`)
	writeFile("app/services/billing.rb", `
class Billing
  # Charges the customer credit card for a monthly subscription invoice.
  def charge_invoice(account)
    account.charge
  end
end
`)

	reg := parser.NewRegistry(ruby.New())
	st, err := store.OpenSQLite(":memory:", 32)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:hash:32", 32)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}

	ret := retriever.New(st, emb)
	res, err := ret.Search(ctx, "re-fetch key and tempo for an existing song after adding a streaming link", retriever.DefaultOptions())
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}
	if len(res.Candidates) == 0 {
		t.Fatal("expected at least one candidate")
	}
	if res.Candidates[0].Record.Symbol.QualifiedName != "Song#refresh_key_and_tempo" {
		t.Fatalf("expected top hit Song#refresh_key_and_tempo, got %q (all=%+v)",
			res.Candidates[0].Record.Symbol.QualifiedName, res.Candidates)
	}
	if res.Candidates[0].RRFScore <= 0 || res.Candidates[0].VecRank == 0 || res.Candidates[0].FTSRank == 0 {
		t.Errorf("expected both vector and FTS5 ranks populated on top hit: %+v", res.Candidates[0])
	}
}

func TestHybridRetrieverBoostsMentionedFilePath(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	f1, _ := domain.NewID()
	s1, _ := domain.NewID()
	f2, _ := domain.NewID()
	s2, _ := domain.NewID()

	// Both files have identical vectors and docs; only file path differs.
	for _, item := range []struct {
		fid, sid domain.ID
		path     string
	}{
		{f1, s1, "app/services/alpha.rb"},
		{f2, s2, "app/services/target_worker.rb"},
	} {
		err := st.ReplaceFile(ctx, store.FileReplacement{
			File: domain.File{ID: item.fid, Path: item.path, Language: domain.LangRuby, ContentHash: "h"},
			Symbols: []domain.Symbol{{
				ID: item.sid, FileID: item.fid, Kind: domain.SymbolMethod,
				Name: "run", QualifiedName: "Worker#run", Signature: "def run",
				DocComment: "Executes background synchronization job.",
			}},
			Vectors: map[domain.ID][]float32{item.sid: {1, 0, 0, 0}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	ret := retriever.New(st, embedder.NewHashEmbedder("test:4", 4))
	res, err := ret.Search(ctx, "background job failed in app/services/target_worker.rb", retriever.DefaultOptions())
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}
	if len(res.Candidates) < 2 {
		t.Fatalf("expected 2 candidates, got %d", len(res.Candidates))
	}
	if res.Candidates[0].Record.FilePath != "app/services/target_worker.rb" {
		t.Fatalf("expected path-boosted file first, got %q", res.Candidates[0].Record.FilePath)
	}
	if res.Candidates[0].PathBoost <= 0 {
		t.Fatalf("expected positive PathBoost, got %f", res.Candidates[0].PathBoost)
	}
}

func TestHybridRetrieverDemotesTestFilesUnlessQueryMentionsTests(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fTest, _ := domain.NewID()
	sTest, _ := domain.NewID()
	fProd, _ := domain.NewID()
	sProd, _ := domain.NewID()

	// Give identical vectors and comments to test and production files.
	for _, item := range []struct {
		fid, sid domain.ID
		path, qn string
	}{
		{fTest, sTest, "internal/server/link_test.go", "server_test.TestCreateLink"},
		{fProd, sProd, "internal/server/link.go", "server.Server.handleCreateLink"},
	} {
		err := st.ReplaceFile(ctx, store.FileReplacement{
			File: domain.File{ID: item.fid, Path: item.path, Language: domain.LangGo, ContentHash: "h"},
			Symbols: []domain.Symbol{{
				ID: item.sid, FileID: item.fid, Kind: domain.SymbolFunction,
				Name: item.qn, QualifiedName: item.qn, Signature: "func " + item.qn,
				DocComment: "Creates a new streaming link for a song.",
			}},
			Vectors: map[domain.ID][]float32{item.sid: {1, 0, 0, 0}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	ret := retriever.New(st, embedder.NewHashEmbedder("test:4", 4))
	res, err := ret.Search(ctx, "add a new streaming link to a song", retriever.DefaultOptions())
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}
	if len(res.Candidates) < 2 {
		t.Fatalf("expected 2 candidates, got %d", len(res.Candidates))
	}
	if res.Candidates[0].Record.FilePath != "internal/server/link.go" {
		t.Fatalf("expected production file to outrank test file, got %q first", res.Candidates[0].Record.FilePath)
	}
	if res.Candidates[0].RRFScore <= res.Candidates[1].RRFScore {
		t.Fatalf("expected strictly higher score for production file (%f) than test file (%f)",
			res.Candidates[0].RRFScore, res.Candidates[1].RRFScore)
	}
}

func TestScanHintsExtractsSQLAndCSSAndQueryTargetsTestsUsesWordBoundaries(t *testing.T) {
	hints := retriever.ScanHints("check db/migrations/001_songs.sql and assets/theme.css for layout bug")
	foundSQL, foundCSS := false, false
	for _, p := range hints.FilePaths {
		if p == "db/migrations/001_songs.sql" {
			foundSQL = true
		}
		if p == "assets/theme.css" {
			foundCSS = true
		}
	}
	if !foundSQL || !foundCSS {
		t.Fatalf("expected .sql and .css path hints, got %+v", hints.FilePaths)
	}

	if retriever.QueryTargetsTests("specify provider precedence for the latest index") {
		t.Fatal("QueryTargetsTests falsely matched substrings 'specify'/'latest'")
	}
	if !retriever.QueryTargetsTests("show the unit test for CachedEmbedder") {
		t.Fatal("QueryTargetsTests failed to match explicit 'unit test'")
	}
}

func TestHybridRetrieverBoostsMentionedIdentifierWithinSameFile(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fid, _ := domain.NewID()
	sOther, _ := domain.NewID()
	sTarget, _ := domain.NewID()
	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fid, Path: "internal/store/sqlite.go", Language: domain.LangGo, ContentHash: "h"},
		Symbols: []domain.Symbol{
			{
				ID: sOther, FileID: fid, Kind: domain.SymbolMethod,
				Name: "ListFiles", QualifiedName: "store.SQLiteStore.ListFiles",
				Signature: "func (s *SQLiteStore) ListFiles()", DocComment: "Lists files in sqlite store.",
			},
			{
				ID: sTarget, FileID: fid, Kind: domain.SymbolMethod,
				Name: "SearchFTS", QualifiedName: "store.SQLiteStore.SearchFTS",
				Signature: "func (s *SQLiteStore) SearchFTS()", DocComment: "Lists files in sqlite store.",
			},
		},
		Vectors: map[domain.ID][]float32{
			sOther:  {1, 0, 0, 0},
			sTarget: {1, 0, 0, 0},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ret := retriever.New(st, embedder.NewHashEmbedder("test:4", 4))
	res, err := ret.Search(ctx, "panic in internal/store/sqlite.go at SearchFTS", retriever.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) < 2 {
		t.Fatalf("expected 2 candidates, got %d", len(res.Candidates))
	}
	if res.Candidates[0].Record.Symbol.Name != "SearchFTS" {
		t.Fatalf("expected identifier-boosted SearchFTS first, got %q", res.Candidates[0].Record.Symbol.QualifiedName)
	}
	if res.Candidates[0].IdentBoost <= 0 {
		t.Fatalf("expected positive IdentBoost, got %f", res.Candidates[0].IdentBoost)
	}
}

func TestHybridRetrieverDemotesCSSOnNonStylingQueriesAndInlineRustTests(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fCSS, sCSS := domain.ID("01900000-0000-7000-8000-000000000001"), domain.ID("01900000-0000-7000-8000-000000000002")
	fJS, sJS := domain.ID("01900000-0000-7000-8000-000000000003"), domain.ID("01900000-0000-7000-8000-000000000004")
	fRS, sRSProd, sRSTest := domain.ID("01900000-0000-7000-8000-000000000005"), domain.ID("01900000-0000-7000-8000-000000000006"), domain.ID("01900000-0000-7000-8000-000000000007")

	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fCSS, Path: "src/styles/modal.css", Language: domain.LangCSS, ContentHash: "c"},
		Symbols: []domain.Symbol{{
			ID: sCSS, FileID: fCSS, Kind: domain.SymbolStruct,
			Name: ".modal", QualifiedName: ".modal", Signature: ".modal",
			DocComment: "Preview modal dialog for submitting a signed statement.",
		}},
		Vectors: map[domain.ID][]float32{sCSS: {1, 0, 0, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fJS, Path: "src/lib/issuing.js", Language: domain.LangTypeScript, ContentHash: "j"},
		Symbols: []domain.Symbol{{
			ID: sJS, FileID: fJS, Kind: domain.SymbolFunction,
			Name: "issue", QualifiedName: "issue", Signature: "export async function issue()",
			DocComment: "Preview modal dialog for submitting a signed statement.",
		}},
		Vectors: map[domain.ID][]float32{sJS: {1, 0, 0, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{ID: fRS, Path: "nfse/src/dps.rs", Language: domain.LangRust, ContentHash: "r"},
		Symbols: []domain.Symbol{
			{
				ID: sRSTest, FileID: fRS, Kind: domain.SymbolMethod,
				Name: "signs_dps", QualifiedName: "tests::signs_dps", Signature: "fn signs_dps()",
				DocComment: "Signs the DPS document with RSA key.",
			},
			{
				ID: sRSProd, FileID: fRS, Kind: domain.SymbolFunction,
				Name: "sign_dps", QualifiedName: "sign_dps", Signature: "pub fn sign_dps()",
				DocComment: "Signs the DPS document with RSA key.",
			},
		},
		Vectors: map[domain.ID][]float32{
			sRSTest: {0, 1, 0, 0},
			sRSProd: {0, 1, 0, 0},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ret := retriever.New(st, embedder.NewHashEmbedder("test:4", 4))
	res, err := ret.Search(ctx, "how does clicking preview open the modal and submit the signed statement?", retriever.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) < 2 || res.Candidates[0].Record.FilePath != "src/lib/issuing.js" {
		t.Fatalf("expected JS logic to outrank CSS rule on non-styling query, got %+v", res.Candidates)
	}

	rsRes, err := ret.Search(ctx, "signs the DPS document with RSA key", retriever.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(rsRes.Candidates) < 2 || rsRes.Candidates[0].Record.Symbol.QualifiedName != "sign_dps" {
		t.Fatalf("expected production sign_dps to outrank inline Rust tests::signs_dps, got %+v", rsRes.Candidates)
	}
}
