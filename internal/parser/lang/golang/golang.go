// Package golang implements the Tree-sitter LanguagePack for Go source files.
package golang

import (
	"fmt"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_go "github.com/tree-sitter/tree-sitter-go/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts Go symbols, comments, imports, call/type edges, and AST skeletons.
type Pack struct {
	lang *ts.Language
}

// New constructs a Go LanguagePack backed by the official tree-sitter-go grammar.
func New() *Pack {
	return &Pack{lang: ts.NewLanguage(tree_sitter_go.Language())}
}

// Language returns domain.LangGo.
func (p *Pack) Language() domain.Language { return domain.LangGo }

// Extensions returns the Go file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".go"} }

// Parse extracts package-qualified symbols, doc and in-body rationale comments,
// outgoing call/type edges, imports, and a body-stripped AST skeleton from src.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	// Tree-sitter Parser instances are not goroutine-safe, so creating one per Parse
	// call keeps Pack safely reusable across concurrent workers with zero locking.
	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(p.lang); err != nil {
		return parser.ParseResult{}, fmt.Errorf("set go tree-sitter language: %w", err)
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{}, fmt.Errorf("tree-sitter failed to parse go source")
	}
	defer tree.Close()

	root := tree.RootNode()
	pkgName := extractPackageName(root, src)

	res := parser.ParseResult{
		Language: domain.LangGo,
	}
	var bodyRanges [][2]uint

	count := root.ChildCount()
	for i := uint(0); i < count; i++ {
		node := root.Child(i)
		if node == nil {
			continue
		}
		switch node.Kind() {
		case "import_declaration":
			res.Imports = append(res.Imports, extractImports(node, src)...)
		case "type_declaration":
			extractTypeDecl(node, src, pkgName, &res)
		case "function_declaration":
			extractFuncDecl(node, src, pkgName, &res, &bodyRanges)
		case "method_declaration":
			extractMethodDecl(node, src, pkgName, &res, &bodyRanges)
		}
	}

	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	return res, nil
}

func extractPackageName(root *ts.Node, src []byte) string {
	count := root.ChildCount()
	for i := uint(0); i < count; i++ {
		child := root.Child(i)
		if child != nil && child.Kind() == "package_clause" {
			for j := uint(0); j < child.ChildCount(); j++ {
				gc := child.Child(j)
				if gc != nil && gc.Kind() == "package_identifier" {
					return gc.Utf8Text(src)
				}
			}
		}
	}
	return ""
}

func extractImports(decl *ts.Node, src []byte) []string {
	var imports []string
	walkAST(decl, func(n *ts.Node) {
		if n.Kind() == "import_spec" {
			if pathNode := n.ChildByFieldName("path"); pathNode != nil {
				raw := strings.Trim(pathNode.Utf8Text(src), "\"`")
				if raw != "" {
					imports = append(imports, raw)
				}
			}
		}
	})
	return imports
}

func extractTypeDecl(decl *ts.Node, src []byte, pkgName string, res *parser.ParseResult) {
	declDoc, declRat := parser.ExtractPrecedingComments(decl, src, isGoComment, cleanGoComment)
	var specs []*ts.Node
	walkAST(decl, func(n *ts.Node) {
		if n.Kind() == "type_spec" {
			specs = append(specs, n)
		}
	})

	for idx, spec := range specs {
		nameNode := spec.ChildByFieldName("name")
		typeNode := spec.ChildByFieldName("type")
		if nameNode == nil {
			continue
		}
		name := nameNode.Utf8Text(src)
		kind := domain.SymbolStruct
		if typeNode != nil && typeNode.Kind() == "interface_type" {
			kind = domain.SymbolInterface
		}

		doc, rat := parser.ExtractPrecedingComments(spec, src, isGoComment, cleanGoComment)
		if doc == "" && len(specs) == 1 && idx == 0 {
			doc, rat = declDoc, declRat
		}

		// For single-spec type declarations (`type Foo struct { ... }`), anchor
		// the symbol span on the enclosing type_declaration so Tier 1 snippets
		// preserve the leading `type ` keyword. Grouped `type (...)` blocks stay
		// scoped to each individual type_spec.
		spanNode := spec
		if len(specs) == 1 && idx == 0 {
			spanNode = decl
		}

		sig := buildTypeSignature(spec, typeNode, src)
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol:      buildSymbol(spanNode, src, kind, name, qualify(pkgName, name), sig, doc, rat),
			ParentIndex: -1,
		})

		if typeNode != nil {
			seen := map[string]bool{name: true}
			collectTypeRefs(typeNode, src, symIdx, seen, res)
		}
	}
}

func extractFuncDecl(node *ts.Node, src []byte, pkgName string, res *parser.ParseResult, bodyRanges *[][2]uint) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Utf8Text(src)
	body := node.ChildByFieldName("body")
	doc, rat := parser.ExtractPrecedingComments(node, src, isGoComment, cleanGoComment)
	if body != nil {
		bodyRat := parser.ExtractLeadingBodyComments(body, src, isGoComment, cleanGoComment)
		rat = parser.AppendRationale(rat, bodyRat)
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	sig := extractSignatureUpToBody(node, body, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, domain.SymbolFunction, name, qualify(pkgName, name), sig, doc, rat),
		ParentIndex: -1,
	})

	seenTypes := map[string]bool{}
	collectTypeRefs(node.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
	collectTypeRefs(node.ChildByFieldName("result"), src, symIdx, seenTypes, res)
	collectCalls(body, src, symIdx, res)
}

