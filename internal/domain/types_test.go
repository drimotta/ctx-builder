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
		domain.LangVue,
		domain.LangC,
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

func TestIsTestFilePathAndIsTestSymbol(t *testing.T) {
	testPaths := []string{
		"internal/foo/bar_test.go",
		"nfse/tests/connector.rs",
		"nfse-ffi/tests/capi.rs",
		"cascalho-server/spec/requests/payments_spec.rb",
		"cascalho-web/e2e/login.spec.js",
		"e2e/checkout.js",
		"nfse-testkit/src/lib.rs",
		"sub/foo_testkit/helper.rs",
		"cascalho-server/test/lib/nfse_test.rb",
	}
	for _, p := range testPaths {
		if !domain.IsTestFilePath(p) {
			t.Errorf("expected IsTestFilePath(%q) = true", p)
		}
	}

	prodPaths := []string{
		"nfse/src/dps.rs",
		"cascalho-server/app/operations/invoices/create.rb",
		"libinvoice/render.go",
		"src/lib/issuing.js",
	}
	for _, p := range prodPaths {
		if domain.IsTestFilePath(p) {
			t.Errorf("expected IsTestFilePath(%q) = false", p)
		}
	}

	if !domain.IsTestSymbol("nfse/src/dps.rs", "tests::explicit_numbers_must_fit_the_schema") {
		t.Error("expected Rust inline tests:: symbol to be classified as test symbol")
	}
	if !domain.IsTestSymbol("nfse/src/connector.rs", "connector::tests::gzip_round_trip") {
		t.Error("expected nested Rust ::tests:: symbol to be classified as test symbol")
	}
	if domain.IsTestSymbol("nfse/src/dps.rs", "build_dps") {
		t.Error("expected production Rust symbol build_dps to not be classified as test symbol")
	}
}
