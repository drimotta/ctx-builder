// Package jinja implements a LanguagePack for Jinja2/Django/Askama/Tera
// frontend templates (.jinja, .jinja2, .j2) used across Python and Rust projects.
package jinja

import (
	"path"
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

var (
	jinjaCommentRe = regexp.MustCompile(`\{#\s*([\s\S]*?)#\}`)
	extendsIncRe   = regexp.MustCompile(`\{%-?\s*(?:extends|include|import)\s+["']([^"']+)["']`)
	fromImportRe   = regexp.MustCompile(`\{%-?\s*from\s+["']([^"']+)["']\s+import\s+`)
	macroStartRe   = regexp.MustCompile(`(?m)^[ \t]*\{%-?\s*macro\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)\s*-?%\}`)
	macroEndRe     = regexp.MustCompile(`\{%-?\s*endmacro\b[^%]*%\}`)
	blockStartRe   = regexp.MustCompile(`(?m)^[ \t]*\{%-?\s*block\s+([A-Za-z_][A-Za-z0-9_]*)\s*-?%\}`)
	blockEndRe     = regexp.MustCompile(`\{%-?\s*endblock\b[^%]*%\}`)
	exprBlockRe    = regexp.MustCompile(`\{\{\s*([\s\S]*?)\}\}`)
	fnCallRe       = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*\(`)
)

// Pack extracts Jinja2/Askama/Tera file symbols, macro and block declarations,
// {# ... #} comments, extends/include/from edges, helper calls, and skeletons.
type Pack struct{}

// New constructs a Jinja/Askama/Tera LanguagePack.
func New() *Pack { return &Pack{} }

// Language returns domain.LangJinja.
func (p *Pack) Language() domain.Language { return domain.LangJinja }

// Extensions returns Jinja/Askama/Tera template extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".jinja", ".jinja2", ".j2"} }

// Parse extracts the file-level template symbol plus macro/block declarations,
// comments, template imports, helper calls, and a compact skeleton.
func (p *Pack) Parse(relPath string, src []byte) (parser.ParseResult, error) {
	text := string(src)
	lines := strings.Split(text, "\n")
	lineStarts := computeLineStarts(src)

	fileDoc := extractLeadingJinjaComment(text)
	res := parser.ParseResult{
		Language: domain.LangJinja,
		Symbols: []parser.ParsedSymbol{
			{
				Symbol: domain.Symbol{
					Kind:          domain.SymbolModule,
					Name:          path.Base(relPath),
					QualifiedName: relPath,
					Signature:     "template " + relPath,
					DocComment:    fileDoc,
					StartLine:     1,
					EndLine:       len(lines),
					StartByte:     0,
					EndByte:       len(src),
					ASTHash:       parser.ComputeASTHash(src),
					TokenEstimate: parser.EstimateTokens(text),
				},
				ParentIndex: -1,
			},
		},
	}

	seenImports := map[string]bool{}
	addImport := func(target string) {
		target = strings.TrimSpace(target)
		if target == "" || seenImports[target] {
			return
		}
		seenImports[target] = true
		res.Imports = append(res.Imports, target)
		res.Edges = append(res.Edges, parser.RawEdge{
			FromSymbolIndex: 0,
			ToName:          target,
			Kind:            domain.EdgeCalls,
			Confidence:      1.0,
		})
	}
	for _, m := range extendsIncRe.FindAllStringSubmatch(text, -1) {
		addImport(m[1])
	}
	for _, m := range fromImportRe.FindAllStringSubmatch(text, -1) {
		addImport(m[1])
	}

	// Extract {% macro name(...) %} ... {% endmacro %}.
	for _, m := range macroStartRe.FindAllStringSubmatchIndex(text, -1) {
		start := m[0]
		name := text[m[2]:m[3]]
		sig := strings.TrimSpace(text[m[0]:m[1]])
		end := m[1]
		if endMatch := macroEndRe.FindStringIndex(text[m[1]:]); endMatch != nil {
			end = m[1] + endMatch[1]
		}
		doc := extractPrecedingJinjaComment(text, start)
		body := text[start:end]
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:          domain.SymbolFunction,
				Name:          name,
				QualifiedName: relPath + "::" + name,
				Signature:     sig,
				DocComment:    doc,
				StartLine:     byteToLine(lineStarts, start),
				EndLine:       byteToLine(lineStarts, maxInt(start, end-1)),
				StartByte:     start,
				EndByte:       end,
				ASTHash:       parser.ComputeASTHash([]byte(body)),
				TokenEstimate: parser.EstimateTokens(body),
			},
			ParentIndex: 0,
		})
		collectExprCalls(body, name, symIdx, &res)
	}

	// Extract {% block name %} ... {% endblock %}.
	for _, m := range blockStartRe.FindAllStringSubmatchIndex(text, -1) {
		start := m[0]
		name := text[m[2]:m[3]]
		sig := strings.TrimSpace(text[m[0]:m[1]])
		end := m[1]
		if endMatch := blockEndRe.FindStringIndex(text[m[1]:]); endMatch != nil {
			end = m[1] + endMatch[1]
		}
		doc := extractPrecedingJinjaComment(text, start)
		body := text[start:end]
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:          domain.SymbolFunction,
				Name:          name,
				QualifiedName: relPath + "::" + name,
				Signature:     sig,
				DocComment:    doc,
				StartLine:     byteToLine(lineStarts, start),
				EndLine:       byteToLine(lineStarts, maxInt(start, end-1)),
				StartByte:     start,
				EndByte:       end,
				ASTHash:       parser.ComputeASTHash([]byte(body)),
				TokenEstimate: parser.EstimateTokens(body),
			},
			ParentIndex: 0,
		})
		collectExprCalls(body, name, symIdx, &res)
	}

	collectExprCalls(text, "", 0, &res)
	res.Skeleton = buildJinjaSkeleton(lines)
	return res, nil
}

func collectExprCalls(body, selfName string, symIdx int, res *parser.ParseResult) {
	seen := map[string]bool{selfName: true}
	for _, expr := range exprBlockRe.FindAllStringSubmatch(body, -1) {
		for _, cm := range fnCallRe.FindAllStringSubmatch(expr[1], -1) {
			target := cm[1]
			if target == "" || seen[target] {
				continue
			}
			seen[target] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          target,
				Kind:            domain.EdgeCalls,
				Confidence:      0.9,
			})
		}
	}
}

func extractLeadingJinjaComment(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{#") {
		return ""
	}
	if m := jinjaCommentRe.FindStringSubmatch(trimmed); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func extractPrecedingJinjaComment(text string, declStart int) string {
	prefix := strings.TrimRight(text[:declStart], " \t\r\n")
	if !strings.HasSuffix(prefix, "#}") {
		return ""
	}
	openIdx := strings.LastIndex(prefix, "{#")
	if openIdx < 0 {
		return ""
	}
	return strings.TrimSpace(prefix[openIdx+2 : len(prefix)-2])
}

func buildJinjaSkeleton(lines []string) string {
	var kept []string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "{#") ||
			strings.HasPrefix(trim, "{%") ||
			strings.Contains(trim, "id=") ||
			strings.Contains(trim, "<form") {
			kept = append(kept, line)
		}
		if len(kept) >= 40 {
			break
		}
	}
	return strings.Join(kept, "\n")
}

func computeLineStarts(src []byte) []int {
	starts := []int{0}
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func byteToLine(lineStarts []int, offset int) int {
	lo, hi := 0, len(lineStarts)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if lineStarts[mid] <= offset {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo + 1
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
