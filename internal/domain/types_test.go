package domain_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

func TestLanguageValidation(t *testing.T) {
	valid := []domain.Language{
		domain.LangGo,
		domain.LangRuby,
		domain.LangRust,
		domain.LangTypeScript,
		domain.LangPython,
		domain.LangTempl,
		domain.LangRubyTemplate,
		domain.LangJinja,
		domain.LangSQL,
		domain.LangCSS,
	}
	for _, lang := range valid {
		if !lang.IsValid() {
			t.Errorf("expected language %q to be valid", lang)
		}
	}

	if domain.Language("cobol").IsValid() {
		t.Error("expected unsupported language cobol to be invalid")
	}
}

func TestSymbolKindAndEdgeKindValidation(t *testing.T) {
	for _, kind := range []domain.SymbolKind{
		domain.SymbolFunction,
		domain.SymbolMethod,
		domain.SymbolClass,
		domain.SymbolStruct,
		domain.SymbolInterface,
		domain.SymbolTrait,
		domain.SymbolImpl,
		domain.SymbolModule,
	} {
		if !kind.IsValid() {
			t.Errorf("expected symbol kind %q to be valid", kind)
		}
	}
	if domain.SymbolKind("variable").IsValid() {
		t.Error("expected unknown symbol kind to be invalid")
	}

	for _, kind := range []domain.EdgeKind{
		domain.EdgeCalls,
		domain.EdgeReferencesType,
		domain.EdgeImports,
		domain.EdgeImplements,
	} {
		if !kind.IsValid() {
			t.Errorf("expected edge kind %q to be valid", kind)
		}
	}
	if domain.EdgeKind("owns").IsValid() {
		t.Error("expected unknown edge kind to be invalid")
	}
}

func TestSymbolEmbeddingTextIncludesDocsAndRationale(t *testing.T) {
	sym := domain.Symbol{
		Kind:             domain.SymbolMethod,
		Name:             "RefreshMetadata",
		QualifiedName:    "Song.RefreshMetadata",
		Signature:        "func (s *Song) RefreshMetadata(ctx context.Context) error",
		DocComment:       "Fetches key and tempo from external audio analysis providers.",
		RationaleComment: "Triggered asynchronously when a new streaming link is attached to avoid blocking HTTP writes.",
	}

	if !sym.HasDocumentation() {
		t.Fatal("expected symbol with comments to report HasDocumentation() == true")
	}

	got := sym.EmbeddingText("internal/songs/song.go")
	for _, want := range []string{
		"internal/songs/song.go",
		"Song.RefreshMetadata",
		sym.Signature,
		sym.DocComment,
		sym.RationaleComment,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("EmbeddingText() missing %q:\n%s", want, got)
		}
	}
}

func TestSymbolEmbeddingTextFallsBackForUndocumentedSymbols(t *testing.T) {
	sym := domain.Symbol{
		Kind:          domain.SymbolFunction,
		Name:          "normalizeURL",
		QualifiedName: "links.normalizeURL",
		Signature:     "func normalizeURL(raw string) string",
	}

	if sym.HasDocumentation() {
		t.Fatal("expected undocumented symbol to report HasDocumentation() == false")
	}

	got := sym.EmbeddingText("internal/links/url.go")
	for _, want := range []string{
		"internal/links/url.go",
		"links.normalizeURL",
		"func normalizeURL(raw string) string",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("undocumented EmbeddingText() missing %q:\n%s", want, got)
		}
	}
}
