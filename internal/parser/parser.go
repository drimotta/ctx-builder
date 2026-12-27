// Package parser defines language-agnostic Tree-sitter AST extraction interfaces,
// source-tree walking with .gitignore support, content hashing, and skeleton generation.
package parser

import (
	"fmt"
	"path/filepath"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

// RawEdge captures an unresolved outgoing AST edge emitted by a language pack.
// Resolution against target symbol IDs happens after all files in the repository
// are parsed so cross-file references resolve cleanly regardless of parse order.
type RawEdge struct {
	FromSymbolIndex int
	ToName          string
	Kind            domain.EdgeKind
	Confidence      float64
}

// ParsedSymbol holds a single extracted symbol plus its nesting relationship
// within the same file.
type ParsedSymbol struct {
	Symbol      domain.Symbol
	ParentIndex int // -1 if top-level
}

// ParseResult contains all AST artifacts extracted from one source file.
type ParseResult struct {
	Language domain.Language
	Symbols  []ParsedSymbol
	Edges    []RawEdge
	Imports  []string
	Skeleton string
}

// LanguagePack encapsulates Tree-sitter grammar and extraction rules for a single
// programming language.
type LanguagePack interface {
	Language() domain.Language
	Extensions() []string
	Parse(relPath string, src []byte) (ParseResult, error)
}

// Registry maps file extensions to registered LanguagePack implementations.
type Registry struct {
	byExt  map[string]LanguagePack
	byLang map[domain.Language]LanguagePack
}

// NewRegistry creates a Registry preloaded with the provided language packs.
func NewRegistry(packs ...LanguagePack) *Registry {
	r := &Registry{
		byExt:  make(map[string]LanguagePack),
		byLang: make(map[domain.Language]LanguagePack),
	}
	for _, p := range packs {
		r.Register(p)
	}
	return r
}

// Register adds pack to the registry for its declared language and extensions.
func (r *Registry) Register(pack LanguagePack) {
	if pack == nil {
		return
	}
	r.byLang[pack.Language()] = pack
	for _, ext := range pack.Extensions() {
		r.byExt[strings.ToLower(ext)] = pack
	}
}

// ForPath selects the LanguagePack matching the file extension of relPath.
func (r *Registry) ForPath(relPath string) (LanguagePack, bool) {
	ext := strings.ToLower(filepath.Ext(relPath))
	pack, ok := r.byExt[ext]
	return pack, ok
}

// ParseFile locates the matching LanguagePack for relPath and parses src.
func (r *Registry) ParseFile(relPath string, src []byte) (ParseResult, error) {
	pack, ok := r.ForPath(relPath)
	if !ok {
		return ParseResult{}, fmt.Errorf("no language pack registered for %q", relPath)
	}
	return pack.Parse(relPath, src)
}
