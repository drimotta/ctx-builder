package domain

import (
	"fmt"
	"path"
	"strings"
)

// Language identifies a source language supported by a Tree-sitter language pack.
type Language string

const (
	LangGo         Language = "go"
	LangRuby       Language = "ruby"
	LangRust       Language = "rust"
	LangTypeScript Language = "typescript"
	LangPython       Language = "python"
	LangTempl        Language = "templ"
	LangRubyTemplate Language = "ruby-template"
	LangJinja        Language = "jinja"
	LangSQL          Language = "sql"
	LangCSS          Language = "css"
)

// IsValid reports whether l is one of the supported languages.
func (l Language) IsValid() bool {
	switch l {
	case LangGo, LangRuby, LangRust, LangTypeScript, LangPython,
		LangTempl, LangRubyTemplate, LangJinja, LangSQL, LangCSS:
		return true
	default:
		return false
	}
}

// SymbolKind classifies an extracted AST declaration.
type SymbolKind string

const (
	SymbolFunction  SymbolKind = "function"
	SymbolMethod    SymbolKind = "method"
	SymbolClass     SymbolKind = "class"
	SymbolStruct    SymbolKind = "struct"
	SymbolInterface SymbolKind = "interface"
	SymbolTrait     SymbolKind = "trait"
	SymbolImpl      SymbolKind = "impl"
	SymbolModule    SymbolKind = "module"
)

// IsValid reports whether k is a recognized symbol kind.
func (k SymbolKind) IsValid() bool {
	switch k {
	case SymbolFunction, SymbolMethod, SymbolClass, SymbolStruct,
		SymbolInterface, SymbolTrait, SymbolImpl, SymbolModule:
		return true
	default:
		return false
	}
}

// EdgeKind classifies a directed dependency relationship between symbols or files.
type EdgeKind string

const (
	EdgeCalls          EdgeKind = "calls"
	EdgeReferencesType EdgeKind = "references_type"
	EdgeImports        EdgeKind = "imports"
	EdgeImplements     EdgeKind = "implements"
)

// IsValid reports whether k is a recognized dependency edge kind.
func (k EdgeKind) IsValid() bool {
	switch k {
	case EdgeCalls, EdgeReferencesType, EdgeImports, EdgeImplements:
		return true
	default:
		return false
	}
}

// Tier defines how richly a selected symbol is rendered inside a token-budgeted bundle.
type Tier string

const (
	// TierFull emits the complete source implementation with comments and line anchors.
	TierFull Tier = "full"
	// TierSignature emits only doc/rationale comments and the symbol signature.
	TierSignature Tier = "signature"
	// TierSkeleton emits a stripped file-level AST outline for surrounding context.
	TierSkeleton Tier = "skeleton"
)

// File represents an indexed source file tracked for incremental updates.
type File struct {
	ID          ID
	Path        string
	Language    Language
	ContentHash string
	MtimeNS     int64
	ByteSize    int64
	IndexedAt   int64
}

// Symbol represents an extracted AST declaration together with its documentation,
// rationale comments, source spans, and content hashes for incremental re-embedding.
type Symbol struct {
	ID               ID
	FileID           ID
	ParentSymbolID   ID
	Kind             SymbolKind
	Name             string
	QualifiedName    string
	Signature        string
	DocComment       string
	RationaleComment string
	StartLine        int
	EndLine          int
	StartByte        int
	EndByte          int
	ASTHash          string
	EmbedHash        string
	TokenEstimate    int
}

// HasDocumentation reports whether the symbol carries either a doc comment or a
// rationale comment. Undocumented symbols are still indexed so the dependency graph
// stays intact and downstream agents avoid reinventing existing helpers.
func (s Symbol) HasDocumentation() bool {
	return strings.TrimSpace(s.DocComment) != "" || strings.TrimSpace(s.RationaleComment) != ""
}

// EmbeddingText builds the canonical string representation hashed into EmbedHash
// and sent to the embedding provider for this symbol.
// Combining file path, qualified name, signature, and both doc and rationale comments
// ensures semantic queries match intent while undocumented helpers still produce a
// meaningful structural embedding for dependency discovery.
func (s Symbol) EmbeddingText(filePath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s :: %s :: %s", filePath, s.QualifiedName, s.Signature)
	if doc := strings.TrimSpace(s.DocComment); doc != "" {
		fmt.Fprintf(&b, "\n%s", doc)
	}
	if rationale := strings.TrimSpace(s.RationaleComment); rationale != "" {
		fmt.Fprintf(&b, "\n%s", rationale)
	}
	return b.String()
}

// Edge represents a directed relationship extracted from the AST (calls, type
// references, imports, or trait/interface implementations).
// ToSymbolID may be empty when a dynamic or external target cannot be resolved
// statically; ToName preserves the raw identifier for fallback matching.
type Edge struct {
	ID           ID
	FromSymbolID ID
	ToSymbolID   ID
	ToName       string
	Kind         EdgeKind
	Confidence   float64
}

// BundleSymbol holds a retrieved symbol selected for inclusion in a ContextBundle.
type BundleSymbol struct {
	Symbol   Symbol
	FilePath string
	Score    float64
	Tier     Tier
	Source   string
	Reason   string
}

// FileSkeleton holds a condensed AST outline for a file referenced by a bundle.
type FileSkeleton struct {
	FilePath string
	Language Language
	Content  string
}

// IsTestFilePath reports whether a repo-relative POSIX file path belongs to an
// automated test or spec file across supported language conventions.
// Sharing this pure predicate in domain keeps retrieval demotion and AST graph
// expansion consistent without coupling internal packages together.
func IsTestFilePath(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rb") ||
		strings.HasSuffix(base, "_spec.rb") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasPrefix(base, "test_") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	return strings.HasPrefix(filePath, "test/") ||
		strings.HasPrefix(filePath, "tests/") ||
		strings.HasPrefix(filePath, "spec/")
}

// ContextBundle is the token-budgeted output artifact produced for a coding harness.
type ContextBundle struct {
	RepoRoot    string
	GitBranch   string
	GitCommit   string
	Query       string
	TokenBudget int
	TokenCount  int
	Symbols     []BundleSymbol
	Skeletons   []FileSkeleton
	Edges       []Edge
}
