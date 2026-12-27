package typescript_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/typescript"
)

const sampleTSSource = `import { AudioAnalyzer } from "./audio_analyzer";

/** Represents an external streaming link attached to a song. */
export interface StreamingLink {
  url: string;
}

/** Coordinates track metadata refreshes. */
export class SongService {
  /** Re-fetches key and tempo after adding a new streaming link. */
  async refreshKeyAndTempo(link: StreamingLink): Promise<void> {
    // Trim whitespace so cache keys stay canonical.
    const clean = normalizeUrl(link.url);
    await AudioAnalyzer.fetch(clean);
  }
}

export function normalizeUrl(raw: string): string {
  return raw.trim();
}
`

func TestTypeScriptPackExtractsSymbolsCommentsEdgesAndSkeleton(t *testing.T) {
	pack := typescript.New()
	if pack.Language() != domain.LangTypeScript {
		t.Fatalf("Language() = %q, want typescript", pack.Language())
	}

	res, err := pack.Parse("src/song_service.ts", []byte(sampleTSSource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	wantKinds := map[string]domain.SymbolKind{
		"StreamingLink":                  domain.SymbolInterface,
		"SongService":                    domain.SymbolClass,
		"SongService.refreshKeyAndTempo": domain.SymbolMethod,
		"normalizeUrl":                   domain.SymbolFunction,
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

	refresh := byName["SongService.refreshKeyAndTempo"].Symbol
	if !strings.Contains(refresh.DocComment, "Re-fetches key and tempo") {
		t.Errorf("missing doc comment on refreshKeyAndTempo: %q", refresh.DocComment)
	}
	if !strings.Contains(refresh.RationaleComment, "cache keys stay canonical") {
		t.Errorf("missing rationale comment on refreshKeyAndTempo: %q", refresh.RationaleComment)
	}
	if len(res.Imports) != 1 || res.Imports[0] != "./audio_analyzer" {
		t.Errorf("unexpected imports: %v", res.Imports)
	}

	var hasCallNorm, hasTypeLink bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "SongService.refreshKeyAndTempo" {
			if e.Kind == domain.EdgeCalls && e.ToName == "normalizeUrl" {
				hasCallNorm = true
			}
			if e.Kind == domain.EdgeReferencesType && e.ToName == "StreamingLink" {
				hasTypeLink = true
			}
		}
	}
	if !hasCallNorm || !hasTypeLink {
		t.Errorf("missing expected TS edges (norm=%v link=%v); edges=%+v", hasCallNorm, hasTypeLink, res.Edges)
	}

	if strings.Contains(res.Skeleton, "return raw.trim();") {
		t.Errorf("expected skeleton to strip TS function body:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestTypeScriptPackExtractsFunctionsInsideIIFE(t *testing.T) {
	src := `/** RepertorioLinks manages song streaming links in the browser. */
(function (global, document) {
  "use strict";

  /** Adds a streaming link and triggers metadata refresh. */
  function addLink(url) {
    return submitLink(url);
  }

  function submitLink(url) {
    return fetch(url);
  }
})(window, document);
`
	pack := typescript.New()
	res, err := pack.Parse("cmd/repertorio/web/links.js", []byte(src))
	if err != nil {
		t.Fatalf("Parse(IIFE) error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}
	if _, ok := byName["addLink"]; !ok {
		t.Fatalf("expected addLink extracted from IIFE, got %v", keysOf(byName))
	}
	if _, ok := byName["submitLink"]; !ok {
		t.Fatalf("expected submitLink extracted from IIFE, got %v", keysOf(byName))
	}
	if !strings.Contains(byName["addLink"].Symbol.DocComment, "triggers metadata refresh") {
		t.Errorf("expected JSDoc on IIFE function addLink, got %q", byName["addLink"].Symbol.DocComment)
	}
}

func TestTypeScriptPackExtractsGlobalIIFEExportsAndStripsCallbackSkeletons(t *testing.T) {
	src := `/** Song details page controller. */
(function (global, document) {
  "use strict";

  function saveDetails() {
    return fetch("/api/songs/1");
  }

  function addLink(link) {
    return link;
  }

  document.getElementById("btn").addEventListener("click", function () {
    const internalCallbackLine = "should-be-stripped-from-skeleton";
    saveDetails(internalCallbackLine);
  });

  global.RepertorioDetails = {
    /** Saves pending edits before leaving the page. */
    savePending: function () {
      // Saving an unloaded form would overwrite the song with blanks.
      return saveDetails();
    }
  };

  global.RepertorioLinks = { add: addLink };

  window.RepertorioExtra.helper = () => {
    return addLink("x");
  };
})(window, document);
`
	pack := typescript.New()
	res, err := pack.Parse("cmd/repertorio/web/details.js", []byte(src))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	savePending, ok := byName["RepertorioDetails.savePending"]
	if !ok {
		t.Fatalf("expected RepertorioDetails.savePending symbol, got %v", keysOf(byName))
	}
	if savePending.Symbol.Kind != domain.SymbolMethod {
		t.Errorf("RepertorioDetails.savePending kind = %q, want method", savePending.Symbol.Kind)
	}
	if !strings.Contains(savePending.Symbol.DocComment, "Saves pending edits") {
		t.Errorf("expected JSDoc on savePending, got %q", savePending.Symbol.DocComment)
	}
	if !strings.Contains(savePending.Symbol.RationaleComment, "unloaded form") {
		t.Errorf("expected rationale comment on savePending, got %q", savePending.Symbol.RationaleComment)
	}

	if _, ok := byName["RepertorioDetails"]; !ok {
		t.Errorf("expected RepertorioDetails module symbol, got %v", keysOf(byName))
	}
	if _, ok := byName["RepertorioLinks"]; !ok {
		t.Errorf("expected RepertorioLinks module symbol, got %v", keysOf(byName))
	}
	if _, ok := byName["RepertorioExtra.helper"]; !ok {
		t.Errorf("expected RepertorioExtra.helper symbol, got %v", keysOf(byName))
	}

	var hasSaveCall bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "RepertorioDetails.savePending" && e.Kind == domain.EdgeCalls && e.ToName == "saveDetails" {
			hasSaveCall = true
		}
	}
	if !hasSaveCall {
		t.Errorf("expected call edge RepertorioDetails.savePending -> saveDetails; edges=%+v", res.Edges)
	}

	if strings.Contains(res.Skeleton, "should-be-stripped-from-skeleton") {
		t.Errorf("expected anonymous addEventListener callback body stripped from skeleton:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, "function saveDetails()") || !strings.Contains(res.Skeleton, "addEventListener") {
		t.Errorf("expected skeleton to retain outer signatures and wiring:\n%s", res.Skeleton)
	}
}
