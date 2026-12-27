// Package python implements the Tree-sitter LanguagePack for Python source files.
package python

import (
	"fmt"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_python "github.com/tree-sitter/tree-sitter-python/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts Python classes, methods, functions, docstrings, rationale
// comments, imports, call/type edges, and body-stripped skeletons.
type Pack struct {
	lang *ts.Language
}

// New constructs a Python LanguagePack backed by the official tree-sitter-python grammar.
func New() *Pack {
	return &Pack{lang: ts.NewLanguage(tree_sitter_python.Language())}
}

// Language returns domain.LangPython.
func (p *Pack) Language() domain.Language { return domain.LangPython }

// Extensions returns Python source extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".py"} }

// Parse extracts Python symbols, docstrings + rationale comments, imports,
// call/type-annotation edges, and an AST skeleton from src.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(p.lang); err != nil {
		return parser.ParseResult{}, fmt.Errorf("set python tree-sitter language: %w", err)
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{}, fmt.Errorf("tree-sitter failed to parse python source")
	}
	defer tree.Close()

	res := parser.ParseResult{Language: domain.LangPython}
	var bodyRanges [][2]uint

	walkBlock(tree.RootNode(), src, "", -1, &res, &bodyRanges)
	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "...")
	return res, nil
}

func walkBlock(
	container *ts.Node,
	src []byte,
	className string,
	parentIdx int,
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
		anchor := node
		if node.Kind() == "decorated_definition" {
			if def := node.ChildByFieldName("definition"); def != nil {
				node = def
			}
		}

		switch node.Kind() {
		case "import_statement":
			walkAll(node, func(n *ts.Node) {
				if n.Kind() == "dotted_name" {
					res.Imports = append(res.Imports, strings.TrimSpace(n.Utf8Text(src)))
				}
			})
		case "import_from_statement":
			if mod := node.ChildByFieldName("module_name"); mod != nil {
				res.Imports = append(res.Imports, strings.TrimSpace(mod.Utf8Text(src)))
			}
		case "class_definition":
			extractClass(node, anchor, src, parentIdx, res, bodyRanges)
		case "function_definition":
			extractFunction(node, anchor, src, className, parentIdx, res, bodyRanges)
		}
	}
}

func extractClass(
	node, anchor *ts.Node,
	src []byte,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	body := node.ChildByFieldName("body")

	doc, rat := parser.ExtractPrecedingComments(anchor, src, isPyComment, cleanPyComment)
	docstring, bodyRat := extractDocstringAndRationale(body, src)
	if docstring != "" {
		doc = parser.AppendRationale(docstring, doc)
	}
	rat = parser.AppendRationale(rat, bodyRat)

	sig := firstLine(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, domain.SymbolClass, name, name, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if supers := node.ChildByFieldName("superclasses"); supers != nil {
		collectPyTypeRefs(supers, src, symIdx, map[string]bool{name: true}, res)
	}
	if body != nil {
		walkBlock(body, src, name, symIdx, res, bodyRanges)
	}
}

func extractFunction(
	node, anchor *ts.Node,
	src []byte,
	className string,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	body := node.ChildByFieldName("body")

	doc, rat := parser.ExtractPrecedingComments(anchor, src, isPyComment, cleanPyComment)
	docstring, bodyRat := extractDocstringAndRationale(body, src)
	if docstring != "" {
		doc = parser.AppendRationale(docstring, doc)
	}
	rat = parser.AppendRationale(rat, bodyRat)

	if body != nil {
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	kind := domain.SymbolFunction
	qn := name
	if className != "" {
		kind = domain.SymbolMethod
		qn = className + "." + name
	}

	sig := firstLine(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	seenTypes := map[string]bool{}
	collectPyTypeRefs(node.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
	collectPyTypeRefs(node.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
	collectPyCalls(body, src, symIdx, res)
}

// extractDocstringAndRationale inspects the opening children of a Python block,
// extracting a leading string-literal docstring plus any immediate rationale
// `#` comments placed before the first executable statement.
func extractDocstringAndRationale(body *ts.Node, src []byte) (docstring string, rationale string) {
	if body == nil {
		return "", ""
	}
	var ratLines []string
	for i := uint(0); i < body.ChildCount(); i++ {
		ch := body.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		if isPyComment(ch.Kind()) {
			if c := cleanPyComment(ch.Utf8Text(src)); c != "" {
				ratLines = append(ratLines, c)
			}
			continue
		}
		if docstring == "" && ch.Kind() == "expression_statement" && ch.ChildCount() > 0 {
			first := ch.Child(0)
			if first != nil && first.Kind() == "string" {
				docstring = cleanPyDocstring(first.Utf8Text(src))
				continue
			}
		}
		break
	}
	return docstring, strings.Join(ratLines, "\n")
}

func collectPyCalls(body *ts.Node, src []byte, symIdx int, res *parser.ParseResult) {
	if body == nil {
		return
	}
	seen := map[string]bool{}
	walkAll(body, func(n *ts.Node) {
		if n.Kind() != "call" {
			return
		}
		fn := n.ChildByFieldName("function")
		if fn == nil {
			return
		}
		target := strings.TrimSpace(fn.Utf8Text(src))
		if target == "" || strings.Contains(target, "\n") || len(target) > 60 || isPyBuiltin(target) || seen[target] {
			return
		}
		seen[target] = true
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: symIdx,
			ToName:          target,
			Kind:            domain.EdgeCalls,
			Confidence:      0.9,
		})
	})
}

func collectPyTypeRefs(node *ts.Node, src []byte, symIdx int, seen map[string]bool, res *parser.ParseResult) {
	if node == nil {
		return
	}
	walkAll(node, func(n *ts.Node) {
		if n.Kind() != "type" {
			return
		}
		walkAll(n, func(inner *ts.Node) {
			if inner.Kind() != "identifier" {
				return
			}
			name := strings.TrimSpace(inner.Utf8Text(src))
			if name == "" || isPyBuiltin(name) || seen[name] {
				return
			}
			seen[name] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          name,
				Kind:            domain.EdgeReferencesType,
				Confidence:      0.95,
			})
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

func firstLine(node *ts.Node, src []byte) string {
	text := string(src[node.StartByte():node.EndByte()])
	if idx := strings.IndexByte(text, '\n'); idx > 0 {
		text = text[:idx]
	}
	return strings.TrimSpace(text)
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

func isPyComment(kind string) bool { return kind == "comment" }

func cleanPyComment(raw string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
}

func cleanPyDocstring(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{`r"""`, `u"""`, `"""`, `r'''`, `u'''`, `'''`, `"`, `'`} {
		if strings.HasPrefix(s, prefix) {
			quote := prefix
			if len(prefix) == 4 {
				quote = prefix[1:]
			}
			if strings.HasSuffix(s, quote) && len(s) >= len(prefix)+len(quote) {
				return strings.TrimSpace(s[len(prefix) : len(s)-len(quote)])
			}
		}
	}
	return s
}

func isPyBuiltin(name string) bool {
	switch name {
	case "None", "str", "int", "float", "bool", "bytes", "list", "dict", "set", "tuple",
		"Any", "Optional", "List", "Dict", "Set", "Tuple", "Union", "Callable",
		"len", "print", "range", "enumerate", "isinstance", "super":
		return true
	default:
		return false
	}
}
