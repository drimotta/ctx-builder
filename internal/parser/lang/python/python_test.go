package python_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/python"
)

const samplePythonSource = `from audio import AudioAnalyzer

class Song:
    """Represents a track with audio analysis metadata."""

    def refresh_key_and_tempo(self, link: StreamingLink) -> None:
        """Re-fetches key and tempo after adding a new streaming link."""
        # Normalize link before calling the external analyzer.
        clean = normalize_url(link.url)
        AudioAnalyzer.fetch(clean)

def normalize_url(raw: str) -> str:
    return raw.strip()
`

func TestPythonPackExtractsSymbolsDocstringsEdgesAndSkeleton(t *testing.T) {
	pack := python.New()
	if pack.Language() != domain.LangPython {
		t.Fatalf("Language() = %q, want python", pack.Language())
	}

	res, err := pack.Parse("app/song.py", []byte(samplePythonSource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	wantKinds := map[string]domain.SymbolKind{
		"Song":                       domain.SymbolClass,
		"Song.refresh_key_and_tempo": domain.SymbolMethod,
		"normalize_url":              domain.SymbolFunction,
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

	refresh := byName["Song.refresh_key_and_tempo"].Symbol
	if !strings.Contains(refresh.DocComment, "Re-fetches key and tempo") {
		t.Errorf("missing Python docstring on refresh_key_and_tempo: %q", refresh.DocComment)
	}
	if !strings.Contains(refresh.RationaleComment, "Normalize link before calling") {
		t.Errorf("missing rationale comment on refresh_key_and_tempo: %q", refresh.RationaleComment)
	}
	if len(res.Imports) != 1 || res.Imports[0] != "audio" {
		t.Errorf("unexpected python imports: %v", res.Imports)
	}

	var hasCallNorm, hasTypeLink bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "Song.refresh_key_and_tempo" {
			if e.Kind == domain.EdgeCalls && e.ToName == "normalize_url" {
				hasCallNorm = true
			}
			if e.Kind == domain.EdgeReferencesType && e.ToName == "StreamingLink" {
				hasTypeLink = true
			}
		}
	}
	if !hasCallNorm || !hasTypeLink {
		t.Errorf("missing expected python edges (norm=%v link=%v); edges=%+v", hasCallNorm, hasTypeLink, res.Edges)
	}

	if strings.Contains(res.Skeleton, "return raw.strip()") {
		t.Errorf("expected skeleton to strip python body:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
