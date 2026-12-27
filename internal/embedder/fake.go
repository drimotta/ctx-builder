package embedder

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

// HashEmbedder is a deterministic, offline feature-hashing Embedder used in unit
// and integration tests. Because overlapping tokens hash into identical buckets,
// cosine similarity meaningfully reflects lexical/topic overlap without network I/O.
type HashEmbedder struct {
	modelID string
	dims    int
}

// NewHashEmbedder creates a deterministic HashEmbedder with the given modelID and dimensionality.
func NewHashEmbedder(modelID string, dims int) *HashEmbedder {
	if dims <= 0 {
		dims = 32
	}
	return &HashEmbedder{modelID: modelID, dims: dims}
}

// ModelID returns the configured test model identifier.
func (h *HashEmbedder) ModelID() string { return h.modelID }

// Dimensions returns the configured vector dimensionality.
func (h *HashEmbedder) Dimensions() int { return h.dims }

// Embed produces L2-normalized feature-hashed vectors for texts.
func (h *HashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = h.embedOne(text)
	}
	return out, nil
}

func (h *HashEmbedder) embedOne(text string) []float32 {
	vec := make([]float32, h.dims)
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(tokens) == 0 {
		vec[0] = 1
		return vec
	}
	for _, tok := range tokens {
		hasher := fnv.New32a()
		_, _ = hasher.Write([]byte(tok))
		sum := hasher.Sum32()
		bucket := int(sum % uint32(h.dims))
		sign := float32(1)
		if (sum>>31)&1 == 1 {
			sign = -1
		}
		vec[bucket] += sign
	}
	var normSq float64
	for _, v := range vec {
		normSq += float64(v * v)
	}
	if normSq == 0 {
		vec[0] = 1
		return vec
	}
	invNorm := float32(1.0 / math.Sqrt(normSq))
	for i := range vec {
		vec[i] *= invNorm
	}
	return vec
}
