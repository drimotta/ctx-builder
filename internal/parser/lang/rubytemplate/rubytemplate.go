// Package rubytemplate implements a LanguagePack for Ruby/Rails frontend
// templates (.erb, .haml, .slim), extracting template symbols, leading comments,
// partial renders, helper calls, Ruby constant references, and compact skeletons.
package rubytemplate

import (
	"path"
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

var (
	erbTagRe       = regexp.MustCompile(`<%[=-]?\s*([\s\S]*?)%>`)
	erbCommentRe   = regexp.MustCompile(`<%#\s*([\s\S]*?)%>`)
	htmlCommentRe  = regexp.MustCompile(`<!--\s*([\s\S]*?)-->`)
	renderQuotedRe = regexp.MustCompile(`\brender\s+(?:partial:\s*)?["']([^"']+)["']`)
	rubyConstRe    = regexp.MustCompile(`\b([A-Z][A-Za-z0-9]*(?:::[A-Z][A-Za-z0-9]*)*)\b`)
	rubyCallRe     = regexp.MustCompile(`\b([a-z_][a-z0-9_]*[?!]?)\s*\(`)
)

// Pack extracts view/partial symbols, comments, partial renders, Ruby helper
// calls, and constant references from ERB, HAML, and Slim templates.
type Pack struct{}

// New constructs a Ruby frontend template LanguagePack.
func New() *Pack { return &Pack{} }

// Language returns domain.LangRubyTemplate.
func (p *Pack) Language() domain.Language { return domain.LangRubyTemplate }

// Extensions returns Ruby template file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".erb", ".haml", ".slim"} }

// Parse extracts a view/partial symbol, leading comments, partial render imports
// and call edges, Ruby helper calls, constant references, and a compact skeleton.
func (p *Pack) Parse(relPath string, src []byte) (parser.ParseResult, error) {
	text := string(src)
	ext := strings.ToLower(path.Ext(relPath))
	lines := strings.Split(text, "\n")

	doc := extractLeadingComments(lines, ext)
	codeFragments := extractRubyFragments(text, lines, ext)

	symName := normalizeTemplateName(relPath)
	res := parser.ParseResult{
		Language: domain.LangRubyTemplate,
		Symbols: []parser.ParsedSymbol{
			{
				Symbol: domain.Symbol{
					Kind:          domain.SymbolModule,
					Name:          path.Base(symName),
					QualifiedName: symName,
					Signature:     "template " + relPath,
					DocComment:    doc,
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
	seenCalls := map[string]bool{}
	seenConsts := map[string]bool{}

	for _, frag := range codeFragments {
		for _, m := range renderQuotedRe.FindAllStringSubmatch(frag, -1) {
			partial := strings.TrimSpace(m[1])
			if partial == "" {
				continue
			}
			if !seenImports[partial] {
				seenImports[partial] = true
				res.Imports = append(res.Imports, partial)
			}
			if !seenCalls[partial] {
				seenCalls[partial] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: 0,
					ToName:          partial,
					Kind:            domain.EdgeCalls,
					Confidence:      1.0,
				})
			}
		}

		for _, m := range rubyConstRe.FindAllStringSubmatch(frag, -1) {
			c := m[1]
			if c != "" && !seenConsts[c] {
				seenConsts[c] = true
				res.Edges = append(res.Edges, parser.RawEdge{
					FromSymbolIndex: 0,
					ToName:          c,
					Kind:            domain.EdgeReferencesType,
					Confidence:      0.9,
				})
			}
		}

		for _, m := range rubyCallRe.FindAllStringSubmatch(frag, -1) {
			fn := m[1]
			if fn == "" || isNoiseCall(fn) || seenCalls[fn] {
				continue
			}
			seenCalls[fn] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: 0,
				ToName:          fn,
				Kind:            domain.EdgeCalls,
				Confidence:      0.85,
			})
		}
	}

	res.Skeleton = buildTemplateSkeleton(lines, ext)
	return res, nil
}

func extractLeadingComments(lines []string, ext string) string {
	var out []string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			if len(out) > 0 {
				break
			}
			continue
		}
		switch {
		case ext == ".erb" && strings.HasPrefix(trim, "<%#"):
			if m := erbCommentRe.FindStringSubmatch(trim); len(m) == 2 {
				out = append(out, strings.TrimSpace(m[1]))
				continue
			}
		case (ext == ".haml" || ext == ".slim") && (strings.HasPrefix(trim, "-#") || strings.HasPrefix(trim, "/")):
			cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trim, "-#"), "/"))
			if cleaned != "" {
				out = append(out, cleaned)
			}
			continue
		case strings.HasPrefix(trim, "<!--"):
			if m := htmlCommentRe.FindStringSubmatch(trim); len(m) == 2 {
				out = append(out, strings.TrimSpace(m[1]))
				continue
			}
		}
		break
	}
	return strings.Join(out, "\n")
}

func extractRubyFragments(text string, lines []string, ext string) []string {
	var frags []string
	if ext == ".erb" {
		for _, m := range erbTagRe.FindAllStringSubmatch(text, -1) {
			code := strings.TrimSpace(m[1])
			if code != "" && !strings.HasPrefix(code, "#") {
				frags = append(frags, code)
			}
		}
		return frags
	}
	// HAML / Slim embed Ruby on lines starting with `=`, `-`, `!=`, or `==` (excluding `-#` comments).
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "-#") || strings.HasPrefix(trim, "/") {
			continue
		}
		for _, prefix := range []string{"!= ", "== ", "= ", "- "} {
			if strings.HasPrefix(trim, prefix) {
				frags = append(frags, strings.TrimSpace(strings.TrimPrefix(trim, prefix)))
				break
			}
		}
	}
	return frags
}

// buildTemplateSkeleton retains comments, dynamic render/control lines, and
// structural HTML/HAML anchors (forms, ids, data-* hooks) while trimming pure
// static markup to keep Tier 3 skeletons compact.
func buildTemplateSkeleton(lines []string, ext string) string {
	var kept []string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		keep := strings.Contains(trim, "render") ||
			strings.Contains(trim, "id=") ||
			strings.Contains(trim, "data-") ||
			strings.Contains(trim, "<form") ||
			strings.HasPrefix(trim, "<%#") ||
			strings.HasPrefix(trim, "-#") ||
			strings.HasPrefix(trim, "<!--") ||
			(ext == ".erb" && strings.Contains(trim, "<%")) ||
			((ext == ".haml" || ext == ".slim") && (strings.HasPrefix(trim, "= ") || strings.HasPrefix(trim, "- ") || strings.Contains(trim, "#")))
		if keep {
			kept = append(kept, line)
		}
		if len(kept) >= 40 {
			break
		}
	}
	return strings.Join(kept, "\n")
}

func normalizeTemplateName(relPath string) string {
	s := strings.TrimPrefix(relPath, "app/")
	for _, suffix := range []string{".html.erb", ".html.haml", ".html.slim", ".erb", ".haml", ".slim"} {
		if strings.HasSuffix(s, suffix) {
			return strings.TrimSuffix(s, suffix)
		}
	}
	return s
}

func isNoiseCall(name string) bool {
	switch name {
	case "if", "unless", "else", "elsif", "end", "case", "when", "do",
		"render", "content_tag", "tag", "t", "raw", "h", "new":
		return true
	default:
		return false
	}
}
