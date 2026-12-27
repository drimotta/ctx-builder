package rust_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/rust"
)

const sampleRustSource = `use crate::audio::AudioAnalyzer;

/// Trait implemented by external audio metadata fetchers.
pub trait TempoFetcher {
    fn fetch_tempo(&self, url: &str) -> u16;
}

/// Song persists track metadata and streaming links.
pub struct Song {
    pub id: String,
    pub link: StreamingLink,
}

impl TempoFetcher for Song {
    /// Re-fetches musical key and tempo when a new streaming link is attached.
    fn fetch_tempo(&self, url: &str) -> u16 {
        // Normalize URL before delegating to the analyzer client.
        let clean = normalize_url(url);
        AudioAnalyzer::analyze(&clean)
    }
}

fn normalize_url(raw: &str) -> String {
    raw.trim().to_string()
}
`

func TestRustPackExtractsSymbolsCommentsEdgesAndSkeleton(t *testing.T) {
	pack := rust.New()
	if pack.Language() != domain.LangRust {
		t.Fatalf("Language() = %q, want rust", pack.Language())
	}

	res, err := pack.Parse("src/song.rs", []byte(sampleRustSource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	wantKinds := map[string]domain.SymbolKind{
		"TempoFetcher":       domain.SymbolTrait,
		"Song":               domain.SymbolStruct,
		"Song::fetch_tempo":  domain.SymbolMethod,
		"normalize_url":      domain.SymbolFunction,
	}
	for qn, kind := range wantKinds {
		got, ok := byName[qn]
		if !ok {
			t.Fatalf("missing symbol %q (got: %v)", qn, keysOf(byName))
		}
		if got.Symbol.Kind != kind {
			t.Errorf("symbol %q kind = %q, want %q", qn, got.Symbol.Kind, kind)
		}
	}

	fetch := byName["Song::fetch_tempo"].Symbol
	if !strings.Contains(fetch.DocComment, "Re-fetches musical key and tempo") {
		t.Errorf("missing doc comment on fetch_tempo: %q", fetch.DocComment)
	}
	if !strings.Contains(fetch.RationaleComment, "Normalize URL before delegating") {
		t.Errorf("missing rationale comment on fetch_tempo: %q", fetch.RationaleComment)
	}
	if len(res.Imports) != 1 {
		t.Errorf("expected 1 use import, got %v", res.Imports)
	}

	var hasCallNormalize, hasCallAnalyze, hasImplements bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "Song::fetch_tempo" && e.Kind == domain.EdgeCalls && e.ToName == "normalize_url" {
			hasCallNormalize = true
		}
		if fromQN == "Song::fetch_tempo" && e.Kind == domain.EdgeCalls && strings.Contains(e.ToName, "analyze") {
			hasCallAnalyze = true
		}
		if e.Kind == domain.EdgeImplements && e.ToName == "TempoFetcher" {
			hasImplements = true
		}
	}
	if !hasCallNormalize || !hasCallAnalyze || !hasImplements {
		t.Errorf("missing expected rust edges (norm=%v analyze=%v impl=%v); edges=%+v",
			hasCallNormalize, hasCallAnalyze, hasImplements, res.Edges)
	}

	if strings.Contains(res.Skeleton, "raw.trim().to_string()") {
		t.Errorf("expected skeleton to strip rust fn body:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, "{ /* ... */ }") {
		t.Errorf("expected skeleton placeholder:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
