// Package css implements a lightweight LanguagePack for authored CSS
// stylesheets (.css), extracting :root custom property blocks, @keyframes,
// style rules (including @media-nested rules), preceding doc comments, and
// body-collapsed skeletons while automatically skipping minified or oversized
// vendored icon stylesheets (such as fontawesome.css).
package css

import (
	"bytes"
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

const (
	// maxAvgLineLength skips minified single-line CSS bundles.
	maxAvgLineLength = 240
	// maxVendoredBytes and maxVendoredRules skip giant vendored icon libraries
	// (such as Font Awesome's ~3000 glyph rules) that would bloat embeddings.
	maxVendoredBytes = 128 * 1024
	maxVendoredRules = 500
)

var customPropRe = regexp.MustCompile(`(--[A-Za-z0-9_-]+)\s*:`)

// Pack extracts CSS rule blocks, :root design tokens, @keyframes, doc comments,
// and body-stripped skeletons from authored stylesheets.
type Pack struct{}

// New constructs a CSS LanguagePack.
func New() *Pack { return &Pack{} }

// Language returns domain.LangCSS.
func (p *Pack) Language() domain.Language { return domain.LangCSS }

// Extensions returns the CSS file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".css"} }

// Parse extracts authored CSS rules, :root tokens, @keyframes, comments, and a
// body-collapsed skeleton. Minified and oversized vendored stylesheets return an
// empty ParseResult cleanly so they never pollute vector or lexical indexes.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	res := parser.ParseResult{Language: domain.LangCSS}
	if looksMinifiedOrVendored(src) {
		return res, nil
	}

	lineStarts := computeLineStarts(src)
	var bodyRanges [][2]uint

	parseBlockList(src, 0, len(src), "", lineStarts, &res, &bodyRanges)
	if len(res.Symbols) > 0 {
		res.Skeleton = parser.BuildSkeleton(src, bodyRanges, "{ /* ... */ }")
	}
	return res, nil
}

func looksMinifiedOrVendored(src []byte) bool {
	if len(src) == 0 {
		return true
	}
	lines := bytes.Count(src, []byte{'\n'}) + 1
	if len(src)/lines > maxAvgLineLength {
		return true
	}
	if len(src) > maxVendoredBytes && bytes.Count(src, []byte{'{'}) > maxVendoredRules {
		return true
	}
	return false
}

