package app_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/cli"
	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEndIndexStatusQueryAndExplainAcrossLanguages(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "polyglot-repo")

	writeFile(t, repoDir, "app/models/song.rb", `require_relative "../services/audio_analyzer"

class Song
  # Re-fetches musical key and tempo for an existing song when a new streaming link is attached.
  def refresh_key_and_tempo(link)
    AudioAnalyzer.fetch_bpm(link.url)
  end
end
`)
	writeFile(t, repoDir, "app/services/audio_analyzer.rb", `class AudioAnalyzer
  def self.fetch_bpm(url)
    url.strip
  end
end
`)
	writeFile(t, repoDir, "cli/billing.go", `package billing

// ChargeInvoice bills a customer for a recurring monthly plan.
func ChargeInvoice(id string) error {
	return nil
}
`)
	writeFile(t, repoDir, "worker/tempo.rs", `/// Computes tempo histogram from audio samples.
pub fn estimate_bpm(samples: &[f32]) -> u16 {
    samples.len() as u16
}
`)

	svc := app.NewService(app.WithEmbedderFactory(func(spec config.ProviderSpec) (embedder.Embedder, error) {
		return embedder.NewHashEmbedder("test:"+spec.Model, 32), nil
	}))

	runCLI := func(stdin string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCmd(cli.Dependencies{
			Stdin:          strings.NewReader(stdin),
			Stdout:         &stdout,
			Stderr:         &stderr,
			Indexer:        svc,
			Querier:        svc,
			Explainer:      svc,
			StatusProvider: svc,
		})
		base := []string{"--config-dir", cfgDir, "--data-dir", dataDir, "--repo", repoDir}
		cmd.SetArgs(append(base, args...))
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. Index repository.
	idxOut, err := runCLI("", "index")
	if err != nil {
		t.Fatalf("index failed: %v", err)
	}
	if !strings.Contains(idxOut, "files_indexed=4") {
		t.Fatalf("expected 4 indexed files in output, got:\n%s", idxOut)
	}

	// Verify target repository remains completely untouched (no .ctx-builder folder inside repoDir).
	if _, err := os.Stat(filepath.Join(repoDir, ".ctx-builder")); !os.IsNotExist(err) {
		t.Fatal("target repository must not contain .ctx-builder directory")
	}

	// 2. Status reports indexed file & symbol stats.
	statusOut, err := runCLI("", "status")
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(statusOut, "files=4") || !strings.Contains(statusOut, "stale=0") {
		t.Fatalf("expected status stats with files=4 stale=0, got:\n%s", statusOut)
	}

	// 3. Query via stdin in JSON format.
	prompt := "build a feature of re-fetching key/tempo for an existing song after adding a new streaming link"
	jsonOut, err := runCLI(prompt, "query", "--budget", "4000", "--format", "json")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	var bundle domain.ContextBundle
	if err := json.Unmarshal([]byte(jsonOut), &bundle); err != nil {
		t.Fatalf("unmarshal query json: %v\n%s", err, jsonOut)
	}
	if bundle.Query != prompt {
		t.Fatalf("raw query modified: got %q want %q", bundle.Query, prompt)
	}
	if bundle.TokenCount > 4000 || len(bundle.Symbols) == 0 {
		t.Fatalf("unexpected bundle tokens=%d symbols=%d", bundle.TokenCount, len(bundle.Symbols))
	}
	if bundle.Symbols[0].Symbol.QualifiedName != "Song#refresh_key_and_tempo" {
		t.Fatalf("expected top symbol Song#refresh_key_and_tempo, got %q", bundle.Symbols[0].Symbol.QualifiedName)
	}

	// 4. Explain prints transparent retrieval & graph report.
	explainOut, err := runCLI(prompt, "explain")
	if err != nil {
		t.Fatalf("explain failed: %v", err)
	}
	if !strings.Contains(explainOut, "Song#refresh_key_and_tempo") || !strings.Contains(explainOut, "AudioAnalyzer.fetch_bpm") {
		t.Fatalf("explain output missing expected symbols:\n%s", explainOut)
	}
}
