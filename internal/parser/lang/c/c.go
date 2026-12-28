// Package cpack implements a Tree-sitter LanguagePack for C, C headers, and
// C-compatible Objective-C files (.c, .h, .m), extracting functions, header
// prototypes, structs/enums/typedefs, documented #define constants, #include
// imports, call/type edges, doc/rationale comments, and compact skeletons.
package cpack

import (
	"path"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_c "github.com/tree-sitter/tree-sitter-c/bindings/go"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// Pack extracts C/header/Objective-C declarations, comments, imports, edges,
// and body-stripped skeletons via tree-sitter-c.
type Pack struct {
	lang *ts.Language
}

// New constructs a C/Objective-C LanguagePack.
func New() *Pack {
	return &Pack{lang: ts.NewLanguage(tree_sitter_c.Language())}
}

// Language returns domain.LangC.
func (p *Pack) Language() domain.Language { return domain.LangC }

// Extensions returns C, header, and Objective-C extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".c", ".h", ".m"} }

// Parse extracts C symbols, header prototypes, #includes, call/type edges, and
// a body-collapsed skeleton from src.
func (p *Pack) Parse(relPath string, src []byte) (parser.ParseResult, error) {
	tp := ts.NewParser()
	defer tp.Close()
	if err := tp.SetLanguage(p.lang); err != nil {
		return parser.ParseResult{}, err
	}

	tree := tp.Parse(src, nil)
	if tree == nil {
		return parser.ParseResult{Language: domain.LangC}, nil
	}
	defer tree.Close()

	res := parser.ParseResult{Language: domain.LangC}
	isHeader := strings.EqualFold(path.Ext(relPath), ".h")
	var bodyRanges [][2]uint
	seenImports := make(map[string]bool)

	root := tree.RootNode()
	var walk func(node *ts.Node)
	walk = func(node *ts.Node) {
		if node == nil {
			return
		}
		switch node.Kind() {
		case "preproc_include":
			if pNode := node.ChildByFieldName("path"); pNode != nil {
				inc := strings.Trim(strings.TrimSpace(pNode.Utf8Text(src)), `"<>`)
				if inc != "" && !seenImports[inc] {
					seenImports[inc] = true
					res.Imports = append(res.Imports, inc)
				}
			}
			return

		case "function_definition":
			name := extractFunctionDeclaratorName(node.ChildByFieldName("declarator"), src)
			if name == "" {
				return
			}
			body := node.ChildByFieldName("body")
			sig := extractSignatureBeforeBody(node, body, src)
			doc, rat := parser.ExtractPrecedingComments(node, src, isCComment, cleanCComment)
			if body != nil {
				rat = parser.AppendRationale(rat, parser.ExtractLeadingBodyComments(body, src, isCComment, cleanCComment))
				bodyRanges = append(bodyRanges, [2]uint{body.StartByte(), body.EndByte()})
			}
			symIdx := len(res.Symbols)
			res.Symbols = append(res.Symbols, parser.ParsedSymbol{
				Symbol: domain.Symbol{
					Kind:             domain.SymbolFunction,
					Name:             name,
					QualifiedName:    name,
					Signature:        sig,
					DocComment:       doc,
					RationaleComment: rat,
					StartLine:        int(node.StartPosition().Row) + 1,
					EndLine:          int(node.EndPosition().Row) + 1,
					StartByte:        int(node.StartByte()),
					EndByte:          int(node.EndByte()),
					ASTHash:          parser.ComputeASTHash(src[node.StartByte():node.EndByte()]),
					TokenEstimate:    parser.EstimateTokens(node.Utf8Text(src)),
				},
				ParentIndex: -1,
			})
			collectCEdges(node, src, symIdx, &res.Edges)
			return

		case "declaration":
			// Extract exported function prototypes from .h header files so FFI
			// headers like nfse.h and internal C interfaces (server.h, agent.h)
			// are searchable and linkable across languages.
			if isHeader {
				if decl := findFunctionDeclarator(node); decl != nil {
					name := extractFunctionDeclaratorName(decl, src)
					if name != "" {
						doc, rat := parser.ExtractPrecedingComments(node, src, isCComment, cleanCComment)
						sig := collapseWhitespace(node.Utf8Text(src))
						symIdx := len(res.Symbols)
						res.Symbols = append(res.Symbols, parser.ParsedSymbol{
							Symbol: domain.Symbol{
								Kind:             domain.SymbolFunction,
								Name:             name,
								QualifiedName:    name,
								Signature:        sig,
								DocComment:       doc,
								RationaleComment: rat,
								StartLine:        int(node.StartPosition().Row) + 1,
								EndLine:          int(node.EndPosition().Row) + 1,
								StartByte:        int(node.StartByte()),
								EndByte:          int(node.EndByte()),
								ASTHash:          parser.ComputeASTHash(src[node.StartByte():node.EndByte()]),
								TokenEstimate:    parser.EstimateTokens(sig),
							},
							ParentIndex: -1,
						})
						collectCEdges(node, src, symIdx, &res.Edges)
						return
					}
				}
			}

		case "type_definition":
			name := extractTypedefName(node, src)
			if name != "" {
				doc, rat := parser.ExtractPrecedingComments(node, src, isCComment, cleanCComment)
				rawText := strings.TrimSpace(node.Utf8Text(src))
				sig := firstLine(rawText)
				symIdx := len(res.Symbols)
				res.Symbols = append(res.Symbols, parser.ParsedSymbol{
					Symbol: domain.Symbol{
						Kind:             domain.SymbolStruct,
						Name:             name,
						QualifiedName:    name,
						Signature:        sig,
						DocComment:       doc,
						RationaleComment: rat,
						StartLine:        int(node.StartPosition().Row) + 1,
						EndLine:          int(node.EndPosition().Row) + 1,
						StartByte:        int(node.StartByte()),
						EndByte:          int(node.EndByte()),
						ASTHash:          parser.ComputeASTHash(src[node.StartByte():node.EndByte()]),
						TokenEstimate:    parser.EstimateTokens(rawText),
					},
					ParentIndex: -1,
				})
				collectCEdges(node, src, symIdx, &res.Edges)
				return
			}

		case "struct_specifier", "enum_specifier":
			// Only emit standalone top-level struct/enum definitions (those with a body).
			if node.ChildByFieldName("body") != nil {
				if nameNode := node.ChildByFieldName("name"); nameNode != nil {
					name := strings.TrimSpace(nameNode.Utf8Text(src))
					if name != "" {
						target := node
						if parent := node.Parent(); parent != nil && parent.Kind() == "declaration" {
							target = parent
						}
						doc, rat := parser.ExtractPrecedingComments(target, src, isCComment, cleanCComment)
						rawText := strings.TrimSpace(target.Utf8Text(src))
						symIdx := len(res.Symbols)
						res.Symbols = append(res.Symbols, parser.ParsedSymbol{
							Symbol: domain.Symbol{
								Kind:             domain.SymbolStruct,
								Name:             name,
								QualifiedName:    name,
								Signature:        firstLine(rawText),
								DocComment:       doc,
								RationaleComment: rat,
								StartLine:        int(target.StartPosition().Row) + 1,
								EndLine:          int(target.EndPosition().Row) + 1,
								StartByte:        int(target.StartByte()),
								EndByte:          int(target.EndByte()),
								ASTHash:          parser.ComputeASTHash(src[target.StartByte():target.EndByte()]),
								TokenEstimate:    parser.EstimateTokens(rawText),
							},
							ParentIndex: -1,
						})
						collectCEdges(target, src, symIdx, &res.Edges)
						return
					}
				}
			}

		case "preproc_def":
			// Index documented #define constants in headers (e.g. NFSE_ERR_* codes)
			// while skipping include guards like `#define NFSE_H`.
			if isHeader {
				if nameNode := node.ChildByFieldName("name"); nameNode != nil {
					valNode := node.ChildByFieldName("value")
					name := strings.TrimSpace(nameNode.Utf8Text(src))
					if name != "" && valNode != nil {
						doc, rat := parser.ExtractPrecedingComments(node, src, isCComment, cleanCComment)
						if doc != "" || strings.Contains(name, "_") {
							sig := collapseWhitespace(node.Utf8Text(src))
							res.Symbols = append(res.Symbols, parser.ParsedSymbol{
								Symbol: domain.Symbol{
									Kind:             domain.SymbolStruct,
									Name:             name,
									QualifiedName:    name,
									Signature:        sig,
									DocComment:       doc,
									RationaleComment: rat,
									StartLine:        int(node.StartPosition().Row) + 1,
									EndLine:          int(node.EndPosition().Row) + 1,
									StartByte:        int(node.StartByte()),
									EndByte:          int(node.EndByte()),
									ASTHash:          parser.ComputeASTHash(src[node.StartByte():node.EndByte()]),
									TokenEstimate:    parser.EstimateTokens(sig),
								},
								ParentIndex: -1,
							})
						}
					}
				}
				return
			}
		}

		for i := uint(0); i < node.ChildCount(); i++ {
			walk(node.Child(i))
		}
	}
	walk(root)

	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	return res, nil
}

func extractFunctionDeclaratorName(node *ts.Node, src []byte) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier":
		return strings.TrimSpace(node.Utf8Text(src))
	case "function_declarator":
		return extractFunctionDeclaratorName(node.ChildByFieldName("declarator"), src)
	case "pointer_declarator", "parenthesized_declarator":
		return extractFunctionDeclaratorName(node.ChildByFieldName("declarator"), src)
	default:
		for i := uint(0); i < node.ChildCount(); i++ {
			if name := extractFunctionDeclaratorName(node.Child(i), src); name != "" {
				return name
			}
		}
		return ""
	}
}

