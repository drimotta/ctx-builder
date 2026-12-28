package indexer_test

import (
	"context"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/golang"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/templ"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/typescript"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func TestResolveEdgesAvoidsStdlibShadowingCrossLangAndAmbiguousMatches(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	// 1. Go packages reproducing *http.Client -> gdrive.Client (unique type),
	// *http.Transport -> netutil.Transport, and Config -> same-file Client bugs.
	writeFixture(t, repo, "internal/gdrive/client.go", `package gdrive

// Client uploads files to Google Drive.
type Client struct {
	Token string
}

// Transport is the sole Transport struct in the repo (must not match *http.Transport).
type Transport struct {
	MaxIdle int
}
`)
	writeFixture(t, repo, "internal/streaming/resolve.go", `package streaming

import (
	"net/http"
	"strings"
)

// Resolver fetches streaming track metadata.
type Resolver struct {
	client    *http.Client
	transport *http.Transport
}

// Resolve normalizes and fetches a track.
func (r *Resolver) Resolve(raw string) string {
	return strings.TrimSpace(raw)
}
`)
	writeFixture(t, repo, "internal/jiracloud/client.go", `package jiracloud

import "net/http"

// Config holds Jira Cloud settings.
type Config struct {
	HTTPClient *http.Client
}

// Client talks to Jira Cloud.
type Client struct {
	cfg Config
}

// TrimSpace is an unrelated local helper that must not match strings.TrimSpace.
func TrimSpace(s string) string { return s }
`)

	// 2. Go .templ calling @icon(...) vs JS shell.js defining icon(...).
	writeFixture(t, repo, "internal/view/icons.templ", `package view

templ icon(classes string) {
	<i class={ classes }></i>
}

templ IconRefresh() {
	@icon("fa-solid fa-arrows-rotate")
}
`)
	writeFixture(t, repo, "cmd/web/shell.js", `(function (global) {
  function icon(name) { return name; }
  function api(method, url) { return method + url; }
})(window);
`)

	// 3. Ambiguous unqualified JS helper t() in two unrelated browser files.
	writeFixture(t, repo, "cmd/web/band.js", `(function (global) {
  function t(key) { return key; }
})(window);
`)
	writeFixture(t, repo, "cmd/web/i18n.js", `(function (global) {
  function t(key, params) { return key; }
})(window);
`)
	writeFixture(t, repo, "cmd/web/details.js", `(function (global) {
  function loadDetails() {
    api("GET", "/api/songs");
    return t("details.title");
  }
})(window);
`)

	reg := parser.NewRegistry(golang.New(), templ.New(), typescript.New())
	st, err := store.OpenSQLite(":memory:", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	emb := embedder.NewHashEmbedder("test:hash:16", 16)
	if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: repo}); err != nil {
		t.Fatalf("Index() error: %v", err)
	}

	syms, err := st.ListAllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}
	symByID := make(map[domain.ID]store.SymbolRecord, len(syms))
	for _, s := range syms {
		symByID[s.Symbol.ID] = s
	}

	edges, err := st.ListAllEdges(ctx)
	if err != nil {
		t.Fatal(err)
	}

	type resolvedEdge struct {
		fromQN   string
		fromFile string
		kind     domain.EdgeKind
		toQN     string
		toFile   string
		toLang   domain.Language
	}
	var resolved []resolvedEdge
	for _, e := range edges {
		if e.ToSymbolID == "" {
			continue
		}
		from := symByID[e.FromSymbolID]
		to := symByID[e.ToSymbolID]
		resolved = append(resolved, resolvedEdge{
			fromQN:   from.Symbol.QualifiedName,
			fromFile: from.FilePath,
			kind:     e.Kind,
			toQN:     to.Symbol.QualifiedName,
			toFile:   to.FilePath,
			toLang:   to.Language,
		})
	}

	hasEdge := func(fromQN string, kind domain.EdgeKind, toQN, toFile string) bool {
		for _, r := range resolved {
			if r.fromQN == fromQN && r.kind == kind && r.toQN == toQN && (toFile == "" || r.toFile == toFile) {
				return true
			}
		}
		return false
	}

	// False edges that MUST NOT exist:
	if hasEdge("streaming.Resolver", domain.EdgeReferencesType, "gdrive.Client", "") {
		t.Errorf("stdlib *http.Client falsely resolved streaming.Resolver -> gdrive.Client")
	}
	if hasEdge("streaming.Resolver", domain.EdgeReferencesType, "gdrive.Transport", "") {
		t.Errorf("stdlib *http.Transport falsely resolved streaming.Resolver -> unique gdrive.Transport")
	}
	if hasEdge("jiracloud.Config", domain.EdgeReferencesType, "jiracloud.Client", "") {
		t.Errorf("stdlib *http.Client falsely resolved jiracloud.Config -> jiracloud.Client")
	}
	if hasEdge("streaming.Resolver.Resolve", domain.EdgeCalls, "jiracloud.TrimSpace", "") {
		t.Errorf("stdlib strings.TrimSpace falsely resolved to jiracloud.TrimSpace")
	}
	if hasEdge("view.IconRefresh", domain.EdgeCalls, "icon", "cmd/web/shell.js") {
		t.Errorf("Go .templ view.IconRefresh falsely resolved cross-language to cmd/web/shell.js icon")
	}
	if hasEdge("loadDetails", domain.EdgeCalls, "t", "cmd/web/band.js") {
		t.Errorf("ambiguous JS call t() in details.js falsely resolved to unrelated band.js")
	}

	// Valid edges that MUST exist:
	if !hasEdge("jiracloud.Client", domain.EdgeReferencesType, "jiracloud.Config", "internal/jiracloud/client.go") {
		t.Errorf("expected jiracloud.Client -> jiracloud.Config type_ref; resolved=%+v", resolved)
	}
	if !hasEdge("view.IconRefresh", domain.EdgeCalls, "view.icon", "internal/view/icons.templ") {
		t.Errorf("expected view.IconRefresh -> view.icon call edge; resolved=%+v", resolved)
	}
	if !hasEdge("loadDetails", domain.EdgeCalls, "api", "cmd/web/shell.js") {
		t.Errorf("expected unambiguous JS call loadDetails -> api in shell.js; resolved=%+v", resolved)
	}
}

