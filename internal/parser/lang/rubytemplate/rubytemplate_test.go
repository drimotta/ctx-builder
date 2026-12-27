package rubytemplate_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/rubytemplate"
)

const sampleERB = `<%# Song details view displaying BPM, musical key, and attached streaming links. %>
<%# Re-fetching metadata happens via the links partial form submission. %>
<main id="song-details" data-song-id="<%= @song.id %>">
  <h1><%= @song.title %></h1>
  <%= render partial: "songs/links", locals: { song: @song } %>
  <%= render AudioBadgeComponent.new(song: @song) %>
  <%= link_to "Refresh", refresh_key_and_tempo_path(@song) %>
</main>
`

const sampleHAML = `-# Partial rendering streaming links for an existing song.
-# Calls StreamingLinkPolicy to gate add/remove actions.
%section#links-pane
  = render "shared/flash_banner"
  - if StreamingLinkPolicy.can_edit?(current_user, song)
    = button_to "Add link", song_links_path(song)
`

func TestRubyTemplatePackParsesERBAndHAML(t *testing.T) {
	pack := rubytemplate.New()
	if pack.Language() != domain.LangRubyTemplate {
		t.Fatalf("Language() = %q, want ruby-template", pack.Language())
	}

	t.Run("ERB extracts view symbol, comments, renders, helpers, and constants", func(t *testing.T) {
		res, err := pack.Parse("app/views/songs/show.html.erb", []byte(sampleERB))
		if err != nil {
			t.Fatalf("Parse(erb) error: %v", err)
		}
		if len(res.Symbols) != 1 {
			t.Fatalf("expected 1 template symbol, got %d", len(res.Symbols))
		}
		sym := res.Symbols[0].Symbol
		if !strings.Contains(sym.DocComment, "Song details view displaying BPM") {
			t.Errorf("missing ERB doc comment: %q", sym.DocComment)
		}
		if len(res.Imports) == 0 || res.Imports[0] != "songs/links" {
			t.Errorf("expected partial import songs/links, got %v", res.Imports)
		}

		var hasPartial, hasHelper, hasConst bool
		for _, e := range res.Edges {
			if e.Kind == domain.EdgeCalls && e.ToName == "songs/links" {
				hasPartial = true
			}
			if e.Kind == domain.EdgeCalls && e.ToName == "refresh_key_and_tempo_path" {
				hasHelper = true
			}
			if e.Kind == domain.EdgeReferencesType && e.ToName == "AudioBadgeComponent" {
				hasConst = true
			}
		}
		if !hasPartial || !hasHelper || !hasConst {
			t.Errorf("missing expected ERB edges (partial=%v helper=%v const=%v); edges=%+v",
				hasPartial, hasHelper, hasConst, res.Edges)
		}
	})

	t.Run("HAML extracts comments, partial renders, helpers, and constants", func(t *testing.T) {
		res, err := pack.Parse("app/views/songs/_links.html.haml", []byte(sampleHAML))
		if err != nil {
			t.Fatalf("Parse(haml) error: %v", err)
		}
		if len(res.Symbols) != 1 {
			t.Fatalf("expected 1 HAML symbol, got %d", len(res.Symbols))
		}
		sym := res.Symbols[0].Symbol
		if !strings.Contains(sym.DocComment, "Partial rendering streaming links") {
			t.Errorf("missing HAML comment: %q", sym.DocComment)
		}
		var hasFlash, hasPolicy, hasPath bool
		for _, e := range res.Edges {
			if e.Kind == domain.EdgeCalls && e.ToName == "shared/flash_banner" {
				hasFlash = true
			}
			if e.Kind == domain.EdgeReferencesType && e.ToName == "StreamingLinkPolicy" {
				hasPolicy = true
			}
			if e.Kind == domain.EdgeCalls && e.ToName == "song_links_path" {
				hasPath = true
			}
		}
		if !hasFlash || !hasPolicy || !hasPath {
			t.Errorf("missing expected HAML edges (flash=%v policy=%v path=%v); edges=%+v",
				hasFlash, hasPolicy, hasPath, res.Edges)
		}
	})
}
