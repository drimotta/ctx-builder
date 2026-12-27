package ruby_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/ruby"
)

const sampleRubySource = `require "uri"
require_relative "audio_analyzer"

module Repertorio
  # Song persists track metadata and coordinates audio analysis refreshes.
  class Song < ApplicationRecord
    # Re-fetches key and tempo when a new streaming link is attached.
    def refresh_key_and_tempo(link)
      # Delegate to background job helper to keep link creation latency low.
      clean_url = normalize_url(link.url)
      AudioAnalyzer.fetch_metadata(self, clean_url)
    end

    # Finds an existing song matching the streaming link.
    def self.find_by_link(url)
      StreamingLink.find_by(url: url)
    end

    def normalize_url(raw)
      raw.strip
    end
  end
end
`

func TestRubyPackExtractsSymbolsCommentsEdgesAndSkeleton(t *testing.T) {
	pack := ruby.New()
	if pack.Language() != domain.LangRuby {
		t.Fatalf("Language() = %q, want ruby", pack.Language())
	}

	res, err := pack.Parse("app/models/song.rb", []byte(sampleRubySource))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	wantKinds := map[string]domain.SymbolKind{
		"Repertorio":                             domain.SymbolModule,
		"Repertorio::Song":                       domain.SymbolClass,
		"Repertorio::Song#refresh_key_and_tempo": domain.SymbolMethod,
		"Repertorio::Song.find_by_link":          domain.SymbolMethod,
		"Repertorio::Song#normalize_url":         domain.SymbolMethod,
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

	refresh := byName["Repertorio::Song#refresh_key_and_tempo"].Symbol
	if !strings.Contains(refresh.DocComment, "Re-fetches key and tempo") {
		t.Errorf("missing doc comment on refresh_key_and_tempo: %q", refresh.DocComment)
	}
	if !strings.Contains(refresh.RationaleComment, "background job helper") {
		t.Errorf("missing rationale comment on refresh_key_and_tempo: %q", refresh.RationaleComment)
	}

	if byName["Repertorio::Song#normalize_url"].Symbol.HasDocumentation() {
		t.Error("expected normalize_url to be undocumented")
	}

	if len(res.Imports) != 2 {
		t.Errorf("expected 2 imports (require/require_relative), got %v", res.Imports)
	}

	var hasSuperclass, hasCallNormalize, hasCallFetch, hasConstAnalyzer bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "Repertorio::Song" && e.Kind == domain.EdgeReferencesType && e.ToName == "ApplicationRecord" {
			hasSuperclass = true
		}
		if fromQN == "Repertorio::Song#refresh_key_and_tempo" {
			if e.Kind == domain.EdgeCalls && e.ToName == "normalize_url" {
				hasCallNormalize = true
			}
			if e.Kind == domain.EdgeCalls && strings.HasSuffix(e.ToName, "fetch_metadata") {
				hasCallFetch = true
			}
			if e.Kind == domain.EdgeReferencesType && e.ToName == "AudioAnalyzer" {
				hasConstAnalyzer = true
			}
		}
	}
	if !hasSuperclass || !hasCallNormalize || !hasCallFetch || !hasConstAnalyzer {
		t.Errorf("missing expected edges (super=%v norm=%v fetch=%v analyzer=%v); edges=%+v",
			hasSuperclass, hasCallNormalize, hasCallFetch, hasConstAnalyzer, res.Edges)
	}

	if strings.Contains(res.Skeleton, "raw.strip") {
		t.Errorf("expected skeleton to strip method body:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, "def refresh_key_and_tempo(link)") || !strings.Contains(res.Skeleton, "# ...") {
		t.Errorf("expected skeleton to keep method def and placeholder:\n%s", res.Skeleton)
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
