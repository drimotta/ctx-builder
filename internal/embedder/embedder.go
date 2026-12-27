// Package embedder defines the Embedder interface, YAML-driven HTTP adapters
// (Ollama, Gemini, OpenAI-compatible), content-addressed caching, and an offline
// deterministic hash embedder for tests.
package embedder

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"softwares.drimotta.dev/ctx-builder/internal/config"
)

// Embedder converts batches of text into fixed-dimension dense float32 vectors.
type Embedder interface {
	ModelID() string
	Dimensions() int
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// NewFromSpec constructs the appropriate built-in Embedder adapter from a
// validated ProviderSpec loaded from embedding-providers.yml.
func NewFromSpec(spec config.ProviderSpec, lookupEnv config.EnvLookup, client *http.Client) (Embedder, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	batchSize := spec.BatchSize
	if batchSize <= 0 {
		batchSize = 32
	}

	var apiKey string
	if strings.TrimSpace(spec.APIKeyEnv) != "" {
		val, ok := lookupEnv(spec.APIKeyEnv)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("embedding provider %q (%s) requires environment variable %s to be set", spec.Model, spec.Type, spec.APIKeyEnv)
		}
		apiKey = strings.TrimSpace(val)
	}

	base := httpConfig{
		modelID:    fmt.Sprintf("%s:%s:%d", spec.Type, spec.Model, spec.Dimensions),
		endpoint:   strings.TrimRight(spec.Endpoint, "/"),
		model:      spec.Model,
		dimensions: spec.Dimensions,
		batchSize:  batchSize,
		apiKey:     apiKey,
		client:     client,
	}

	switch spec.Type {
	case "ollama":
		return &ollamaEmbedder{cfg: base}, nil
	case "gemini":
		return &geminiEmbedder{cfg: base}, nil
	case "openai-compat":
		return &openAICompatEmbedder{cfg: base}, nil
	default:
		return nil, fmt.Errorf("unsupported embedding provider type %q", spec.Type)
	}
}