func extractMethodDecl(node *ts.Node, src []byte, pkgName string, res *parser.ParseResult, bodyRanges *[][2]uint) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Utf8Text(src)
	recvNode := node.ChildByFieldName("receiver")
	recvType := extractReceiverType(recvNode, src)
	body := node.ChildByFieldName("body")

	doc, rat := parser.ExtractPrecedingComments(node, src, isGoComment, cleanGoComment)
	if body != nil {
		bodyRat := parser.ExtractLeadingBodyComments(body, src, isGoComment, cleanGoComment)
		rat = parser.AppendRationale(rat, bodyRat)
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	qn := qualify(pkgName, name)
	if recvType != "" {
		qn = qualify(pkgName, recvType+"."+name)
	}
	sig := extractSignatureUpToBody(node, body, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, domain.SymbolMethod, name, qn, sig, doc, rat),
		ParentIndex: -1,
	})

	seenTypes := map[string]bool{}
	collectTypeRefs(recvNode, src, symIdx, seenTypes, res)
	collectTypeRefs(node.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
	collectTypeRefs(node.ChildByFieldName("result"), src, symIdx, seenTypes, res)
	collectCalls(body, src, symIdx, res)
}

func extractReceiverType(recv *ts.Node, src []byte) string {
	if recv == nil {
		return ""
	}
	var out string
	walkAST(recv, func(n *ts.Node) {
		if out == "" && n.Kind() == "type_identifier" {
			out = n.Utf8Text(src)
		}
	})
	return out
}

func buildSymbol(
	node *ts.Node,
	src []byte,
	kind domain.SymbolKind,
	name, qualifiedName, sig, doc, rationale string,
) domain.Symbol {
	startPos := node.StartPosition()
	endPos := node.EndPosition()
	raw := src[node.StartByte():node.EndByte()]
	return domain.Symbol{
		Kind:             kind,
		Name:             name,
		QualifiedName:    qualifiedName,
		Signature:        sig,
		DocComment:       doc,
		RationaleComment: rationale,
		StartLine:        int(startPos.Row) + 1,
		EndLine:          int(endPos.Row) + 1,
		StartByte:        int(node.StartByte()),
		EndByte:          int(node.EndByte()),
		ASTHash:          parser.ComputeASTHash(raw),
		TokenEstimate:    parser.EstimateTokens(string(raw)),
	}
}

func extractSignatureUpToBody(node, body *ts.Node, src []byte) string {
	end := node.EndByte()
	if body != nil && body.StartByte() > node.StartByte() {
		end = body.StartByte()
	}
	return strings.TrimSpace(string(src[node.StartByte():end]))
}

func buildTypeSignature(spec, typeNode *ts.Node, src []byte) string {
	if typeNode != nil {
		switch typeNode.Kind() {
		case "struct_type":
			return "type " + strings.TrimSpace(spec.ChildByFieldName("name").Utf8Text(src)) + " struct"
		case "interface_type":
			return "type " + strings.TrimSpace(spec.ChildByFieldName("name").Utf8Text(src)) + " interface"
		}
	}
	return "type " + strings.TrimSpace(spec.Utf8Text(src))
}

func collectCalls(body *ts.Node, src []byte, symIdx int, res *parser.ParseResult) {
	if body == nil {
		return
	}
	seen := map[string]bool{}
	walkAST(body, func(n *ts.Node) {
		if n.Kind() != "call_expression" {
			return
		}
		fn := n.ChildByFieldName("function")
		if fn == nil {
			return
		}
		target := strings.TrimSpace(fn.Utf8Text(src))
		if target == "" || isGoBuiltin(target) || seen[target] {
			return
		}
		seen[target] = true
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: symIdx,
			ToName:          target,
			Kind:            domain.EdgeCalls,
			Confidence:      1.0,
		})
	})
}

func collectTypeRefs(node *ts.Node, src []byte, symIdx int, seen map[string]bool, res *parser.ParseResult) {
	if node == nil {
		return
	}
	walkAST(node, func(n *ts.Node) {
		switch n.Kind() {
		case "qualified_type":
			name := strings.TrimSpace(n.Utf8Text(src))
			if name != "" && !seen[name] {
				seen[name] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: symIdx,
					ToName:          name,
					Kind:            domain.EdgeReferencesType,
					Confidence:      1.0,
				})
			}
		case "type_identifier":
			if parent := n.Parent(); parent != nil && parent.Kind() == "qualified_type" {
				return
			}
			name := strings.TrimSpace(n.Utf8Text(src))
			if name == "" || isGoBuiltin(name) || seen[name] {
				return
			}
			seen[name] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          name,
				Kind:            domain.EdgeReferencesType,
				Confidence:      1.0,
			})
		}
	})
}

func walkAST(node *ts.Node, visit func(*ts.Node)) {
	if node == nil {
		return
	}
	visit(node)
	count := node.ChildCount()
	for i := uint(0); i < count; i++ {
		walkAST(node.Child(i), visit)
	}
}

func isGoComment(kind string) bool {
	return kind == "comment"
}

func cleanGoComment(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "//") {
		return strings.TrimSpace(strings.TrimPrefix(s, "//"))
	}
	if strings.HasPrefix(s, "/*") && strings.HasSuffix(s, "*/") {
		inner := strings.TrimSuffix(strings.TrimPrefix(s, "/*"), "*/")
		lines := strings.Split(inner, "\n")
		for i, line := range lines {
			lines[i] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return s
}

func qualify(pkgName, name string) string {
	if pkgName == "" {
		return name
	}
	return pkgName + "." + name
}

func isGoBuiltin(name string) bool {
	switch name {
	case "any", "bool", "byte", "comparable", "complex64", "complex128",
		"error", "float32", "float64", "int", "int8", "int16", "int32", "int64",
		"rune", "string", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"append", "cap", "clear", "close", "complex", "copy", "delete", "imag",
		"len", "make", "max", "min", "new", "panic", "print", "println", "real", "recover":
		return true
	default:
		return false
	}
}
