// Package typescript implements the Tree-sitter LanguagePack for TypeScript and
// JavaScript source files (including TSX/JSX).
package typescript

import (
	"fmt"
	"path/filepath"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts TypeScript/JavaScript interfaces, classes, methods, functions,
// doc/rationale comments, imports, call/type edges, and skeletons.
type Pack struct {
	tsLang  *ts.Language
	tsxLang *ts.Language
}

// New constructs a TypeScript/JavaScript LanguagePack backed by the official
// tree-sitter-typescript and tree-sitter-tsx grammars.
func New() *Pack {
	return &Pack{
		tsLang:  ts.NewLanguage(tree_sitter_typescript.LanguageTypescript()),
		tsxLang: ts.NewLanguage(tree_sitter_typescript.LanguageTSX()),
	}
}

// Language returns domain.LangTypeScript.
func (p *Pack) Language() domain.Language { return domain.LangTypeScript }

// Extensions returns TypeScript and JavaScript extensions handled by this pack.
func (p *Pack) Extensions() []string {
	return []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"}
}

// Parse extracts TS/JS symbols, comments, imports, edges, and a body-stripped skeleton.
func (p *Pack) Parse(relPath string, src []byte) (parser.ParseResult, error) {
	lang := p.tsLang
	ext := strings.ToLower(filepath.Ext(relPath))
	if ext == ".tsx" || ext == ".jsx" {
		lang = p.tsxLang
	}

	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(lang); err != nil {
		return parser.ParseResult{}, fmt.Errorf("set typescript tree-sitter language: %w", err)
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{}, fmt.Errorf("tree-sitter failed to parse typescript source")
	}
	defer tree.Close()

	res := parser.ParseResult{Language: domain.LangTypeScript}
	var bodyRanges [][2]uint

	walkDecls(tree.RootNode(), src, "", -1, &res, &bodyRanges)
	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	return res, nil
}

func walkDecls(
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
		commentAnchor := node
		if node.Kind() == "export_statement" {
			if decl := node.ChildByFieldName("declaration"); decl != nil {
				node = decl
			}
		}

		switch node.Kind() {
		case "import_statement":
			if srcNode := node.ChildByFieldName("source"); srcNode != nil {
				imp := strings.Trim(strings.TrimSpace(srcNode.Utf8Text(src)), `"'`)
				if imp != "" {
					res.Imports = append(res.Imports, imp)
				}
			}
		case "interface_declaration":
			extractInterfaceOrType(node, commentAnchor, src, domain.SymbolInterface, res)
		case "type_alias_declaration":
			extractInterfaceOrType(node, commentAnchor, src, domain.SymbolStruct, res)
		case "class_declaration":
			extractClass(node, commentAnchor, src, parentIdx, res, bodyRanges)
		case "function_declaration":
			extractFunc(node, commentAnchor, src, className, parentIdx, domain.SymbolFunction, res, bodyRanges)
		case "method_definition":
			extractFunc(node, commentAnchor, src, className, parentIdx, domain.SymbolMethod, res, bodyRanges)
		case "lexical_declaration", "variable_declaration":
			extractArrowFunctions(node, commentAnchor, src, parentIdx, res, bodyRanges)
			collectCallbackBodyRanges(node, bodyRanges)
		case "expression_statement":
			// Browser scripts frequently wrap module internals inside an IIFE:
			// `(function (global, document) { ... })(window, document);`.
			// Descending into the IIFE body makes those functions and comments visible.
			if iifeBody := findIIFEBody(node); iifeBody != nil {
				walkDecls(iifeBody, src, className, parentIdx, res, bodyRanges)
				continue
			}
			extractGlobalExport(node, commentAnchor, src, parentIdx, res, bodyRanges)
			collectCallbackBodyRanges(node, bodyRanges)
		}
	}
}

func extractInterfaceOrType(node, anchor *ts.Node, src []byte, kind domain.SymbolKind, res *parser.ParseResult) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
	sig := firstLine(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, name, sig, doc, rat),
		ParentIndex: -1,
	})
	collectTSTypeRefs(node, src, symIdx, map[string]bool{name: true}, res)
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
	doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
	sig := firstLine(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, domain.SymbolClass, name, name, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if body := node.ChildByFieldName("body"); body != nil {
		walkDecls(body, src, name, symIdx, res, bodyRanges)
	}
}

