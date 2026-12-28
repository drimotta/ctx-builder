package eval

import (
	"context"
	"os"
	"path/filepath"

	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

type staticEdgeSpec struct {
	fromQN string
	kind   domain.EdgeKind
	toQN   string
}

type staticLangFixture struct {
	lang          domain.Language
	files         map[string]string
	expectedEdges []staticEdgeSpec
	forbidden     []staticEdgeSpec
}

// RunStaticParserEval evaluates AST extraction, undocumented-symbol coverage,
// cross-file edge resolution precision/recall, collision resistance, and
// skeleton compression across all built-in language packs.
func RunStaticParserEval(ctx context.Context) (StaticParserReport, error) {
	fixtures := defaultStaticFixtures()
	reg := app.NewDefaultRegistry()

	var (
		langStats       []LanguageEvalStats
		totalExpected   int
		totalMatched    int
		totalFalse      int
		totalForbidden  int
		totalUndoc      int
		totalValidUndoc int
		compSum         float64
		compCount       int
	)

	for _, fx := range fixtures {
		tmpDir, err := os.MkdirTemp("", "ctx-eval-static-*")
		if err != nil {
			return StaticParserReport{}, err
		}
		rawTokens := 0
		for rel, content := range fx.files {
			full := filepath.Join(tmpDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				_ = os.RemoveAll(tmpDir)
				return StaticParserReport{}, err
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				_ = os.RemoveAll(tmpDir)
				return StaticParserReport{}, err
			}
			rawTokens += parser.EstimateTokens(content)
		}

		st, err := store.OpenSQLite(":memory:", 16)
		if err != nil {
			_ = os.RemoveAll(tmpDir)
			return StaticParserReport{}, err
		}
		_, idxErr := indexer.New(reg, st, embedder.NewHashEmbedder("static:16", 16)).Index(ctx, indexer.Options{
			RepoRoot: tmpDir,
			Full:     true,
		})
		if idxErr != nil {
			_ = st.Close()
			_ = os.RemoveAll(tmpDir)
			return StaticParserReport{}, idxErr
		}

		syms, err := st.ListAllSymbols(ctx)
		if err != nil {
			_ = st.Close()
			_ = os.RemoveAll(tmpDir)
			return StaticParserReport{}, err
		}
		edges, err := st.ListAllEdges(ctx)
		if err != nil {
			_ = st.Close()
			_ = os.RemoveAll(tmpDir)
			return StaticParserReport{}, err
		}

		symByID := make(map[domain.ID]store.SymbolRecord, len(syms))
		undoc := 0
		for _, rec := range syms {
			symByID[rec.Symbol.ID] = rec
			if !rec.Symbol.HasDocumentation() {
				undoc++
				totalUndoc++
				if rec.Symbol.Signature != "" && rec.Symbol.EndByte > rec.Symbol.StartByte {
					totalValidUndoc++
				}
			}
		}

		resolvedSet := make(map[staticEdgeSpec]bool)
		for _, e := range edges {
			if e.ToSymbolID.IsZero() {
				continue
			}
			from, okF := symByID[e.FromSymbolID]
			to, okT := symByID[e.ToSymbolID]
			if !okF || !okT {
				continue
			}
			resolvedSet[staticEdgeSpec{
				fromQN: from.Symbol.QualifiedName,
				kind:   e.Kind,
				toQN:   to.Symbol.QualifiedName,
			}] = true
		}

		matched := 0
		for _, want := range fx.expectedEdges {
			if resolvedSet[want] {
				matched++
			}
		}
		falseCount := 0
		for _, bad := range fx.forbidden {
			if resolvedSet[bad] {
				falseCount++
			}
		}

		skelTokens := 0
		for rel := range fx.files {
			if skel, ok, err := st.GetFileSkeleton(ctx, rel); err == nil && ok {
				skelTokens += parser.EstimateTokens(skel.Content)
			}
		}
		var comp float64
		if rawTokens > 0 {
			comp = 1.0 - (float64(skelTokens) / float64(rawTokens))
			if comp < 0 {
				comp = 0
			}
			compSum += comp
			compCount++
		}

		_ = st.Close()
		_ = os.RemoveAll(tmpDir)

		langStats = append(langStats, LanguageEvalStats{
			Language:            fx.lang,
			SymbolsParsed:       len(syms),
			UndocumentedSymbols: undoc,
			ExpectedEdges:       len(fx.expectedEdges),
			MatchedEdges:        matched,
			FalseEdges:          falseCount,
			CompressionRatio:    comp,
		})

		totalExpected += len(fx.expectedEdges)
		totalMatched += matched
		totalFalse += falseCount
		totalForbidden += falseCount
	}

	var precision, recall, undocCov, meanComp float64
	if totalMatched+totalFalse > 0 {
		precision = float64(totalMatched) / float64(totalMatched+totalFalse)
	}
	if totalExpected > 0 {
		recall = float64(totalMatched) / float64(totalExpected)
	}
	if totalUndoc > 0 {
		undocCov = float64(totalValidUndoc) / float64(totalUndoc)
	}
	if compCount > 0 {
		meanComp = compSum / float64(compCount)
	}

	return StaticParserReport{
		Languages:                langStats,
		EdgePrecision:            precision,
		EdgeRecall:               recall,
		ForbiddenCollisions:      totalForbidden,
		UndocumentedCoverageRate: undocCov,
		SkeletonCompressionRatio: meanComp,
	}, nil
}

func defaultStaticFixtures() []staticLangFixture {
	return []staticLangFixture{
		{
			lang: domain.LangGo,
			files: map[string]string{
				"svc/helper.go": `package svc

func normalize(s string) string {
	trimmed := s
	for len(trimmed) > 0 && trimmed[0] == ' ' {
		trimmed = trimmed[1:]
	}
	return trimmed
}

type Client struct {
	Host string
}
`,
				"svc/runner.go": `package svc

import "net/http"

// Fetch retrieves a resource using http.Client.
func Fetch(c *http.Client, raw string) string {
	clean := normalize(raw)
	if c == nil {
		return clean
	}
	return clean
}
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "svc.Fetch", kind: domain.EdgeCalls, toQN: "svc.normalize"},
			},
			forbidden: []staticEdgeSpec{
				{fromQN: "svc.Fetch", kind: domain.EdgeReferencesType, toQN: "svc.Client"},
			},
		},
		{
			lang: domain.LangRuby,
			files: map[string]string{
				"app/services/audio.rb": `class Audio
  def self.fetch_bpm(url)
    cleaned = url.strip
    cleaned.downcase
  end
end
`,
				"app/models/song.rb": `require_relative "../services/audio"

class Song
  # Refresh BPM from streaming audio service.
  def refresh(url)
    bpm = Audio.fetch_bpm(url)
    bpm.to_s
  end
end
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "Song#refresh", kind: domain.EdgeCalls, toQN: "Audio.fetch_bpm"},
			},
		},
		{
			lang: domain.LangRust,
			files: map[string]string{
				"src/norm.rs": `pub fn clean_tag(raw: &str) -> String {
    let trimmed = raw.trim();
    trimmed.to_lowercase()
}
`,
				"src/lib.rs": `mod norm;

/// Process incoming metadata tag.
pub fn process_tag(raw: &str) -> String {
    let out = norm::clean_tag(raw);
    out
}
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "process_tag", kind: domain.EdgeCalls, toQN: "clean_tag"},
			},
		},
		{
			lang: domain.LangTypeScript,
			files: map[string]string{
				"web/format.ts": `export function formatTempo(bpm: number): string {
  const rounded = Math.round(bpm);
  return rounded + " BPM";
}
`,
				"web/card.ts": `import { formatTempo } from "./format";

/** Render tempo badge text. */
export function renderTempo(bpm: number): string {
  const label = formatTempo(bpm);
  return label.toUpperCase();
}
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "renderTempo", kind: domain.EdgeCalls, toQN: "formatTempo"},
			},
		},
		{
			lang: domain.LangPython,
			files: map[string]string{
				"pkg/norm.py": `def clean_key(key: str) -> str:
    cleaned = key.strip()
    return cleaned.upper()
`,
				"pkg/service.py": `from pkg.norm import clean_key

def analyze_track(key: str) -> str:
    """Analyze track musical key."""
    normed = clean_key(key)
    return normed
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "analyze_track", kind: domain.EdgeCalls, toQN: "clean_key"},
			},
		},
		{
			lang: domain.LangTempl,
			files: map[string]string{
				"view/badge.templ": `package view

templ badge(label string) {
	<span class="badge">{ label }</span>
}

templ SongCard(title string) {
	<div class="card">
		@badge(title)
	</div>
}
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "view.SongCard", kind: domain.EdgeCalls, toQN: "view.badge"},
			},
		},
		{
			lang: domain.LangRubyTemplate,
			files: map[string]string{
				"app/helpers/songs_helper.rb": `module SongsHelper
  def format_key(k)
    k.to_s.strip
  end
end
`,
				"app/views/songs/show.html.erb": `<div class="song">
  <%= format_key(@song.key) %>
</div>
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "views/songs/show", kind: domain.EdgeCalls, toQN: "SongsHelper#format_key"},
			},
		},
		{
			lang: domain.LangJinja,
			files: map[string]string{
				"templates/macros.jinja2": `{% macro render_badge(label) %}
  <span class="badge">{{ label }}</span>
{% endmacro %}
`,
				"templates/page.jinja2": `{% from "macros.jinja2" import render_badge %}
<main>
  {{ render_badge(title) }}
</main>
`,
			},
		},
		{
			lang: domain.LangSQL,
			files: map[string]string{
				"db/schema.sql": `-- Songs catalog table.
CREATE TABLE songs (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL,
  tempo INTEGER NOT NULL,
  musical_key TEXT NOT NULL
);

CREATE INDEX idx_songs_title ON songs(title);
`,
			},
		},
		{
			lang: domain.LangCSS,
			files: map[string]string{
				"assets/theme.css": `/* Primary song card styling. */
.song-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 16px;
}
`,
			},
		},
		{
			lang: domain.LangVue,
			files: map[string]string{
				"src/lib/issuing.js": `export async function issue(payload) {
  const res = payload;
  return res;
}
`,
				"src/views/StatementView.vue": `<!-- Issues a new fiscal statement. -->
<script setup>
import { issue } from '../lib/issuing.js'

async function submit() {
  const res = await issue({ amount: 100 })
  return res
}
</script>
<template>
  <button @click="submit">Submit</button>
</template>
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "StatementView.submit", kind: domain.EdgeCalls, toQN: "issue"},
			},
		},
		{
			lang: domain.LangC,
			files: map[string]string{
				"src/journal.c": `/* Writes a pending DPS entry to disk. */
int journal_record(const char *id) {
    if (!id) return -1;
    return 0;
}
`,
				"src/agent.c": `/* Handles an HTTP issue request. */
int agent_handle(const char *id) {
    int rc = journal_record(id);
    return rc;
}
`,
			},
			expectedEdges: []staticEdgeSpec{
				{fromQN: "agent_handle", kind: domain.EdgeCalls, toQN: "journal_record"},
			},
		},
	}
}