func TestResolveEdgesPickBestTieBreakIsDeterministic(t *testing.T) {
	ctx := context.Background()

	runWithOrder := func(insertOrder []string) string {
		st, err := store.OpenSQLite(":memory:", 4)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		idFor := func() domain.ID {
			id, err := domain.NewID()
			if err != nil {
				t.Fatal(err)
			}
			return id
		}

		// Two files in different directories export identically named helper methods
		// that tie on import/kind heuristics when called via qualified suffix.
		for _, fp := range insertOrder {
			fid := idFor()
			sid := idFor()
			if err := st.ReplaceFile(ctx, store.FileReplacement{
				File: domain.File{ID: fid, Path: fp, Language: domain.LangRuby, ContentHash: "h-" + fp},
				Symbols: []domain.Symbol{
					{
						ID:            sid,
						FileID:        fid,
						Kind:          domain.SymbolMethod,
						Name:          "run",
						QualifiedName: "Worker#run",
						Signature:     "def run",
						ASTHash:       "a",
						EmbedHash:     "e",
					},
				},
				Vectors: map[domain.ID][]float32{sid: {1, 0, 0, 0}},
			}); err != nil {
				t.Fatal(err)
			}
		}

		callerFileID := idFor()
		callerSymID := idFor()
		edgeID := idFor()
		if err := st.ReplaceFile(ctx, store.FileReplacement{
			File: domain.File{ID: callerFileID, Path: "app/main.rb", Language: domain.LangRuby, ContentHash: "main"},
			Symbols: []domain.Symbol{
				{
					ID:            callerSymID,
					FileID:        callerFileID,
					Kind:          domain.SymbolMethod,
					Name:          "start",
					QualifiedName: "Main#start",
					Signature:     "def start",
					ASTHash:       "am",
					EmbedHash:     "em",
				},
			},
			Edges: []domain.Edge{
				{
					ID:           edgeID,
					FromSymbolID: callerSymID,
					ToName:       "Worker#run",
					Kind:         domain.EdgeCalls,
					Confidence:   1.0,
				},
			},
			Vectors: map[domain.ID][]float32{callerSymID: {0, 1, 0, 0}},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := indexer.ResolveEdges(ctx, st); err != nil {
			t.Fatalf("ResolveEdges error: %v", err)
		}
		edges, err := st.ListEdgesFrom(ctx, []domain.ID{callerSymID})
		if err != nil || len(edges) != 1 || edges[0].ToSymbolID.IsZero() {
			t.Fatalf("expected resolved edge, got %+v err=%v", edges, err)
		}
		recs, err := st.GetSymbolsByIDs(ctx, []domain.ID{edges[0].ToSymbolID})
		if err != nil || len(recs) != 1 {
			t.Fatalf("GetSymbolsByIDs error: %v", err)
		}
		return recs[0].FilePath
	}

	gotA := runWithOrder([]string{"app/alpha/worker.rb", "app/zeta/worker.rb"})
	gotB := runWithOrder([]string{"app/zeta/worker.rb", "app/alpha/worker.rb"})
	if gotA != "app/alpha/worker.rb" || gotB != "app/alpha/worker.rb" {
		t.Fatalf("expected deterministic tie-break to app/alpha/worker.rb, got forward=%q reverse=%q", gotA, gotB)
	}
}