func parseBlockList(
	src []byte,
	start, end int,
	mediaPrefix string,
	lineStarts []int,
	res *parser.ParseResult,
	bodyRanges *[][2]uint,
) {
	i := start
	lastComment := ""
	lastCommentEndLine := -1

	for i < end {
		// Skip whitespace.
		for i < end && isSpace(src[i]) {
			i++
		}
		if i >= end {
			break
		}

		// Capture /* ... */ comments as potential doc comments for the next rule.
		if i+1 < end && src[i] == '/' && src[i+1] == '*' {
			cStart := i
			i += 2
			for i+1 < end && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < end {
				i += 2
			}
			cleaned := cleanCSSComment(string(src[cStart:i]))
			if cleaned != "" {
				lastComment = cleaned
				lastCommentEndLine = byteToLine(lineStarts, i-1)
			}
			continue
		}

		ruleStart := i
		// Scan header until '{' or ';'.
		inSingle, inDouble := false, false
		foundBrace := -1
		foundSemi := -1
		for i < end {
			c := src[i]
			if inSingle {
				if c == '\\' && i+1 < end {
					i += 2
					continue
				}
				if c == '\'' {
					inSingle = false
				}
				i++
				continue
			}
			if inDouble {
				if c == '\\' && i+1 < end {
					i += 2
					continue
				}
				if c == '"' {
					inDouble = false
				}
				i++
				continue
			}
			if c == '/' && i+1 < end && src[i+1] == '*' {
				i += 2
				for i+1 < end && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				if i+1 < end {
					i += 2
				}
				continue
			}
			if c == '\'' {
				inSingle = true
				i++
				continue
			}
			if c == '"' {
				inDouble = true
				i++
				continue
			}
			if c == '{' {
				foundBrace = i
				break
			}
			if c == ';' {
				foundSemi = i
				break
			}
			i++
		}

		if foundSemi >= 0 {
			// Statement-only at-rule such as @import or @charset.
			i = foundSemi + 1
			lastComment = ""
			continue
		}
		if foundBrace < 0 {
			break
		}

		closeBrace := findMatchingBrace(src, foundBrace, end)
		if closeBrace < 0 {
			break
		}
		ruleEnd := closeBrace + 1
		i = ruleEnd

		header := normalizeSelector(stripInlineComments(string(src[ruleStart:foundBrace])))
		if header == "" {
			lastComment = ""
			continue
		}

		startLine := byteToLine(lineStarts, ruleStart)
		doc := ""
		if lastComment != "" && startLine-lastCommentEndLine <= 2 {
			doc = lastComment
		}
		lastComment = ""

		lowerHeader := strings.ToLower(header)
		// Descend into conditional grouping at-rules so responsive/mobile rules
		// (e.g. @media (max-width: 760px) { .delete-button { ... } }) are indexed.
		if strings.HasPrefix(lowerHeader, "@media") || strings.HasPrefix(lowerHeader, "@supports") || strings.HasPrefix(lowerHeader, "@layer") {
			nestedPrefix := header
			if mediaPrefix != "" {
				nestedPrefix = mediaPrefix + " " + header
			}
			parseBlockList(src, foundBrace+1, closeBrace, nestedPrefix, lineStarts, res, bodyRanges)
			continue
		}

		kind := domain.SymbolStruct
		name := header
		qn := header
		sig := header
		if mediaPrefix != "" {
			qn = mediaPrefix + " :: " + header
			sig = qn
		}

		if strings.HasPrefix(lowerHeader, "@keyframes") || strings.HasPrefix(lowerHeader, "@-webkit-keyframes") {
			kind = domain.SymbolFunction
		} else if header == ":root" {
			kind = domain.SymbolModule
			tokens := extractCustomProperties(string(src[foundBrace+1 : closeBrace]))
			if len(tokens) > 0 {
				if len(tokens) > 20 {
					tokens = tokens[:20]
				}
				sig = ":root { " + strings.Join(tokens, ", ") + " }"
			}
		}

		raw := src[ruleStart:ruleEnd]
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:          kind,
				Name:          name,
				QualifiedName: qn,
				Signature:     sig,
				DocComment:    doc,
				StartLine:     startLine,
				EndLine:       byteToLine(lineStarts, closeBrace),
				StartByte:     ruleStart,
				EndByte:       ruleEnd,
				ASTHash:       parser.ComputeASTHash(raw),
				TokenEstimate: parser.EstimateTokens(string(raw)),
			},
			ParentIndex: -1,
		})
		*bodyRanges = append(*bodyRanges, [2]uint{uint(foundBrace), uint(ruleEnd)})
	}
}

func findMatchingBrace(src []byte, openIdx, limit int) int {
	depth := 0
	inSingle, inDouble := false, false
	for i := openIdx; i < limit; i++ {
		c := src[i]
		if inSingle {
			if c == '\\' && i+1 < limit {
				i++
				continue
			}
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < limit {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if c == '/' && i+1 < limit && src[i+1] == '*' {
			i += 2
			for i+1 < limit && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			i++
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractCustomProperties(body string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range customPropRe.FindAllStringSubmatch(body, -1) {
		tok := m[1]
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out
}

func stripInlineComments(s string) string {
	for {
		start := strings.Index(s, "/*")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start+2:], "*/")
		if end < 0 {
			return s[:start]
		}
		s = s[:start] + " " + s[start+2+end+2:]
	}
}

func normalizeSelector(s string) string {
	fields := strings.Fields(s)
	joined := strings.Join(fields, " ")
	joined = strings.ReplaceAll(joined, " ,", ",")
	return strings.TrimSpace(joined)
}

func cleanCSSComment(raw string) string {
	inner := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(raw), "/*"), "*/")
	var lines []string
	for _, line := range strings.Split(inner, "\n") {
		trim := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		// Skip pure decorative section dividers like "======".
		if trim == "" || strings.Trim(trim, "=-*") == "" {
			continue
		}
		lines = append(lines, trim)
	}
	return strings.Join(lines, "\n")
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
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
	for lo <= hi {
		mid := (lo + hi) / 2
		if lineStarts[mid] <= offset {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if hi < 0 {
		return 1
	}
	return hi + 1
}
