// Package templ implements a LanguagePack for Go Templ (.templ) frontend templates.
// Parsing .templ sources directly allows generated *_templ.go boilerplate to be
// ignored while keeping readable HTML/Go components, GoDoc comments, and call edges.
package templ

import (
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

var (
	pkgRe       = regexp.MustCompile(`(?m)^package\s+([A-Za-z_][A-Za-z0-9_]*)`)
	declRe      = regexp.MustCompile(`(?m)^(templ|css|script|func)\s+(?:\([^)]*\)\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	typeDeclRe  = regexp.MustCompile(`(?m)^type\s+([A-Za-z_][A-Za-z0-9_]*)\s+(struct|interface)\b`)
	importStrRe = regexp.MustCompile(`"([^"]+)"`)
	atCallRe    = regexp.MustCompile(`@([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*\(`)
	goCallRe    = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	qualTypeRe  = regexp.MustCompile(`\b([a-z_][a-z0-9_]*\.[A-Z][A-Za-z0-9_]*)\b`)
)

// Pack extracts Go Templ component/css/script/func declarations, doc and
// rationale comments, imports, @Component and Go helper edges, and skeletons.
type Pack struct{}

// New constructs a Go Templ LanguagePack.
func New() *Pack { return &Pack{} }

// Language returns domain.LangTempl.
func (p *Pack) Language() domain.Language { return domain.LangTempl }

// Extensions returns the Go Templ file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".templ"} }

// Parse extracts symbols, GoDoc + leading in-body rationale comments, imports,
// component/helper call edges, type references, and a body-stripped skeleton.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	text := string(src)
	res := parser.ParseResult{
		Language: domain.LangTempl,
		Imports:  extractTemplImports(text),
	}

	pkgName := ""
	if m := pkgRe.FindStringSubmatch(text); len(m) == 2 {
		pkgName = m[1]
	}

	lineStarts := computeLineStarts(src)
	var bodyRanges [][2]uint

	// Extract top-level templ/css/script/func blocks with brace-balanced spans.
	matches := declRe.FindAllStringSubmatchIndex(text, -1)
	for _, m := range matches {
		declStart := m[0]
		name := text[m[4]:m[5]]

		openBrace := findOpeningBrace(src, m[1])
		if openBrace < 0 {
			continue
		}
		closeBrace := findMatchingBrace(src, openBrace)
		if closeBrace < 0 {
			continue
		}
		declEnd := closeBrace + 1

		sig := strings.TrimSpace(text[declStart:openBrace])
		body := text[openBrace : closeBrace+1]
		doc, rat := extractPrecedingGoComments(src, declStart)
		bodyRat := extractLeadingBlockComments(body)
		rat = parser.AppendRationale(rat, bodyRat)

		qn := qualify(pkgName, name)
		raw := src[declStart:declEnd]
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:             domain.SymbolFunction,
				Name:             name,
				QualifiedName:    qn,
				Signature:        sig,
				DocComment:       doc,
				RationaleComment: rat,
				StartLine:        byteToLine(lineStarts, declStart),
				EndLine:          byteToLine(lineStarts, closeBrace),
				StartByte:        declStart,
				EndByte:          declEnd,
				ASTHash:          parser.ComputeASTHash(raw),
				TokenEstimate:    parser.EstimateTokens(string(raw)),
			},
			ParentIndex: -1,
		})

		bodyRanges = append(bodyRanges, [2]uint{uint(openBrace), uint(declEnd)})
		collectTemplEdges(sig, body, name, symIdx, &res)
	}

	// Extract any Go struct/interface types declared directly inside .templ files.
	for _, m := range typeDeclRe.FindAllStringSubmatchIndex(text, -1) {
		declStart := m[0]
		name := text[m[2]:m[3]]
		kindWord := text[m[4]:m[5]]
		openBrace := findOpeningBrace(src, m[1])
		if openBrace < 0 {
			continue
		}
		closeBrace := findMatchingBrace(src, openBrace)
		if closeBrace < 0 {
			continue
		}
		declEnd := closeBrace + 1
		kind := domain.SymbolStruct
		if kindWord == "interface" {
			kind = domain.SymbolInterface
		}
		doc, rat := extractPrecedingGoComments(src, declStart)
		raw := src[declStart:declEnd]
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:             kind,
				Name:             name,
				QualifiedName:    qualify(pkgName, name),
				Signature:        "type " + name + " " + kindWord,
				DocComment:       doc,
				RationaleComment: rat,
				StartLine:        byteToLine(lineStarts, declStart),
				EndLine:          byteToLine(lineStarts, closeBrace),
				StartByte:        declStart,
				EndByte:          declEnd,
				ASTHash:          parser.ComputeASTHash(raw),
				TokenEstimate:    parser.EstimateTokens(string(raw)),
			},
			ParentIndex: -1,
		})
	}

	res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	return res, nil
}

