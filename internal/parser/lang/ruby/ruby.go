// Package ruby implements the Tree-sitter LanguagePack for Ruby source files.
package ruby

import (
	"fmt"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_ruby "github.com/tree-sitter/tree-sitter-ruby/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts Ruby modules, classes, instance/singleton methods, comments,
// require statements, call/constant edges, and AST skeletons.
type Pack struct {
	lang *ts.Language
}

// New constructs a Ruby LanguagePack backed by the official tree-sitter-ruby grammar.
func New() *Pack {
	return &Pack{lang: ts.NewLanguage(tree_sitter_ruby.Language())}
}

// Language returns domain.LangRuby.
func (p *Pack) Language() domain.Language { return domain.LangRuby }

// Extensions returns Ruby file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".rb", ".rake"} }

// Parse extracts module/class-qualified symbols, preceding doc comments and in-body
// rationale comments, call/constant reference edges, requires, and a body-stripped skeleton.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(p.lang); err != nil {
		return parser.ParseResult{}, fmt.Errorf("set ruby tree-sitter language: %w", err)
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{}, fmt.Errorf("tree-sitter failed to parse ruby source")
	}
	defer tree.Close()

	res := parser.ParseResult{
		Language: domain.LangRuby,
	}
	var bodyRanges [][2]uint

	walkScope(tree.RootNode(), src, nil, -1, &res, &bodyRanges)
	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "# ...")
	return res, nil
}

func walkScope(
	container *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	if container == nil {
		return
	}
	count := container.ChildCount()
	for i := uint(0); i < count; i++ {
		node := container.Child(i)
		if node == nil {
			continue
		}
		switch node.Kind() {
		case "call":
			if imp, ok := extractRequire(node, src); ok {
				res.Imports = append(res.Imports, imp)
			}
		case "module":
			handleModuleOrClass(node, src, namespace, parentIdx, domain.SymbolModule, res, bodyRanges)
		case "class":
			handleModuleOrClass(node, src, namespace, parentIdx, domain.SymbolClass, res, bodyRanges)
		case "method":
			handleMethod(node, src, namespace, parentIdx, false, res, bodyRanges)
		case "singleton_method":
			handleMethod(node, src, namespace, parentIdx, true, res, bodyRanges)
		}
	}
}

func handleModuleOrClass(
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

	doc, rat := extractRubyPrecedingComments(node, src)
	sig := firstLineOf(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, kind, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if super := node.ChildByFieldName("superclass"); super != nil {
		superName := strings.TrimSpace(strings.TrimPrefix(super.Utf8Text(src), "<"))
		if superName != "" {
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          superName,
				Kind:            domain.EdgeReferencesType,
				Confidence:      1.0,
			})
		}
	}

	if body := node.ChildByFieldName("body"); body != nil {
		walkScope(body, src, nextNS, symIdx, res, bodyRanges)
	}
}

func handleMethod(
	node *ts.Node,
	src []byte,
	namespace []string,
	parentIdx int,
	isSingleton bool,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Utf8Text(src))
	body := node.ChildByFieldName("body")

	doc, rat := extractRubyPrecedingComments(node, src)
	if body != nil {
		// In tree-sitter-ruby, a comment on the first line inside `def` may attach
		// either immediately before `body_statement` (as a child of `method`) or as
		// the first named child of `body_statement`.
		preBodyRat := extractCommentsBeforeBody(node, body, src)
		bodyRat := parser.ExtractLeadingBodyComments(body, src, isRubyComment, cleanRubyComment)
		rat = parser.AppendRationale(rat, parser.AppendRationale(preBodyRat, bodyRat))
		*bodyRanges = append(*bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
	}

	qn := name
	if len(namespace) > 0 {
		sep := "#"
		if isSingleton {
			sep = "."
		}
		qn = strings.Join(namespace, "::") + sep + name
	}

	sig := firstLineOf(node, src)
	symIdx := len(res.Symbols)
	res.Symbols = append(res.Symbols, parser.ParsedSymbol{
		Symbol:      buildSymbol(node, src, domain.SymbolMethod, name, qn, sig, doc, rat),
		ParentIndex: parentIdx,
	})

	if body != nil {
		collectRubyBodyEdges(body, src, symIdx, res)
	}
}

