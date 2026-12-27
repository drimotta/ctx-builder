package embedder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const maxEmbedInputChars = 6000

type httpConfig struct {
	modelID    string
	endpoint   string
	model      string
	dimensions int
	batchSize  int
	apiKey     string
	client     *http.Client
}

// ollamaEmbedder calls Ollama's local /api/embed endpoint.
type ollamaEmbedder struct {
	cfg httpConfig
}

func (e *ollamaEmbedder) ModelID() string { return e.cfg.modelID }
func (e *ollamaEmbedder) Dimensions() int { return e.cfg.dimensions }

func (e *ollamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return embedInBatches(ctx, texts, e.cfg.batchSize, func(ctx context.Context, batch []string) ([][]float32, error) {
		payload := map[string]any{
			"model": e.cfg.model,
			"input": clampTexts(batch),
		}
		var resp struct {
			Embeddings [][]float32 `json:"embeddings"`
		}
		if err := postJSON(ctx, e.cfg.client, e.cfg.endpoint+"/api/embed", nil, payload, &resp); err != nil {
			return nil, fmt.Errorf("ollama embed: %w", err)
		}
		if len(resp.Embeddings) != len(batch) {
			return nil, fmt.Errorf("ollama embed: got %d embeddings for %d inputs", len(resp.Embeddings), len(batch))
		}
		return resp.Embeddings, nil
	})
}

// geminiEmbedder calls Google's Gemini batchEmbedContents endpoint.
type geminiEmbedder struct {
	cfg httpConfig
}

func (e *geminiEmbedder) ModelID() string { return e.cfg.modelID }
func (e *geminiEmbedder) Dimensions() int { return e.cfg.dimensions }

func (e *geminiEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return embedInBatches(ctx, texts, e.cfg.batchSize, func(ctx context.Context, batch []string) ([][]float32, error) {
		clamped := clampTexts(batch)
		modelPath := e.cfg.model
		if !strings.HasPrefix(modelPath, "models/") {
			modelPath = "models/" + modelPath
		}

		requests := make([]map[string]any, len(clamped))
		for i, text := range clamped {
			requests[i] = map[string]any{
				"model": modelPath,
				"content": map[string]any{
					"parts": []map[string]string{{"text": text}},
				},
				"outputDimensionality": e.cfg.dimensions,
			}
		}

		headers := map[string]string{}
		if e.cfg.apiKey != "" {
			headers["x-goog-api-key"] = e.cfg.apiKey
		}

		url := fmt.Sprintf("%s/%s:batchEmbedContents", e.cfg.endpoint, modelPath)
		var resp struct {
			Embeddings []struct {
				Values []float32 `json:"values"`
			} `json:"embeddings"`
		}
		if err := postJSON(ctx, e.cfg.client, url, headers, map[string]any{"requests": requests}, &resp); err != nil {
			return nil, fmt.Errorf("gemini embed: %w", err)
		}
		if len(resp.Embeddings) != len(batch) {
			return nil, fmt.Errorf("gemini embed: got %d embeddings for %d inputs", len(resp.Embeddings), len(batch))
		}
		out := make([][]float32, len(resp.Embeddings))
		for i, item := range resp.Embeddings {
			out[i] = item.Values
		}
		return out, nil
	})
}

// openAICompatEmbedder calls OpenAI or any OpenAI-compatible /embeddings endpoint.
type openAICompatEmbedder struct {
	cfg httpConfig
}

func (e *openAICompatEmbedder) ModelID() string { return e.cfg.modelID }
func (e *openAICompatEmbedder) Dimensions() int { return e.cfg.dimensions }

func (e *openAICompatEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return embedInBatches(ctx, texts, e.cfg.batchSize, func(ctx context.Context, batch []string) ([][]float32, error) {
		headers := map[string]string{}
		if e.cfg.apiKey != "" {
			headers["Authorization"] = "Bearer " + e.cfg.apiKey
		}
		payload := map[string]any{
			"model": e.cfg.model,
			"input": clampTexts(batch),
		}
		var resp struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		if err := postJSON(ctx, e.cfg.client, e.cfg.endpoint+"/embeddings", headers, payload, &resp); err != nil {
			return nil, fmt.Errorf("openai-compat embed: %w", err)
		}
		if len(resp.Data) != len(batch) {
			return nil, fmt.Errorf("openai-compat embed: got %d embeddings for %d inputs", len(resp.Data), len(batch))
		}
		// Sort defensively by response index because OpenAI-compatible servers are not
		// guaranteed to preserve request order in JSON arrays.
		sort.Slice(resp.Data, func(i, j int) bool {
			return resp.Data[i].Index < resp.Data[j].Index
		})
		out := make([][]float32, len(resp.Data))
		for i, item := range resp.Data {
			out[i] = item.Embedding
		}
		return out, nil
	})
}

func embedInBatches(
	ctx context.Context,
	texts []string,
	batchSize int,
	fn func(context.Context, []string) ([][]float32, error),
) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = 32
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += batchSize {
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		part, err := fn(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
	}
	return out, nil
}

func clampTexts(in []string) []string {
	out := make([]string, len(in))
	for i, t := range in {
		if len(t) > maxEmbedInputChars {
			out[i] = t[:maxEmbedInputChars]
		} else {
			out[i] = t
		}
	}
	return out
}

func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, body any, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBytes))
		if len(snippet) > 400 {
			snippet = snippet[:400] + "..."
		}
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, url, snippet)
	}
	if err := json.Unmarshal(respBytes, dst); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