func findFunctionDeclarator(node *ts.Node) *ts.Node {
	if node == nil {
		return nil
	}
	if node.Kind() == "function_declarator" {
		return node
	}
	for i := uint(0); i < node.ChildCount(); i++ {
		if found := findFunctionDeclarator(node.Child(i)); found != nil {
			return found
		}
	}
	return nil
}

func extractTypedefName(node *ts.Node, src []byte) string {
	if decl := node.ChildByFieldName("declarator"); decl != nil {
		return extractTypeIdent(decl, src)
	}
	return ""
}

func extractTypeIdent(node *ts.Node, src []byte) string {
	if node == nil {
		return ""
	}
	if node.Kind() == "type_identifier" || node.Kind() == "identifier" {
		return strings.TrimSpace(node.Utf8Text(src))
	}
	for i := uint(0); i < node.ChildCount(); i++ {
		if got := extractTypeIdent(node.Child(i), src); got != "" {
			return got
		}
	}
	return ""
}

func extractSignatureBeforeBody(node, body *ts.Node, src []byte) string {
	if body != nil && body.StartByte() > node.StartByte() {
		return collapseWhitespace(string(src[node.StartByte():body.StartByte()]))
	}
	return firstLine(node.Utf8Text(src))
}

func collectCEdges(node *ts.Node, src []byte, symIdx int, edges *[]parser.RawEdge) {
	seen := make(map[string]bool)
	var visit func(n *ts.Node)
	visit = func(n *ts.Node) {
		if n == nil {
			return
		}
		switch n.Kind() {
		case "call_expression":
			if fn := n.ChildByFieldName("function"); fn != nil {
				name := strings.TrimSpace(fn.Utf8Text(src))
				if name != "" && !isCStdlibCall(name) && !seen["call:"+name] {
					seen["call:"+name] = true
					*edges = append(*edges, parser.RawEdge{
						FromSymbolIndex: symIdx,
						ToName:          name,
						Kind:            domain.EdgeCalls,
						Confidence:      0.9,
					})
				}
			}
		case "type_identifier":
			name := strings.TrimSpace(n.Utf8Text(src))
			if name != "" && !isCBuiltinType(name) && !seen["type:"+name] {
				seen["type:"+name] = true
				*edges = append(*edges, parser.RawEdge{
					FromSymbolIndex: symIdx,
					ToName:          name,
					Kind:            domain.EdgeReferencesType,
					Confidence:      0.85,
				})
			}
		}
		for i := uint(0); i < n.ChildCount(); i++ {
			visit(n.Child(i))
		}
	}
	visit(node)
}