func collectRubyBodyEdges(body *ts.Node, src []byte, symIdx int, res *parser.ParseResult) {
	seenCalls := map[string]bool{}
	seenConsts := map[string]bool{}

	walkAll(body, func(n *ts.Node) {
		switch n.Kind() {
		case "call":
			methodNode := n.ChildByFieldName("method")
			if methodNode == nil {
				return
			}
			methodName := strings.TrimSpace(methodNode.Utf8Text(src))
			if methodName == "" || isRubyNoiseCall(methodName) {
				return
			}
			target := methodName
			if recv := n.ChildByFieldName("receiver"); recv != nil {
				rText := strings.TrimSpace(recv.Utf8Text(src))
				if rText != "" && rText != "self" && !strings.Contains(rText, "\n") && len(rText) < 60 {
					target = rText + "." + methodName
				}
			}
			if !seenCalls[target] {
				seenCalls[target] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: symIdx,
					ToName:          target,
					Kind:            domain.EdgeCalls,
					Confidence:      0.9,
				})
			}
		case "scope_resolution":
			constName := strings.TrimSpace(n.Utf8Text(src))
			if constName != "" && !seenConsts[constName] {
				seenConsts[constName] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: symIdx,
					ToName:          constName,
					Kind:            domain.EdgeReferencesType,
					Confidence:      0.9,
				})
			}
		case "constant":
			if parent := n.Parent(); parent != nil && parent.Kind() == "scope_resolution" {
				return
			}
			constName := strings.TrimSpace(n.Utf8Text(src))
			if constName != "" && !seenConsts[constName] {
				seenConsts[constName] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: symIdx,
					ToName:          constName,
					Kind:            domain.EdgeReferencesType,
					Confidence:      0.9,
				})
			}
		}
	})
}

func extractRequire(call *ts.Node, src []byte) (string, bool) {
	methodNode := call.ChildByFieldName("method")
	if methodNode == nil {
		return "", false
	}
	methodName := methodNode.Utf8Text(src)
	if methodName != "require" && methodName != "require_relative" {
		return "", false
	}
	args := call.ChildByFieldName("arguments")
	if args == nil {
		return "", false
	}
	var target string
	walkAll(args, func(n *ts.Node) {
		if target == "" && n.Kind() == "string_content" {
			target = strings.TrimSpace(n.Utf8Text(src))
		}
	})
	return target, target != ""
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

func firstLineOf(node *ts.Node, src []byte) string {
	text := string(src[node.StartByte():node.EndByte()])
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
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

func isRubyComment(kind string) bool {
	return kind == "comment"
}

// extractRubyPrecedingComments resolves comments immediately above a Ruby
// declaration. In tree-sitter-ruby, a comment directly above the first member
// of a class or module often attaches as a sibling of body_statement rather than
// inside body_statement itself.
func extractRubyPrecedingComments(node *ts.Node, src []byte) (string, string) {
	doc, rat := parser.ExtractPrecedingComments(node, src, isRubyComment, cleanRubyComment)
	if doc != "" || rat != "" {
		return doc, rat
	}
	parent := node.Parent()
	if parent != nil && parent.Kind() == "body_statement" && isFirstNamedChild(parent, node) {
		return parser.ExtractPrecedingComments(parent, src, isRubyComment, cleanRubyComment)
	}
	return "", ""
}

func isFirstNamedChild(parent, target *ts.Node) bool {
	for i := uint(0); i < parent.ChildCount(); i++ {
		ch := parent.Child(i)
		if ch != nil && ch.IsNamed() {
			return ch.StartByte() == target.StartByte() && ch.EndByte() == target.EndByte()
		}
	}
	return false
}

func extractCommentsBeforeBody(methodNode, body *ts.Node, src []byte) string {
	var lines []string
	for i := uint(0); i < methodNode.ChildCount(); i++ {
		ch := methodNode.Child(i)
		if ch == nil {
			continue
		}
		if ch.StartByte() >= body.StartByte() {
			break
		}
		if isRubyComment(ch.Kind()) {
			if cleaned := cleanRubyComment(ch.Utf8Text(src)); cleaned != "" {
				lines = append(lines, cleaned)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func cleanRubyComment(raw string) string {
	s := strings.TrimSpace(raw)
	return strings.TrimSpace(strings.TrimPrefix(s, "#"))
}

func isRubyNoiseCall(name string) bool {
	switch name {
	case "puts", "print", "p", "raise", "fail", "require", "require_relative",
		"attr_reader", "attr_writer", "attr_accessor", "private", "protected", "public",
		"strip", "to_s", "to_i", "to_h", "to_a", "nil?", "empty?", "blank?", "present?",
		"map", "each", "select", "reject", "compact", "freeze", "dup":
		return true
	default:
		return false
	}
}
