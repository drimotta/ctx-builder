package templ_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/templ"
)

const sampleTemplSource = `// SPDX-License-Identifier: AGPL-3.0-or-later

package view

import (
	"software.drimotta.dev/repertorio/internal/i18n"
	"software.drimotta.dev/repertorio/internal/link"
)

// DetailsPage renders the song details editor including key, BPM, and streaming links.
templ DetailsPage(locale, songID string, initial link.Link) {
	// Keep songID on the form dataset so web/links.js can POST without template globals.
	@AppShell(locale, i18n.T(locale, "details.title")) {
		<main class="page details-page">
			@detailsLinksRow(locale)
		</main>
		@linkModal(locale)
	}
}

// detailsLinksRow renders the links & files pane on the song details page.
templ detailsLinksRow(locale string) {
	<section id="links-pane">
		<ul id="links-list"></ul>
	</section>
}

func helperClass(active bool) string {
	if active {
		return "active"
	}
	return ""
}
`

func TestTemplPackExtractsComponentsCommentsEdgesAndSkeleton(t *testing.T) {
	pack := templ.New()
	if pack.Language() != domain.LangTempl {
		t.Fatalf("Language() = %q, want templ", pack.Language())
	}

	res, err := pack.Parse("internal/view/details.templ", []byte(sampleTemplSource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	wantKinds := map[string]domain.SymbolKind{
		"view.DetailsPage":     domain.SymbolFunction,
		"view.detailsLinksRow": domain.SymbolFunction,
		"view.helperClass":     domain.SymbolFunction,
	}
	for qn, kind := range wantKinds {
		got, ok := byName[qn]
		if !ok {
			t.Fatalf("missing symbol %q (got: %v)", qn, keysOf(byName))
		}
		if got.Symbol.Kind != kind {
			t.Errorf("symbol %q kind = %q, want %q", qn, got.Symbol.Kind, kind)
		}
		if got.Symbol.StartLine <= 0 || got.Symbol.EndLine < got.Symbol.StartLine {
			t.Errorf("invalid line span for %q: %+v", qn, got.Symbol)
		}
	}

	details := byName["view.DetailsPage"].Symbol
	if !strings.Contains(details.DocComment, "renders the song details editor") {
		t.Errorf("missing doc comment on DetailsPage: %q", details.DocComment)
	}
	if !strings.Contains(details.RationaleComment, "Keep songID on the form dataset") {
		t.Errorf("missing rationale comment on DetailsPage: %q", details.RationaleComment)
	}
	if len(res.Imports) != 2 {
		t.Errorf("expected 2 imports, got %v", res.Imports)
	}

	var hasAppShell, hasLinksRow, hasLinkModal, hasI18n, hasLinkType bool
	for _, e := range res.Edges {
		if res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName != "view.DetailsPage" {
			continue
		}
		switch {
		case e.Kind == domain.EdgeCalls && e.ToName == "AppShell":
			hasAppShell = true
		case e.Kind == domain.EdgeCalls && e.ToName == "detailsLinksRow":
			hasLinksRow = true
		case e.Kind == domain.EdgeCalls && e.ToName == "linkModal":
			hasLinkModal = true
		case e.Kind == domain.EdgeCalls && e.ToName == "i18n.T":
			hasI18n = true
		case e.Kind == domain.EdgeReferencesType && e.ToName == "link.Link":
			hasLinkType = true
		}
	}
	if !hasAppShell || !hasLinksRow || !hasLinkModal || !hasI18n || !hasLinkType {
		t.Errorf("missing expected templ edges (shell=%v links=%v modal=%v i18n=%v type=%v); edges=%+v",
			hasAppShell, hasLinksRow, hasLinkModal, hasI18n, hasLinkType, res.Edges)
	}

	if strings.Contains(res.Skeleton, `<ul id="links-list">`) {
		t.Errorf("expected skeleton to strip templ body:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, "templ DetailsPage(") || !strings.Contains(res.Skeleton, "{ /* ... */ }") {
		t.Errorf("expected skeleton to keep templ signature and placeholder:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
