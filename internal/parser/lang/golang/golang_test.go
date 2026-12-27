package golang_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/golang"
)

const sampleGoSource = `package songs

import (
	"context"
	"strings"
)

// AudioAnalyzer defines external BPM and musical key extraction.
type AudioAnalyzer interface {
	Analyze(ctx context.Context, url string) (KeyTempo, error)
}

// Song holds core track metadata and attached streaming links.
type Song struct {
	ID    string
	Links []StreamingLink
}

// RefreshMetadata re-fetches key and tempo after a new streaming link is attached.
func (s *Song) RefreshMetadata(ctx context.Context, analyzer AudioAnalyzer, link StreamingLink) error {
	// Always normalize before calling external APIs so duplicate URLs share cache entries.
	clean := normalizeLink(link.URL)
	_, err := analyzer.Analyze(ctx, clean)
	return err
}

func normalizeLink(raw string) string {
	return strings.TrimSpace(raw)
}
`

func TestGoPackExtractsSymbolsCommentsEdgesAndSkeleton(t *testing.T) {
	pack := golang.New()
	if pack.Language() != domain.LangGo {
		t.Fatalf("Language() = %q, want go", pack.Language())
	}

	res, err := pack.Parse("internal/songs/song.go", []byte(sampleGoSource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	// Verify all expected symbols including undocumented normalizeLink.
	wantKinds := map[string]domain.SymbolKind{
		"songs.AudioAnalyzer":        domain.SymbolInterface,
		"songs.Song":                 domain.SymbolStruct,
		"songs.Song.RefreshMetadata": domain.SymbolMethod,
		"songs.normalizeLink":        domain.SymbolFunction,
	}
	for qn, kind := range wantKinds {
		got, ok := byName[qn]
		if !ok {
			t.Fatalf("missing symbol %q (got keys: %v)", qn, keysOf(byName))
		}
		if got.Symbol.Kind != kind {
			t.Errorf("symbol %q kind = %q, want %q", qn, got.Symbol.Kind, kind)
		}
		if got.Symbol.ASTHash == "" || got.Symbol.StartLine <= 0 || got.Symbol.EndLine < got.Symbol.StartLine {
			t.Errorf("symbol %q has invalid spans/hash: %+v", qn, got.Symbol)
		}
	}

	// Single-spec type declarations should span the leading "type " keyword so
	// Tier 1 snippets render valid Go (`type Song struct { ... }`).
	songSym := byName["songs.Song"].Symbol
	songSlice := sampleGoSource[songSym.StartByte:songSym.EndByte]
	if !strings.HasPrefix(songSlice, "type Song struct") {
		t.Errorf("Song source span = %q, want prefix %q", songSlice, "type Song struct")
	}
	analyzerSym := byName["songs.AudioAnalyzer"].Symbol
	analyzerSlice := sampleGoSource[analyzerSym.StartByte:analyzerSym.EndByte]
	if !strings.HasPrefix(analyzerSlice, "type AudioAnalyzer interface") {
		t.Errorf("AudioAnalyzer source span = %q, want prefix %q", analyzerSlice, "type AudioAnalyzer interface")
	}

	refresh := byName["songs.Song.RefreshMetadata"].Symbol
	if !strings.Contains(refresh.DocComment, "re-fetches key and tempo") {
		t.Errorf("expected doc comment on RefreshMetadata, got %q", refresh.DocComment)
	}
	if !strings.Contains(refresh.RationaleComment, "normalize before calling external APIs") {
		t.Errorf("expected in-body rationale comment on RefreshMetadata, got %q", refresh.RationaleComment)
	}

	undoc := byName["songs.normalizeLink"].Symbol
	if undoc.HasDocumentation() {
		t.Errorf("expected normalizeLink to be undocumented, got doc=%q rationale=%q", undoc.DocComment, undoc.RationaleComment)
	}

	// Verify imports.
	if len(res.Imports) != 2 {
		t.Errorf("expected 2 imports, got %v", res.Imports)
	}

	// Verify edges from RefreshMetadata include call to normalizeLink and type ref AudioAnalyzer/StreamingLink.
	var hasCallNormalize, hasCallAnalyze, hasTypeAnalyzer, hasTypeStreamingLink bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN != "songs.Song.RefreshMetadata" {
			continue
		}
		if e.Kind == domain.EdgeCalls && e.ToName == "normalizeLink" {
			hasCallNormalize = true
		}
		if e.Kind == domain.EdgeCalls && strings.HasSuffix(e.ToName, "Analyze") {
			hasCallAnalyze = true
		}
		if e.Kind == domain.EdgeReferencesType && e.ToName == "AudioAnalyzer" {
			hasTypeAnalyzer = true
		}
		if e.Kind == domain.EdgeReferencesType && e.ToName == "StreamingLink" {
			hasTypeStreamingLink = true
		}
	}
	if !hasCallNormalize || !hasCallAnalyze || !hasTypeAnalyzer || !hasTypeStreamingLink {
		t.Errorf("missing expected edges on RefreshMetadata (normalize=%v analyze=%v analyzer=%v link=%v); all edges=%+v",
			hasCallNormalize, hasCallAnalyze, hasTypeAnalyzer, hasTypeStreamingLink, res.Edges)
	}

	// Verify skeleton strips function bodies while keeping signatures and docs.
	if strings.Contains(res.Skeleton, "strings.TrimSpace(raw)") {
		t.Errorf("expected skeleton to strip function body:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, "func (s *Song) RefreshMetadata") || !strings.Contains(res.Skeleton, "{ /* ... */ }") {
		t.Errorf("expected skeleton to preserve signature and placeholder:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