func isCComment(kind string) bool {
	return kind == "comment"
}

func cleanCComment(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "//") {
		return strings.TrimSpace(strings.TrimPrefix(s, "//"))
	}
	if strings.HasPrefix(s, "/*") {
		s = strings.TrimPrefix(s, "/*")
		s = strings.TrimSuffix(s, "*/")
		var lines []string
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			line = strings.TrimPrefix(line, "*")
			line = strings.TrimSpace(line)
			if line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	return s
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}

func isCStdlibCall(name string) bool {
	switch name {
	case "malloc", "calloc", "realloc", "free", "memcpy", "memmove", "memset", "memcmp",
		"strlen", "strcmp", "strncmp", "strcpy", "strncpy", "snprintf", "printf", "fprintf", "sprintf",
		"sizeof", "assert", "abort", "exit", "pthread_mutex_lock", "pthread_mutex_unlock", "pthread_mutex_init":
		return true
	default:
		return false
	}
}

func isCBuiltinType(name string) bool {
	switch name {
	case "size_t", "ssize_t", "uint8_t", "uint16_t", "uint32_t", "uint64_t",
		"int8_t", "int16_t", "int32_t", "int64_t", "uintptr_t", "intptr_t", "bool", "FILE":
		return true
	default:
		return false
	}
}
