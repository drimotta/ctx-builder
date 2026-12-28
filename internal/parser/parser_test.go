package parser_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

type dummyPack struct {
	lang domain.Language
	exts []string
}

func (d dummyPack) Language() domain.Language { return d.lang }
func (d dummyPack) Extensions() []string      { return d.exts }
func (d dummyPack) Parse(_ string, _ []byte) (parser.ParseResult, error) {
	return parser.ParseResult{Language: d.lang}, nil
}

func TestBuildSkeletonReplacesBodiesPreservingOuterStructure(t *testing.T) {
	src := "package demo\n\n// Greet says hello.\nfunc Greet(name string) string {\n\treturn \"hi \" + name\n}\n"
	bodyStart := uint(strings.Index(src, "{\n"))
	bodyEnd := uint(strings.LastIndex(src, "}") + 1)

	got := parser.BuildSkeleton([]byte(src), [][2]uint{{bodyStart, bodyEnd}}, "{ /* ... */ }")
	want := "package demo\n\n// Greet says hello.\nfunc Greet(name string) string { /* ... */ }\n"
	if got != want {
		t.Fatalf("BuildSkeleton() mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestHashesAndTokenEstimate(t *testing.T) {
	h1 := parser.ComputeContentHash([]byte("hello"))
	h2 := parser.ComputeContentHash([]byte("hello"))
	h3 := parser.ComputeContentHash([]byte("world"))
	if h1 != h2 || h1 == h3 || len(h1) != 64 {
		t.Fatalf("unexpected content hashes: %q %q %q", h1, h2, h3)
	}

	e1 := parser.ComputeEmbedHash("nomic-embed-text", "doc text")
	e2 := parser.ComputeEmbedHash("text-embedding-004", "doc text")
	if e1 == e2 {
		t.Fatal("embed hash must differ when embedding model changes")
	}

	if parser.EstimateTokens("abcd") != 1 || parser.EstimateTokens("") != 0 {
		t.Fatalf("unexpected token estimates: abcd=%d empty=%d", parser.EstimateTokens("abcd"), parser.EstimateTokens(""))
	}
}

func TestWalkRepoRespectsGitignoreExtraIgnoreAndSupportedExtensions(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".gitignore", "ignored_dir/\n*.gen.go\n!keep.gen.go\n")
	mustWrite(".git/HEAD", "ref: refs/heads/main\n")
	mustWrite(".stubs/libnfse/stub.go", "package stub\n")
	mustWrite("cmd/app/main.go", "package main\n")
	mustWrite("app/models/song.rb", "class Song; end\n")
	mustWrite("ignored_dir/skip.go", "package skip\n")
	mustWrite("pkg/foo.gen.go", "package pkg\n")
	mustWrite("pkg/keep.gen.go", "package pkg\n")
	mustWrite("vendor/lib/dep.go", "package lib\n")
	mustWrite("README.md", "# unsupported ext\n")

	reg := parser.NewRegistry(
		dummyPack{lang: domain.LangGo, exts: []string{".go"}},
		dummyPack{lang: domain.LangRuby, exts: []string{".rb"}},
	)

	files, err := parser.WalkRepo(root, []string{"**/vendor/**"}, reg)
	if err != nil {
		t.Fatalf("WalkRepo() error: %v", err)
	}

	gotPaths := make(map[string]domain.Language, len(files))
	for _, f := range files {
		gotPaths[f.RelPath] = f.Language
	}

	wantPaths := map[string]domain.Language{
		"cmd/app/main.go":   domain.LangGo,
		"app/models/song.rb": domain.LangRuby,
		"pkg/keep.gen.go":   domain.LangGo,
	}

	if len(gotPaths) != len(wantPaths) {
		t.Fatalf("WalkRepo() returned %v, want %v", gotPaths, wantPaths)
	}
	for p, lang := range wantPaths {
		if gotPaths[p] != lang {
			t.Errorf("path %q: got lang %q, want %q", p, gotPaths[p], lang)
		}
	}
}

func TestStripBoilerplateCommentsRemovesSPDXAndPragmas(t *testing.T) {
	got := parser.StripBoilerplateComments("SPDX-License-Identifier: AGPL-3.0-only\nfrozen_string_literal: true\nBuilds and signs a DPS.")
	if got != "Builds and signs a DPS." {
		t.Fatalf("StripBoilerplateComments() = %q, want %q", got, "Builds and signs a DPS.")
	}
	onlyBoilerplate := parser.StripBoilerplateComments("SPDX-License-Identifier: GPL-3.0-only\nfrozen_string_literal: true")
	if onlyBoilerplate != "" {
		t.Fatalf("expected empty string for boilerplate-only comments, got %q", onlyBoilerplate)
	}
}
