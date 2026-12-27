package embedder

import (
	"context"
	"fmt"

	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// CachedEmbedder wraps any Embedder with a content-addressed EmbeddingCache so
// unchanged symbol descriptions and sibling git worktrees reuse existing vectors
// without making redundant provider calls.
type CachedEmbedder struct {
	inner Embedder
	cache store.EmbeddingCache
}

// NewCached returns an Embedder backed by cache. If cache is nil, inner is
// returned directly.
func NewCached(inner Embedder, cache store.EmbeddingCache) Embedder {
	if cache == nil {
		return inner
	}
	return &CachedEmbedder{inner: inner, cache: cache}
}

// ModelID returns the wrapped embedder's model identifier.
func (c *CachedEmbedder) ModelID() string { return c.inner.ModelID() }

// Dimensions returns the wrapped embedder's output vector dimensionality.
func (c *CachedEmbedder) Dimensions() int { return c.inner.Dimensions() }

// Embed serves cached vectors for known inputs and deduplicates misses before
// invoking the underlying provider.
func (c *CachedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	modelID := c.inner.ModelID()
	results := make([][]float32, len(texts))

	type missEntry struct {
		hash    string
		text    string
		indices []int
	}
	missByHash := make(map[string]*missEntry)
	var misses []*missEntry

	for i, text := range texts {
		h := parser.ComputeEmbedHash(modelID, text)
		vec, ok, err := c.cache.Get(ctx, modelID, h)
		if err != nil {
			return nil, fmt.Errorf("lookup embedding cache: %w", err)
		}
		if ok && len(vec) == c.inner.Dimensions() {
			results[i] = vec
			continue
		}
		if entry, exists := missByHash[h]; exists {
			entry.indices = append(entry.indices, i)
			continue
		}
		entry := &missEntry{hash: h, text: text, indices: []int{i}}
		missByHash[h] = entry
		misses = append(misses, entry)
	}

	if len(misses) == 0 {
		return results, nil
	}

	missTexts := make([]string, len(misses))
	for i, m := range misses {
		missTexts[i] = m.text
	}

	computed, err := c.inner.Embed(ctx, missTexts)
	if err != nil {
		return nil, err
	}
	if len(computed) != len(misses) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d cache misses", len(computed), len(misses))
	}

	for i, m := range misses {
		vec := computed[i]
		if err := c.cache.Put(ctx, modelID, m.hash, vec); err != nil {
			return nil, fmt.Errorf("store embedding cache: %w", err)
		}
		for _, idx := range m.indices {
			results[idx] = vec
		}
	}
	return results, nil
}