func extractFunc(
	node, anchor *ts.Node,
	src []byte,
	className string,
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
	body := node.ChildByFieldName("body")

	doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
	if body != nil {
		bodyRat := parser.ExtractLeadingBodyComments(body, src, isTSComment, cleanTSComment)
		rat = parser.AppendRationale(rat, bodyRat)
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	qn := name
	if className != "" {
		qn = className + "." + name
	}
	sig := sigUpToBody(node, body, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	seenTypes := map[string]bool{}
	collectTSTypeRefs(node.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
	collectTSTypeRefs(node.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
	collectTSCalls(body, src, symIdx, res)
}

func extractArrowFunctions(
	decl, anchor *ts.Node,
	src []byte,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	walkAll(decl, func(n *ts.Node) {
		if n.Kind() != "variable_declarator" {
			return
		}
		nameNode := n.ChildByFieldName("name")
		valNode := n.ChildByFieldName("value")
		if nameNode == nil || valNode == nil {
			return
		}
		if valNode.Kind() != "arrow_function" && valNode.Kind() != "function_expression" {
			return
		}
		name := strings.TrimSpace(nameNode.Utf8Text(src))
		body := valNode.ChildByFieldName("body")
		doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
		if body != nil && body.Kind() == "statement_block" {
			bodyRat := parser.ExtractLeadingBodyComments(body, src, isTSComment, cleanTSComment)
			rat = parser.AppendRationale(rat, bodyRat)
			*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
		}
		sig := sigUpToBody(n, body, src)
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol:      buildSymbol(n, src, domain.SymbolFunction, name, name, sig, doc, rat),
			ParentIndex: parentIdx,
		})
		seenTypes := map[string]bool{}
		collectTSTypeRefs(valNode.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
		collectTSTypeRefs(valNode.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
		collectTSCalls(body, src, symIdx, res)
	})
}

func collectTSCalls(body *ts.Node, src []byte, symIdx int, res *parser.ParseResult) {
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
		if target == "" || strings.Contains(target, "\n") || len(target) > 60 || seen[target] {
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

func collectTSTypeRefs(node *ts.Node, src []byte, symIdx int, seen map[string]bool, res *parser.ParseResult) {
	if node == nil {
		return
	}
	walkAll(node, func(n *ts.Node) {
		if n.Kind() != "type_identifier" {
			return
		}
		name := strings.TrimSpace(n.Utf8Text(src))
		if name == "" || isTSBuiltin(name) || seen[name] {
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

func firstLine(node *ts.Node, src []byte) string {
	text := string(src[node.StartByte():node.EndByte()])
	if idx := strings.IndexByte(text, '\n'); idx > 0 {
		text = text[:idx]
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "{"))
}

func sigUpToBody(node, body *ts.Node, src []byte) string {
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

// extractGlobalExport indexes classic browser IIFE and CommonJS namespace
// exports such as `global.RepertorioDetails = { savePending: function () {} }`
// and `window.App.helper = () => {}` so exported methods and callers link in
// the AST graph instead of disappearing inside anonymous expression statements.
func extractGlobalExport(
	exprStmt, anchor *ts.Node,
	src []byte,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	var assign *ts.Node
	for i := uint(0); i < exprStmt.ChildCount(); i++ {
		ch := exprStmt.Child(i)
		if ch != nil && ch.Kind() == "assignment_expression" {
			assign = ch
			break
		}
	}
	if assign == nil {
		return
	}
	left := assign.ChildByFieldName("left")
	right := assign.ChildByFieldName("right")
	if left == nil || right == nil {
		return
	}
	leftText := strings.TrimSpace(left.Utf8Text(src))
	ns, isGlobal := stripGlobalExportRoot(leftText)
	if !isGlobal || ns == "" {
		return
	}

	switch right.Kind() {
	case "object":
		doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
		sig := firstLine(assign, src)
		modName := lastDotSegment(ns)
		modIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol:      buildSymbol(assign, src, domain.SymbolModule, modName, ns, sig, doc, rat),
			ParentIndex: parentIdx,
		})

		for i := uint(0); i < right.ChildCount(); i++ {
			prop := right.Child(i)
			if prop == nil {
				continue
			}
			switch prop.Kind() {
			case "pair":
				keyNode := prop.ChildByFieldName("key")
				valNode := prop.ChildByFieldName("value")
				if keyNode == nil || valNode == nil {
					continue
				}
				propName := strings.Trim(strings.TrimSpace(keyNode.Utf8Text(src)), `"'`)
				if propName == "" {
					continue
				}
				if valNode.Kind() == "function_expression" || valNode.Kind() == "arrow_function" {
					body := valNode.ChildByFieldName("body")
					pDoc, pRat := parser.ExtractPrecedingComments(prop, src, isTSComment, cleanTSComment)
					if body != nil && body.Kind() == "statement_block" {
						bodyRat := parser.ExtractLeadingBodyComments(body, src, isTSComment, cleanTSComment)
						pRat = parser.AppendRationale(pRat, bodyRat)
						*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
					}
					pSig := sigUpToBody(prop, body, src)
					symIdx := len(res.Symbols)
					res.Symbols = append(res.Symbols, parser.ParsedSymbol{
						Symbol:      buildSymbol(prop, src, domain.SymbolMethod, propName, ns+"."+propName, pSig, pDoc, pRat),
						ParentIndex: modIdx,
					})
					seenTypes := map[string]bool{}
					collectTSTypeRefs(valNode.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
					collectTSTypeRefs(valNode.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
					collectTSCalls(body, src, symIdx, res)
				} else if valNode.Kind() == "identifier" {
					target := strings.TrimSpace(valNode.Utf8Text(src))
					if target != "" {
						res.Edges = append(res.Edges, parser.RawEdge{
							FromSymbolIndex: modIdx,
							ToName:          target,
							Kind:            domain.EdgeCalls,
							Confidence:      0.9,
						})
					}
				}
			case "method_definition":
				extractFunc(prop, prop, src, ns, modIdx, domain.SymbolMethod, res, bodyRanges)
			case "shorthand_property_identifier":
				target := strings.TrimSpace(prop.Utf8Text(src))
				if target != "" {
					res.Edges = append(res.Edges, parser.RawEdge{
						FromSymbolIndex: modIdx,
						ToName:          target,
						Kind:            domain.EdgeCalls,
						Confidence:      0.9,
					})
				}
			}
		}

	case "function_expression", "arrow_function":
		body := right.ChildByFieldName("body")
		doc, rat := parser.ExtractPrecedingComments(anchor, src, isTSComment, cleanTSComment)
		if body != nil && body.Kind() == "statement_block" {
			bodyRat := parser.ExtractLeadingBodyComments(body, src, isTSComment, cleanTSComment)
			rat = parser.AppendRationale(rat, bodyRat)
			*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
		}
		sig := sigUpToBody(assign, body, src)
		name := lastDotSegment(ns)
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol:      buildSymbol(assign, src, domain.SymbolMethod, name, ns, sig, doc, rat),
			ParentIndex: parentIdx,
		})
		seenTypes := map[string]bool{}
		collectTSTypeRefs(right.ChildByFieldName("parameters"), src, symIdx, seenTypes, res)
		collectTSTypeRefs(right.ChildByFieldName("return_type"), src, symIdx, seenTypes, res)
		collectTSCalls(body, src, symIdx, res)
	}
}

func stripGlobalExportRoot(left string) (string, bool) {
	for _, prefix := range []string{"global.", "window.", "self.", "globalThis.", "module.exports.", "exports."} {
		if strings.HasPrefix(left, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(left, prefix))
			if rest != "" {
				return rest, true
			}
		}
	}
	if left == "module.exports" {
		return "exports", true
	}
	return "", false
}

func lastDotSegment(s string) string {
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

// collectCallbackBodyRanges strips anonymous function/arrow callback blocks inside
// top-level wiring statements (such as addEventListener, bindForm, or .then) so
// browser IIFE skeletons stay compact instead of emitting raw event handler bodies.
func collectCallbackBodyRanges(node *ts.Node, bodyRanges *[][2]uint) {
	walkAll(node, func(n *ts.Node) {
		if n.Kind() != "function_expression" && n.Kind() != "arrow_function" {
			return
		}
		body := n.ChildByFieldName("body")
		if body != nil && body.Kind() == "statement_block" {
			*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
		}
	})
}

func findIIFEBody(exprStmt *ts.Node) *ts.Node {
	if exprStmt == nil || exprStmt.ChildCount() == 0 {
		return nil
	}
	var call *ts.Node
	for i := uint(0); i < exprStmt.ChildCount(); i++ {
		ch := exprStmt.Child(i)
		if ch != nil && ch.Kind() == "call_expression" {
			call = ch
			break
		}
	}
	if call == nil {
		return nil
	}
	fn := call.ChildByFieldName("function")
	for fn != nil && fn.Kind() == "parenthesized_expression" {
		var inner *ts.Node
		for i := uint(0); i < fn.ChildCount(); i++ {
			ch := fn.Child(i)
			if ch != nil && ch.IsNamed() {
				inner = ch
				break
			}
		}
		fn = inner
	}
	if fn == nil {
		return nil
	}
	if fn.Kind() != "function_expression" && fn.Kind() != "arrow_function" {
		return nil
	}
	body := fn.ChildByFieldName("body")
	if body != nil && body.Kind() == "statement_block" {
		return body
	}
	return nil
}

func isTSComment(kind string) bool { return kind == "comment" }

func cleanTSComment(raw string) string {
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

func isTSBuiltin(name string) bool {
	switch name {
	case "Promise", "Array", "Record", "Partial", "Required", "Readonly", "Pick", "Omit",
		"Map", "Set", "Date", "Error", "RegExp", "Function", "Object", "String", "Number", "Boolean":
		return true
	default:
		return false
	}
}
