package indexer_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/golang"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

type spyEmbedder struct {
	inner     embedder.Embedder
	callCount int
	textCount int
}

func (s *spyEmbedder) ModelID() string { return s.inner.ModelID() }
func (s *spyEmbedder) Dimensions() int { return s.inner.Dimensions() }
func (s *spyEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.callCount++
	s.textCount += len(texts)
	return s.inner.Embed(ctx, texts)
}

func writeFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalIndexBodyOnlyEditCrossFileEdgesAndWorktreeCache(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	writeFixture(t, repo, "app/services/audio_analyzer.rb", `
# Fetches musical key and tempo for a streaming URL.
class AudioAnalyzer
  def self.fetch(url)
    url.strip
  end
end
`)
	writeFixture(t, repo, "app/models/song.rb", `require_relative "../services/audio_analyzer"

class Song
  # Re-fetches key and tempo when a new streaming link is attached.
  def refresh_key_and_tempo(link)
    AudioAnalyzer.fetch(link.url)
  end
end
`)

	reg := parser.NewRegistry(golang.New(), ruby.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cache, err := store.OpenEmbeddingCache(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	spy := &spyEmbedder{inner: embedder.NewHashEmbedder("test:hash:16", 16)}
	runner := indexer.New(reg, st, embedder.NewCached(spy, cache))

	// 1. Initial index.
	sum1, err := runner.Index(ctx, indexer.Options{RepoRoot: repo})
	if err != nil {
		t.Fatalf("first Index() error: %v", err)
	}
	if sum1.FilesIndexed != 2 || sum1.SymbolsIndexed < 4 || sum1.EdgesResolved == 0 {
		t.Fatalf("unexpected initial summary: %+v", sum1)
	}
	initialEmbedTexts := spy.textCount
	if initialEmbedTexts == 0 {
		t.Fatal("expected initial index to invoke embedder")
	}

	// Verify stale detection reports clean right after indexing.
	stale, err := runner.CountStale(ctx, repo, nil)
	if err != nil || stale != 0 {
		t.Fatalf("expected 0 stale files after index, got stale=%d err=%v", stale, err)
	}

	// 2. Second run with no changes makes zero embedder calls.
	sum2, err := runner.Index(ctx, indexer.Options{RepoRoot: repo})
	if err != nil {
		t.Fatalf("second Index() error: %v", err)
	}
	if sum2.FilesIndexed != 0 || sum2.FilesSkipped != 2 || spy.textCount != initialEmbedTexts {
		t.Fatalf("expected all files skipped with zero new embeddings; sum=%+v spyTexts=%d/%d", sum2, spy.textCount, initialEmbedTexts)
	}

	// 3. Body-only edit (same doc comment & signature) updates file with ZERO new embedder calls!
	time.Sleep(10 * time.Millisecond)
	writeFixture(t, repo, "app/models/song.rb", `require_relative "../services/audio_analyzer"

class Song
  # Re-fetches key and tempo when a new streaming link is attached.
  def refresh_key_and_tempo(link)
    return nil unless link
    AudioAnalyzer.fetch(link.url)
  end
end
`)

	stale, err = runner.CountStale(ctx, repo, nil)
	if err != nil || stale != 1 {
		t.Fatalf("expected 1 stale file after body edit, got stale=%d err=%v", stale, err)
	}

	sum3, err := runner.Index(ctx, indexer.Options{RepoRoot: repo})
	if err != nil {
		t.Fatalf("third Index() after body edit error: %v", err)
	}
	if sum3.FilesIndexed != 1 || spy.textCount != initialEmbedTexts {
		t.Fatalf("expected body-only edit to re-index 1 file with 0 new embedder calls; sum=%+v spyTexts=%d/%d", sum3, spy.textCount, initialEmbedTexts)
	}

	// 4. Deleting a file prunes it cleanly.
	if err := os.Remove(filepath.Join(repo, "app/services/audio_analyzer.rb")); err != nil {
		t.Fatal(err)
	}
	sum4, err := runner.Index(ctx, indexer.Options{RepoRoot: repo})
	if err != nil {
		t.Fatalf("fourth Index() after delete error: %v", err)
	}
	if sum4.FilesPruned != 1 {
		t.Fatalf("expected 1 pruned file, got %+v", sum4)
	}

	// 5. Sibling worktree with brand-new SQLite index DB sharing the same cache makes ZERO embedder calls!
	stWorktree2, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer stWorktree2.Close()

	runner2 := indexer.New(reg, stWorktree2, embedder.NewCached(spy, cache))
	sumWT2, err := runner2.Index(ctx, indexer.Options{RepoRoot: repo})
	if err != nil {
		t.Fatalf("worktree2 Index() error: %v", err)
	}
	if sumWT2.FilesIndexed != 1 || spy.textCount != initialEmbedTexts {
		t.Fatalf("expected worktree2 to reuse shared embedding cache with 0 provider calls; sum=%+v spyTexts=%d/%d", sumWT2, spy.textCount, initialEmbedTexts)
	}
}
