// Package rust implements the Tree-sitter LanguagePack for Rust source files.
package rust

import (
	"fmt"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_rust "github.com/tree-sitter/tree-sitter-rust/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts Rust modules, traits, structs, enums, impl methods, functions,
// doc/rationale comments, imports, call/type/implements edges, and skeletons.
type Pack struct {
	lang *ts.Language
}

// New constructs a Rust LanguagePack backed by the official tree-sitter-rust grammar.
func New() *Pack {
	return &Pack{lang: ts.NewLanguage(tree_sitter_rust.Language())}
}

// Language returns domain.LangRust.
func (p *Pack) Language() domain.Language { return domain.LangRust }

// Extensions returns Rust source file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".rs"} }

// Parse extracts Rust symbols, doc/rationale comments, dependency edges, and a
// body-stripped AST skeleton from src.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(p.lang); err != nil {
		return parser.ParseResult{}, fmt.Errorf("set rust tree-sitter language: %w", err)
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{}, fmt.Errorf("tree-sitter failed to parse rust source")
	}
	defer tree.Close()

	res := parser.ParseResult{Language: domain.LangRust}
	var bodyRanges [][2]uint

	walkItems(tree.RootNode(), src, nil, -1, "", &res, &bodyRanges)
	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	return res, nil
}

func walkItems(
	container *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	implTrait string,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	if container == nil {
		return
	}
	for i := uint(0); i < container.ChildCount(); i++ {
		node := container.Child(i)
		if node == nil {
			continue
		}
		switch node.Kind() {
		case "use_declaration":
			raw := strings.TrimSpace(node.Utf8Text(src))
			raw = strings.TrimSuffix(strings.TrimPrefix(raw, "use "), ";")
			if raw != "" {
				res.Imports = append(res.Imports, strings.TrimSpace(raw))
			}
		case "mod_item":
			extractNamedContainer(node, src, namespace, parentIdx, domain.SymbolModule, res, bodyRanges)
		case "struct_item", "enum_item":
			extractTypeItem(node, src, namespace, parentIdx, domain.SymbolStruct, res)
		case "trait_item":
			extractNamedContainer(node, src, namespace, parentIdx, domain.SymbolTrait, res, bodyRanges)
		case "impl_item":
			extractImplItem(node, src, namespace, parentIdx, res, bodyRanges)
		case "function_item":
			extractFnItem(node, src, namespace, parentIdx, implTrait, res, bodyRanges)
		}
	}
}

func extractNamedContainer(
	node *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	kind domain.SymbolKind,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	nextNS := append(append([]string(nil), namespace...), name)
	qn := strings.Join(nextNS, "::")

	doc, rat := parser.ExtractPrecedingComments(node, src, isRustComment, cleanRustComment)
	sig := firstLineBeforeBrace(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if body := node.ChildByFieldName("body"); body != nil {
		walkItems(body, src, nextNS, symIdx, "", res, bodyRanges)
	}
}

func extractTypeItem(
	node *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	kind domain.SymbolKind,
	res *parser.ParseResult,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	qn := qualifyRust(namespace, name)
	doc, rat := parser.ExtractPrecedingComments(node, src, isRustComment, cleanRustComment)
	sig := firstLineBeforeBrace(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	seen := map[string]bool{name: true}
	collectRustTypeRefs(node.ChildByFieldName("body"), src, symIdx, seen, res)
}

func extractImplItem(
	node *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	typeNode := node.ChildByFieldName("type")
	if typeNode == nil {
		return
	}
	typeName := stripGenerics(strings.TrimSpace(typeNode.Utf8Text(src)))
	var traitName string
	if traitNode := node.ChildByFieldName("trait"); traitNode != nil {
		traitName = stripGenerics(strings.TrimSpace(traitNode.Utf8Text(src)))
	}

	nextNS := append(append([]string(nil), namespace...), typeName)
	if body := node.ChildByFieldName("body"); body != nil {
		walkItems(body, src, nextNS, parentIdx, traitName, res, bodyRanges)
	}
}

func extractFnItem(
	node *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	implTrait string,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	body := node.ChildByFieldName("body")

	doc, rat := parser.ExtractPrecedingComments(node, src, isRustComment, cleanRustComment)
	if body != nil {
		bodyRat := parser.ExtractLeadingBodyComments(body, src, isRustComment, cleanRustComment)
		rat = parser.AppendRationale(rat, bodyRat)
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	kind := domain.SymbolFunction
	if len(namespace) > 0 {
		kind = domain.SymbolMethod
	}
	qn := qualifyRust(namespace, name)
	sig := extractSigBeforeBody(node, body, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if implTrait != "" {
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: symIdx,
			ToName:          implTrait,
			Kind:            domain.EdgeImplements,
			Confidence:      1.0,
		})
	}

	seenTypes := map[string]bool{}
	collectRustTypeRefs(node.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
	collectRustTypeRefs(node.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
	collectRustCalls(body, src, symIdx, res)
}

func collectRustCalls(body *ts.Node, src []byte, symIdx int, res *parser.ParseResult) {
	if body == nil {
		return
	}
	seen := map[string]bool{}
	walkAll(body, func(n *ts.Node) {
		if n.Kind() != "call_expression" {
			return
		}
		fn := n.ChildByFieldName("function")
		if fn == nil {
			return
		}
		target := strings.TrimSpace(fn.Utf8Text(src))
		if target == "" || strings.Contains(target, "\n") || seen[target] {
			return
		}
		seen[target] = true
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: symIdx,
			ToName:          target,
			Kind:            domain.EdgeCalls,
			Confidence:      0.95,
		})
	})
}

func collectRustTypeRefs(node *ts.Node, src []byte, symIdx int, seen map[string]bool, res *parser.ParseResult) {
	if node == nil {
		return
	}
	walkAll(node, func(n *ts.Node) {
		if n.Kind() != "type_identifier" {
			return
		}
		name := strings.TrimSpace(n.Utf8Text(src))
		if name == "" || isRustBuiltin(name) || seen[name] {
			return
		}
		seen[name] = true
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: symIdx,
			ToName:          name,
			Kind:            domain.EdgeReferencesType,
			Confidence:      1.0,
		})
	})
}

