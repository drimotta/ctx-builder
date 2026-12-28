package embedder

import (
	"context"
	"fmt"
	"strings"
)

// FailOnMissEmbedder is an offline replay Embedder intended to sit behind
// CachedEmbedder. Any text absent from the frozen SQLiteEmbeddingCache reaches
// Embed and fails immediately rather than silently contacting a live provider.
//
// Failing closed on cache misses guarantees that evaluation replays use exact
// recorded vectors and surfaces EmbeddingText or query drift immediately.
type FailOnMissEmbedder struct {
	modelID string
	dims    int
}

// NewFailOnMiss constructs a FailOnMissEmbedder matching the recorded modelID
// and vector dimensionality of a frozen embedding cache snapshot.
func NewFailOnMiss(modelID string, dims int) *FailOnMissEmbedder {
	return &FailOnMissEmbedder{
		modelID: modelID,
		dims:    dims,
	}
}

// ModelID returns the recorded model identifier expected in the embedding cache.
func (f *FailOnMissEmbedder) ModelID() string { return f.modelID }

// Dimensions returns the recorded vector dimensionality expected in the embedding cache.
func (f *FailOnMissEmbedder) Dimensions() int { return f.dims }

// Embed always returns a descriptive cache-miss error identifying how many
// uncached texts were encountered and a short preview of the first missing input.
func (f *FailOnMissEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	preview := strings.ReplaceAll(strings.TrimSpace(texts[0]), "\n", " ")
	if len(preview) > 96 {
		preview = preview[:96] + "..."
	}
	return nil, fmt.Errorf(
		"embedding cache miss during offline replay (%d uncached text(s) for model %q; first=%q) — re-record snapshot if EmbeddingText or queries changed",
		len(texts), f.modelID, preview,
	)
}
