package embedder_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(t *testing.T, status int, payload any) *http.Response {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal mock response: %v", err)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func envMap(m map[string]string) config.EnvLookup {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestOllamaEmbedderBatchesAndParsesResponse(t *testing.T) {
	var calls int
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != "/api/embed" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			embs := make([][]float32, len(req.Input))
			for i := range req.Input {
				embs[i] = []float32{float32(calls), float32(i + 1), 0, 0}
			}
			return jsonResponse(t, http.StatusOK, map[string]any{"embeddings": embs}), nil
		}),
	}

	emb, err := embedder.NewFromSpec(config.ProviderSpec{
		Type:       "ollama",
		Endpoint:   "http://ollama.local",
		Model:      "nomic-embed-text",
		Dimensions: 4,
		BatchSize:  2,
		LocalOnly:  true,
	}, envMap(nil), client)
	if err != nil {
		t.Fatalf("NewFromSpec(ollama) error: %v", err)
	}

	vecs, err := emb.Embed(context.Background(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Embed() error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 batched HTTP calls for 3 inputs (batch_size=2), got %d", calls)
	}
	if len(vecs) != 3 || len(vecs[2]) != 4 {
		t.Fatalf("unexpected vectors: %+v", vecs)
	}
}

func TestGeminiEmbedderSendsAPIKeyAndParsesBatchResponse(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/models/text-embedding-004:batchEmbedContents") {
				t.Errorf("unexpected gemini path: %q", r.URL.Path)
			}
			if got := r.Header.Get("x-goog-api-key"); got != "secret-key" {
				t.Errorf("x-goog-api-key = %q, want secret-key", got)
			}
			var req struct {
				Requests []struct {
					Model string `json:"model"`
				} `json:"requests"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode gemini request: %v", err)
			}
			out := make([]map[string]any, len(req.Requests))
			for i := range req.Requests {
				out[i] = map[string]any{"values": []float32{0.5, 0.5, 0, 0}}
			}
			return jsonResponse(t, http.StatusOK, map[string]any{"embeddings": out}), nil
		}),
	}

	emb, err := embedder.NewFromSpec(config.ProviderSpec{
		Type:       "gemini",
		Endpoint:   "https://generativelanguage.googleapis.com/v1beta",
		Model:      "text-embedding-004",
		Dimensions: 4,
		BatchSize:  10,
		APIKeyEnv:  "GEMINI_API_KEY",
		LocalOnly:  false,
	}, envMap(map[string]string{"GEMINI_API_KEY": "secret-key"}), client)
	if err != nil {
		t.Fatalf("NewFromSpec(gemini) error: %v", err)
	}

	vecs, err := emb.Embed(context.Background(), []string{"re-fetch key and tempo"})
	if err != nil {
		t.Fatalf("Embed() error: %v", err)
	}
	if len(vecs) != 1 || vecs[0][0] != 0.5 {
		t.Fatalf("unexpected gemini vectors: %+v", vecs)
	}
}

func TestOpenAICompatEmbedderOrdersByIndexAndRequiresAPIKeyEnv(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/embeddings" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				t.Errorf("unexpected Authorization header: %q", r.Header.Get("Authorization"))
			}
			// Return out of order to verify index sorting.
			return jsonResponse(t, http.StatusOK, map[string]any{
				"data": []map[string]any{
					{"index": 1, "embedding": []float32{0, 1, 0, 0}},
					{"index": 0, "embedding": []float32{1, 0, 0, 0}},
				},
			}), nil
		}),
	}

	_, err := embedder.NewFromSpec(config.ProviderSpec{
		Type:       "openai-compat",
		Endpoint:   "https://api.openai.com/v1",
		Model:      "text-embedding-3-small",
		Dimensions: 4,
		APIKeyEnv:  "OPENAI_API_KEY",
	}, envMap(nil), client)
	if err == nil {
		t.Fatal("expected error when OPENAI_API_KEY env var is missing")
	}

	emb, err := embedder.NewFromSpec(config.ProviderSpec{
		Type:       "openai-compat",
		Endpoint:   "https://api.openai.com/v1",
		Model:      "text-embedding-3-small",
		Dimensions: 4,
		APIKeyEnv:  "OPENAI_API_KEY",
	}, envMap(map[string]string{"OPENAI_API_KEY": "tok-123"}), client)
	if err != nil {
		t.Fatalf("NewFromSpec(openai-compat) error: %v", err)
	}

	vecs, err := emb.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("Embed() error: %v", err)
	}
	if len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Fatalf("expected index-sorted vectors, got %+v", vecs)
	}
}

type countingEmbedder struct {
	inner embedder.Embedder
	calls int
	items int
}

func (c *countingEmbedder) ModelID() string { return c.inner.ModelID() }
func (c *countingEmbedder) Dimensions() int { return c.inner.Dimensions() }
func (c *countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.calls++
	c.items += len(texts)
	return c.inner.Embed(ctx, texts)
}

func TestCachedEmbedderServesHitsWithoutCallingInnerProvider(t *testing.T) {
	ctx := context.Background()
	cache, err := store.OpenEmbeddingCache(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	counter := &countingEmbedder{inner: embedder.NewHashEmbedder("fake:v1", 8)}
	cached := embedder.NewCached(counter, cache)

	// First call: 2 unique texts (one duplicated in batch).
	v1, err := cached.Embed(ctx, []string{"song tempo", "song tempo", "streaming link"})
	if err != nil {
		t.Fatalf("first Embed() error: %v", err)
	}
	if len(v1) != 3 || counter.calls != 1 || counter.items != 2 {
		t.Fatalf("expected 1 call for 2 unique misses, got calls=%d items=%d len=%d", counter.calls, counter.items, len(v1))
	}

	// Second call with exact same inputs: 0 provider calls!
	v2, err := cached.Embed(ctx, []string{"streaming link", "song tempo"})
	if err != nil {
		t.Fatalf("second Embed() error: %v", err)
	}
	if counter.calls != 1 || counter.items != 2 {
		t.Fatalf("expected cache hit with zero additional calls, got calls=%d items=%d", counter.calls, counter.items)
	}
	if len(v2) != 2 || v2[0][0] != v1[2][0] {
		t.Fatalf("cached vector mismatch: got %+v vs %+v", v2[0], v1[2])
	}
}

func TestFailOnMissEmbedderServesCachedVectorsAndErrorsOnMiss(t *testing.T) {
	ctx := context.Background()
	cache, err := store.OpenEmbeddingCache(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	// Seed the cache with a real (hash) embedder.
	recorder := embedder.NewCached(embedder.NewHashEmbedder("ollama:nomic-embed-text:8", 8), cache)
	want, err := recorder.Embed(ctx, []string{"known symbol", "known query"})
	if err != nil {
		t.Fatalf("record Embed() error: %v", err)
	}

	// Replay with FailOnMissEmbedder: hits succeed offline, misses fail loudly.
	replayer := embedder.NewCached(embedder.NewFailOnMiss("ollama:nomic-embed-text:8", 8), cache)
	got, err := replayer.Embed(ctx, []string{"known query", "known symbol"})
	if err != nil {
		t.Fatalf("expected cache hit during replay, got error: %v", err)
	}
	if len(got) != 2 || got[0][0] != want[1][0] || got[1][0] != want[0][0] {
		t.Fatalf("replayed vectors mismatch: got %+v want reversed %+v", got, want)
	}

	if _, err := replayer.Embed(ctx, []string{"known symbol", "uncached drift text"}); err == nil {
		t.Fatal("expected FailOnMissEmbedder to error on uncached text")
	} else if !strings.Contains(err.Error(), "cache miss") {
		t.Fatalf("expected descriptive cache miss error, got: %v", err)
	}
}