func extractTemplImports(text string) []string {
	var out []string
	lines := strings.Split(text, "\n")
	inBlock := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "import (") {
			inBlock = true
			continue
		}
		if inBlock {
			if trim == ")" {
				inBlock = false
				continue
			}
			if m := importStrRe.FindStringSubmatch(trim); len(m) == 2 {
				out = append(out, m[1])
			}
			continue
		}
		if strings.HasPrefix(trim, "import ") {
			if m := importStrRe.FindStringSubmatch(trim); len(m) == 2 {
				out = append(out, m[1])
			}
		}
	}
	return out
}

func collectTemplEdges(sig, body, selfName string, symIdx int, res *parser.ParseResult) {
	seenCalls := map[string]bool{selfName: true}
	for _, m := range atCallRe.FindAllStringSubmatch(body, -1) {
		target := m[1]
		if target != "" && !seenCalls[target] {
			seenCalls[target] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          target,
				Kind:            domain.EdgeCalls,
				Confidence:      1.0,
			})
		}
	}
	for _, m := range goCallRe.FindAllStringSubmatch(body, -1) {
		target := m[1]
		if target != "" && !seenCalls[target] {
			seenCalls[target] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          target,
				Kind:            domain.EdgeCalls,
				Confidence:      0.9,
			})
		}
	}

	seenTypes := map[string]bool{}
	for _, m := range qualTypeRe.FindAllStringSubmatch(sig, -1) {
		target := m[1]
		if target != "" && !seenTypes[target] {
			seenTypes[target] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          target,
				Kind:            domain.EdgeReferencesType,
				Confidence:      1.0,
			})
		}
	}
}

func findOpeningBrace(src []byte, from int) int {
	depthParen := 0
	for i := from; i < len(src); i++ {
		switch src[i] {
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '{':
			if depthParen == 0 {
				return i
			}
		}
	}
	return -1
}

// findMatchingBrace locates the closing '}' matching src[openPos] while skipping
// Go string literals, backtick raw strings, and line/block comments so braces
// embedded in text or comments never corrupt component spans.
func findMatchingBrace(src []byte, openPos int) int {
	depth := 0
	inDouble := false
	inBacktick := false
	inLineComment := false
	inBlockComment := false

	for i := openPos; i < len(src); i++ {
		b := src[i]
		if inLineComment {
			if b == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if b == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inDouble {
			if b == '\\' {
				i++
				continue
			}
			if b == '"' {
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if b == '`' {
				inBacktick = false
			}
			continue
		}

		if b == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		switch b {
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractPrecedingGoComments(src []byte, declStart int) (doc string, rationale string) {
	prefix := string(src[:declStart])
	lines := strings.Split(strings.TrimRight(prefix, "\r\n"), "\n")

	var groups [][]string
	var cur []string
	blankSeen := 0

	for i := len(lines) - 1; i >= 0; i-- {
		trim := strings.TrimSpace(lines[i])
		if trim == "" {
			blankSeen++
			if blankSeen > 1 {
				break
			}
			if len(cur) > 0 {
				groups = append(groups, reverse(cur))
				cur = nil
			}
			continue
		}
		if !strings.HasPrefix(trim, "//") {
			break
		}
		blankSeen = 0
		cur = append(cur, strings.TrimSpace(strings.TrimPrefix(trim, "//")))
	}
	if len(cur) > 0 {
		groups = append(groups, reverse(cur))
	}
	if len(groups) == 0 {
		return "", ""
	}
	doc = strings.Join(groups[0], "\n")
	if len(groups) > 1 {
		var older []string
		for i := len(groups) - 1; i >= 1; i-- {
			older = append(older, strings.Join(groups[i], "\n"))
		}
		rationale = strings.Join(older, "\n")
	}
	return doc, rationale
}

func extractLeadingBlockComments(body string) string {
	lines := strings.Split(body, "\n")
	var out []string
	for i := 1; i < len(lines); i++ {
		trim := strings.TrimSpace(lines[i])
		if trim == "" {
			continue
		}
		if strings.HasPrefix(trim, "//") {
			out = append(out, strings.TrimSpace(strings.TrimPrefix(trim, "//")))
			continue
		}
		break
	}
	return strings.Join(out, "\n")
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

func qualify(pkgName, name string) string {
	if pkgName == "" {
		return name
	}
	return pkgName + "." + name
}

func reverse(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}