func buildSymbol(node *ts.Node, src []byte, kind domain.SymbolKind, name, qn, sig, doc, rat string) domain.Symbol {
	raw := src[node.StartByte():node.EndByte()]
	return domain.Symbol{
		Kind:             kind,
		Name:             name,
		QualifiedName:    qn,
		Signature:        sig,
		DocComment:       doc,
		RationaleComment: rat,
		StartLine:        int(node.StartPosition().Row) + 1,
		EndLine:          int(node.EndPosition().Row) + 1,
		StartByte:        int(node.StartByte()),
		EndByte:          int(node.EndByte()),
		ASTHash:          parser.ComputeASTHash(raw),
		TokenEstimate:    parser.EstimateTokens(string(raw)),
	}
}

func qualifyRust(ns []string, name string) string {
	if len(ns) == 0 {
		return name
	}
	return strings.Join(ns, "::") + "::" + name
}

func stripGenerics(s string) string {
	if idx := strings.IndexByte(s, '<'); idx > 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func firstLineBeforeBrace(node *ts.Node, src []byte) string {
	text := string(src[node.StartByte():node.EndByte()])
	if idx := strings.IndexByte(text, '{'); idx > 0 {
		text = text[:idx]
	}
	if idx := strings.IndexByte(text, '\n'); idx > 0 {
		text = text[:idx]
	}
	return strings.TrimSpace(text)
}

func extractSigBeforeBody(node, body *ts.Node, src []byte) string {
	end := node.EndByte()
	if body != nil && body.StartByte() > node.StartByte() {
		end = body.StartByte()
	}
	return strings.TrimSpace(string(src[node.StartByte():end]))
}

func walkAll(node *ts.Node, visit func(*ts.Node)) {
	if node == nil {
		return
	}
	visit(node)
	for i := uint(0); i < node.ChildCount(); i++ {
		walkAll(node.Child(i), visit)
	}
}

func isRustComment(kind string) bool {
	return kind == "line_comment" || kind == "block_comment"
}

func cleanRustComment(raw string) string {
	s := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(s, "///"):
		return strings.TrimSpace(strings.TrimPrefix(s, "///"))
	case strings.HasPrefix(s, "//!"):
		return strings.TrimSpace(strings.TrimPrefix(s, "//!"))
	case strings.HasPrefix(s, "//"):
		return strings.TrimSpace(strings.TrimPrefix(s, "//"))
	case strings.HasPrefix(s, "/*") && strings.HasSuffix(s, "*/"):
		inner := strings.TrimSuffix(strings.TrimPrefix(s, "/*"), "*/")
		return strings.TrimSpace(strings.TrimPrefix(inner, "*"))
	default:
		return s
	}
}

func isRustBuiltin(name string) bool {
	switch name {
	case "String", "Vec", "Option", "Result", "Box", "Arc", "Rc", "Self",
		"bool", "char", "str", "i8", "i16", "i32", "i64", "i128", "isize",
		"u8", "u16", "u32", "u64", "u128", "usize", "f32", "f64":
		return true
	default:
		return false
	}
}
