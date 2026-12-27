package store_test

import (
	"context"
	"math"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func mustID(t *testing.T) domain.ID {
	t.Helper()
	id, err := domain.NewID()
	if err != nil {
		t.Fatalf("domain.NewID() failed: %v", err)
	}
	return id
}

func TestSQLiteStoreReplaceSearchPruneAndStats(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:", 4)
	if err != nil {
		t.Fatalf("OpenSQLite(:memory:) error: %v", err)
	}
	defer st.Close()

	fileSongID := mustID(t)
	symRefreshID := mustID(t)
	symHelperID := mustID(t)
	edgeID := mustID(t)

	err = st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{
			ID:          fileSongID,
			Path:        "app/models/song.rb",
			Language:    domain.LangRuby,
			ContentHash: "hash-song-1",
			MtimeNS:     100,
			ByteSize:    256,
			IndexedAt:   1000,
		},
		Skeleton: "class Song\n  def refresh_key_and_tempo(link)\n    # ...\n  end\nend\n",
		Imports:  []string{"audio_analyzer"},
		Symbols: []domain.Symbol{
			{
				ID:               symRefreshID,
				FileID:           fileSongID,
				Kind:             domain.SymbolMethod,
				Name:             "refresh_key_and_tempo",
				QualifiedName:    "Song#refresh_key_and_tempo",
				Signature:        "def refresh_key_and_tempo(link)",
				DocComment:       "Re-fetches key and tempo after attaching a new streaming link.",
				RationaleComment: "Runs async so link creation stays fast.",
				StartLine:        5,
				EndLine:          12,
				ASTHash:          "ast-refresh",
				EmbedHash:        "emb-refresh",
				TokenEstimate:    42,
			},
			{
				ID:            symHelperID,
				FileID:        fileSongID,
				Kind:          domain.SymbolMethod,
				Name:          "normalize_url",
				QualifiedName: "Song#normalize_url",
				Signature:     "def normalize_url(raw)",
				StartLine:     14,
				EndLine:       17,
				ASTHash:       "ast-norm",
				EmbedHash:     "emb-norm",
				TokenEstimate: 12,
			},
		},
		Edges: []domain.Edge{
			{
				ID:           edgeID,
				FromSymbolID: symRefreshID,
				ToSymbolID:   symHelperID,
				ToName:       "normalize_url",
				Kind:         domain.EdgeCalls,
				Confidence:   1.0,
			},
		},
		Vectors: map[domain.ID][]float32{
			symRefreshID: {1, 0, 0, 0},
			symHelperID:  {0, 1, 0, 0},
		},
	})
	if err != nil {
		t.Fatalf("ReplaceFile(song.rb) error: %v", err)
	}

	// Add a second unrelated file.
	fileAuthID := mustID(t)
	symLoginID := mustID(t)
	err = st.ReplaceFile(ctx, store.FileReplacement{
		File: domain.File{
			ID:          fileAuthID,
			Path:        "app/services/auth.rb",
			Language:    domain.LangRuby,
			ContentHash: "hash-auth-1",
			MtimeNS:     200,
			ByteSize:    128,
			IndexedAt:   1001,
		},
		Skeleton: "class Auth; end\n",
		Symbols: []domain.Symbol{
			{
				ID:            symLoginID,
				FileID:        fileAuthID,
				Kind:          domain.SymbolMethod,
				Name:          "login",
				QualifiedName: "Auth#login",
				Signature:     "def login(email, password)",
				DocComment:    "Authenticates a user session.",
				StartLine:     2,
				EndLine:       9,
				ASTHash:       "ast-login",
				EmbedHash:     "emb-login",
				TokenEstimate: 25,
			},
		},
		Vectors: map[domain.ID][]float32{
			symLoginID: {0, 0, 1, 0},
		},
	})
	if err != nil {
		t.Fatalf("ReplaceFile(auth.rb) error: %v", err)
	}

	// Verify stats.
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats() error: %v", err)
	}
	if stats.Files != 2 || stats.Symbols != 3 || stats.DocumentedSymbols != 2 || stats.Edges != 1 || stats.Vectors != 3 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Verify skeleton retrieval.
	skel, ok, err := st.GetFileSkeleton(ctx, "app/models/song.rb")
	if err != nil || !ok || skel.Content == "" {
		t.Fatalf("GetFileSkeleton failed: ok=%v err=%v skel=%+v", ok, err, skel)
	}

	// Verify FTS5 BM25 search with punctuation-heavy input.
	ftsHits, err := st.SearchFTS(ctx, "Song#refresh_key_and_tempo: key/tempo (streaming link)!", 5)
	if err != nil {
		t.Fatalf("SearchFTS() error: %v", err)
	}
	if len(ftsHits) == 0 || ftsHits[0].SymbolID != symRefreshID {
		t.Fatalf("expected top FTS hit to be symRefreshID (%s), got %+v", symRefreshID, ftsHits)
	}

	// Verify sqlite-vec cosine KNN search.
	vecHits, err := st.SearchVector(ctx, []float32{0.95, 0.05, 0, 0}, 3)
	if err != nil {
		t.Fatalf("SearchVector() error: %v", err)
	}
	if len(vecHits) != 3 || vecHits[0].SymbolID != symRefreshID {
		t.Fatalf("expected top vector hit symRefreshID (%s), got %+v", symRefreshID, vecHits)
	}
	if vecHits[0].Score <= vecHits[1].Score {
		t.Fatalf("expected descending similarity scores, got %+v", vecHits)
	}

	// Verify edge queries.
	outEdges, err := st.ListEdgesFrom(ctx, []domain.ID{symRefreshID})
	if err != nil || len(outEdges) != 1 || outEdges[0].ToSymbolID != symHelperID {
		t.Fatalf("ListEdgesFrom unexpected: edges=%+v err=%v", outEdges, err)
	}
	inEdges, err := st.ListEdgesTo(ctx, []domain.ID{symHelperID})
	if err != nil || len(inEdges) != 1 || inEdges[0].FromSymbolID != symRefreshID {
		t.Fatalf("ListEdgesTo unexpected: edges=%+v err=%v", inEdges, err)
	}

	// Verify pruning deleted files cleans symbols, FTS5, and vectors.
	pruned, err := st.DeleteFilesNotIn(ctx, map[string]struct{}{"app/models/song.rb": {}})
	if err != nil {
		t.Fatalf("DeleteFilesNotIn() error: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected 1 file pruned, got %d", pruned)
	}
	ftsAfter, err := st.SearchFTS(ctx, "Authenticates user session login", 5)
	if err != nil {
		t.Fatalf("SearchFTS after prune error: %v", err)
	}
	if len(ftsAfter) != 0 {
		t.Fatalf("expected pruned auth symbol to disappear from FTS5, got %+v", ftsAfter)
	}
	vecAfter, err := st.SearchVector(ctx, []float32{0, 0, 1, 0}, 5)
	if err != nil {
		t.Fatalf("SearchVector after prune error: %v", err)
	}
	for _, h := range vecAfter {
		if h.SymbolID == symLoginID {
			t.Fatalf("pruned symbol %s still returned from SearchVector", symLoginID)
		}
	}
}

func TestSQLiteEmbeddingCacheRoundTrip(t *testing.T) {
	ctx := context.Background()
	cache, err := store.OpenEmbeddingCache(":memory:")
	if err != nil {
		t.Fatalf("OpenEmbeddingCache() error: %v", err)
	}
	defer cache.Close()

	want := []float32{0.25, -0.5, 0.75, 1.0}
	if err := cache.Put(ctx, "nomic-embed-text", "hash-1", want); err != nil {
		t.Fatalf("Put() error: %v", err)
	}

	got, ok, err := cache.Get(ctx, "nomic-embed-text", "hash-1")
	if err != nil || !ok {
		t.Fatalf("Get() failed: ok=%v err=%v", ok, err)
	}
	if len(got) != len(want) {
		t.Fatalf("vector length = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Fatalf("vec[%d] = %f, want %f", i, got[i], want[i])
		}
	}

	// Different model ID must miss cache.
	if _, ok, err := cache.Get(ctx, "text-embedding-004", "hash-1"); err != nil || ok {
		t.Fatalf("expected cache miss for different model, got ok=%v err=%v", ok, err)
	}
}
