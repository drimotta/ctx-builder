package jinja_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/jinja"
)

const sampleJinja = `{# Song details template rendering key, BPM, and streaming link actions. #}
{% extends "layouts/base.jinja2" %}
{% include "partials/links_list.jinja2" %}

{# Renders a clickable BPM and musical key badge for a song. #}
{% macro tempo_badge(song) %}
  <span class="bpm">{{ format_bpm(song.tempo) }}</span>
{% endmacro %}

{% block content %}
  <main id="song-details">
    {{ tempo_badge(song) }}
  </main>
{% endblock %}
`

func TestJinjaPackExtractsTemplateMacrosBlocksCommentsAndEdges(t *testing.T) {
	pack := jinja.New()
	if pack.Language() != domain.LangJinja {
		t.Fatalf("Language() = %q, want jinja", pack.Language())
	}

	res, err := pack.Parse("templates/songs/details.jinja2", []byte(sampleJinja))
	if err != nil {
		t.Fatalf("Parse(jinja) error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	if _, ok := byName["templates/songs/details.jinja2"]; !ok {
		t.Fatalf("missing file-level template symbol; got %v", byName)
	}
	macro, ok := byName["templates/songs/details.jinja2::tempo_badge"]
	if !ok {
		t.Fatalf("missing macro tempo_badge; got %v", byName)
	}
	if !strings.Contains(macro.Symbol.DocComment, "clickable BPM and musical key badge") {
		t.Errorf("missing macro doc comment: %q", macro.Symbol.DocComment)
	}
	if _, ok := byName["templates/songs/details.jinja2::content"]; !ok {
		t.Fatalf("missing block content; got %v", byName)
	}
	if len(res.Imports) != 2 {
		t.Errorf("expected 2 imports (extends + include), got %v", res.Imports)
	}

	var hasFormatBPM bool
	for _, e := range res.Edges {
		if e.Kind == domain.EdgeCalls && e.ToName == "format_bpm" {
			hasFormatBPM = true
		}
	}
	if !hasFormatBPM {
		t.Errorf("expected format_bpm call edge; edges=%+v", res.Edges)
	}
}
