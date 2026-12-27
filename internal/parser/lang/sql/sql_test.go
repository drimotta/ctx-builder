package sql_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	sqlpack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/sql"
)

const sampleMigrationSQL = `-- Canonical cross-platform streaming track cache shared across services.
CREATE TABLE streaming_tracks (
    id         TEXT    PRIMARY KEY,
    isrc       TEXT    NOT NULL DEFAULT '',
    name       TEXT    NOT NULL,
    artist     TEXT    NOT NULL DEFAULT '',
    duration   TEXT    NOT NULL DEFAULT '',
    key_sig    TEXT    NOT NULL DEFAULT '',
    bpm        TEXT    NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL
);

CREATE UNIQUE INDEX idx_streaming_tracks_isrc
    ON streaming_tracks (isrc)
    WHERE isrc <> '';

-- Maps each streaming service's external track ID to a canonical track row.
CREATE TABLE streaming_track_links (
    service     TEXT NOT NULL,
    external_id TEXT NOT NULL,
    track_id    TEXT NOT NULL REFERENCES streaming_tracks(id) ON DELETE CASCADE,
    PRIMARY KEY (service, external_id)
);

CREATE VIEW active_streaming_tracks AS
SELECT id, name, updated_at FROM streaming_tracks;

ALTER TABLE streaming_tracks ADD COLUMN source TEXT NOT NULL DEFAULT '';
`

func TestSQLPackExtractsDDLSymbolsColumnsCommentsAndEdges(t *testing.T) {
	pack := sqlpack.New()
	if pack.Language() != domain.LangSQL {
		t.Fatalf("Language() = %q, want sql", pack.Language())
	}

	res, err := pack.Parse("internal/store/migrations/000024_streaming_track_cache.up.sql", []byte(sampleMigrationSQL))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	tracks, ok := byName["streaming_tracks"]
	if !ok {
		t.Fatalf("missing streaming_tracks symbol, got %v", keysOf(byName))
	}
	if tracks.Symbol.Kind != domain.SymbolStruct {
		t.Errorf("streaming_tracks kind = %q, want struct", tracks.Symbol.Kind)
	}
	if !strings.Contains(tracks.Symbol.DocComment, "Canonical cross-platform streaming track cache") {
		t.Errorf("expected doc comment on streaming_tracks, got %q", tracks.Symbol.DocComment)
	}
	if !strings.Contains(tracks.Symbol.Signature, "updated_at") || !strings.Contains(tracks.Symbol.Signature, "key_sig") {
		t.Errorf("expected column names in streaming_tracks signature for retrieval, got %q", tracks.Symbol.Signature)
	}

	if _, ok := byName["idx_streaming_tracks_isrc"]; !ok {
		t.Errorf("missing idx_streaming_tracks_isrc symbol, got %v", keysOf(byName))
	}
	if _, ok := byName["streaming_track_links"]; !ok {
		t.Errorf("missing streaming_track_links symbol, got %v", keysOf(byName))
	}
	if _, ok := byName["active_streaming_tracks"]; !ok {
		t.Errorf("missing active_streaming_tracks view symbol, got %v", keysOf(byName))
	}

	var hasIndexEdge, hasFKEdge bool
	for _, e := range res.Edges {
		fromQN := res.Symbols[e.FromSymbolIndex].Symbol.QualifiedName
		if fromQN == "idx_streaming_tracks_isrc" && e.Kind == domain.EdgeReferencesType && e.ToName == "streaming_tracks" {
			hasIndexEdge = true
		}
		if fromQN == "streaming_track_links" && e.Kind == domain.EdgeReferencesType && e.ToName == "streaming_tracks" {
			hasFKEdge = true
		}
	}
	if !hasIndexEdge || !hasFKEdge {
		t.Errorf("expected table reference edges (index=%v fk=%v); edges=%+v", hasIndexEdge, hasFKEdge, res.Edges)
	}
}

func TestSQLPackSkipsInsertOnlySeedDumps(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("INSERT INTO songs (id, name) VALUES ('id', 'Master of Puppets');\n")
	}
	pack := sqlpack.New()
	res, err := pack.Parse("docs/seed_metal_bands.sql", []byte(b.String()))
	if err != nil {
		t.Fatalf("Parse(seed) error: %v", err)
	}
	if len(res.Symbols) != 0 {
		t.Errorf("expected 0 symbols from INSERT-only seed dump, got %d", len(res.Symbols))
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
