// Package vue implements a LanguagePack for Vue Single-File Components (.vue),
// extracting top-level component doc comments, delegating <script>/<script setup>
// blocks to the TypeScript/JavaScript Tree-sitter pack with exact byte/line
// offset remapping, scanning <template> component/event references, and building
// compact SFC skeletons without requiring an extra CGO grammar.
package vue

import (
	"bytes"
	"path"
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/typescript"
)

var (
	scriptOpenRe    = regexp.MustCompile(`(?is)<script\b([^>]*)>`)
	scriptCloseRe   = regexp.MustCompile(`(?is)</script\s*>`)
	templateOpenRe  = regexp.MustCompile(`(?is)<template\b[^>]*>`)
	templateCloseRe = regexp.MustCompile(`(?is)</template\s*>`)
	htmlCommentRe   = regexp.MustCompile(`(?s)^\s*(?:<!--(.*?)-->\s*)+`)
	singleCommentRe = regexp.MustCompile(`(?s)<!--(.*?)-->`)
	vueCompTagRe    = regexp.MustCompile(`<([A-Z][A-Za-z0-9]+)\b`)
	vueEventRe      = regexp.MustCompile(`(?:@|v-on:)[a-zA-Z0-9_.:-]+\s*=\s*["']([a-zA-Z_$][a-zA-Z0-9_$]*)(?:\s*\([^)]*\))?["']`)
	scriptLangTSRe  = regexp.MustCompile(`(?i)\blang\s*=\s*["']tsx?["']`)
)

// Pack parses Vue Single-File Components (.vue) by combining lightweight SFC
// block slicing with the official Tree-sitter TypeScript/JavaScript parser.
type Pack struct {
	tsPack *typescript.Pack
}

// New constructs a Vue SFC LanguagePack backed by the TypeScript/JS pack.
func New() *Pack {
	return &Pack{tsPack: typescript.New()}
}

// Language returns domain.LangVue.
func (p *Pack) Language() domain.Language { return domain.LangVue }

// Extensions returns the Vue SFC extension handled by this pack.
func (p *Pack) Extensions() []string { return []string{".vue"} }

// Parse extracts a root component symbol, delegated <script> functions/imports/edges,
// <template> child component and event handler edges, and a condensed skeleton.
func (p *Pack) Parse(relPath string, src []byte) (parser.ParseResult, error) {
	text := string(src)
	compName := strings.TrimSuffix(path.Base(relPath), path.Ext(relPath))
	doc := extractLeadingHTMLDoc(text)
	totalLines := bytes.Count(src, []byte{'\n'}) + 1

	res := parser.ParseResult{
		Language: domain.LangVue,
		Symbols: []parser.ParsedSymbol{
			{
				Symbol: domain.Symbol{
					Kind:          domain.SymbolClass,
					Name:          compName,
					QualifiedName: compName,
					Signature:     "component " + compName + " (" + relPath + ")",
					DocComment:    doc,
					StartLine:     1,
					EndLine:       totalLines,
					StartByte:     0,
					EndByte:       len(src),
					ASTHash:       parser.ComputeASTHash(src),
					TokenEstimate: parser.EstimateTokens(text),
				},
				ParentIndex: -1,
			},
		},
	}

	seenImports := make(map[string]bool)
	seenEdges := make(map[string]bool)
	var skelParts []string
	if doc != "" {
		skelParts = append(skelParts, "<!-- "+strings.ReplaceAll(doc, "\n", " ")+" -->")
	}

	// 1. Parse all <script> / <script setup> blocks via typescript.Pack and shift
	// symbol spans so packer slices exact lines from the original .vue file.
	searchOffset := 0
	for searchOffset < len(src) {
		openLoc := scriptOpenRe.FindSubmatchIndex(src[searchOffset:])
		if openLoc == nil {
			break
		}
		tagStart := searchOffset + openLoc[0]
		tagEnd := searchOffset + openLoc[1]
		attrs := string(src[searchOffset+openLoc[2] : searchOffset+openLoc[3]])

		closeLoc := scriptCloseRe.FindIndex(src[tagEnd:])
		if closeLoc == nil {
			break
		}
		bodyStart := tagEnd
		bodyEnd := tagEnd + closeLoc[0]
		searchOffset = tagEnd + closeLoc[1]

		scriptBytes := src[bodyStart:bodyEnd]
		virtualPath := strings.TrimSuffix(relPath, ".vue") + ".js"
		if scriptLangTSRe.MatchString(attrs) {
			virtualPath = strings.TrimSuffix(relPath, ".vue") + ".ts"
		}

		subRes, err := p.tsPack.Parse(virtualPath, scriptBytes)
		if err != nil {
			return parser.ParseResult{}, err
		}

		lineOffset := bytes.Count(src[:bodyStart], []byte{'\n'})
		symIndexOffset := len(res.Symbols)

		for _, imp := range subRes.Imports {
			if !seenImports[imp] {
				seenImports[imp] = true
				res.Imports = append(res.Imports, imp)
			}
		}

		for _, ps := range subRes.Symbols {
			sym := ps.Symbol
			sym.StartLine += lineOffset
			sym.EndLine += lineOffset
			sym.StartByte += bodyStart
			sym.EndByte += bodyStart
			if !strings.HasPrefix(sym.QualifiedName, compName+".") {
				sym.QualifiedName = compName + "." + sym.QualifiedName
			}
			parentIdx := 0
			if ps.ParentIndex >= 0 {
				parentIdx = ps.ParentIndex + symIndexOffset
			}
			res.Symbols = append(res.Symbols, parser.ParsedSymbol{
				Symbol:      sym,
				ParentIndex: parentIdx,
			})
		}

		for _, e := range subRes.Edges {
			fromIdx := 0
			if e.FromSymbolIndex >= 0 {
				fromIdx = e.FromSymbolIndex + symIndexOffset
			}
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: fromIdx,
				ToName:          e.ToName,
				Kind:            e.Kind,
				Confidence:      e.Confidence,
			})
		}

		if strings.TrimSpace(subRes.Skeleton) != "" {
			openTag := strings.TrimSpace(string(src[tagStart:tagEnd]))
			skelParts = append(skelParts, openTag+"\n"+strings.TrimSpace(subRes.Skeleton)+"\n</script>")
		}
	}

	// 2. Scan <template> for child components and event handler bindings.
	if tmplOpen := templateOpenRe.FindIndex(src); tmplOpen != nil {
		// Use LastIndex for </template> because Vue templates may contain nested <template v-if>.
		if tmplClose := findLastTemplateClose(src[tmplOpen[1]:]); tmplClose >= 0 {
			tmplText := string(src[tmplOpen[1] : tmplOpen[1]+tmplClose])
			var compRefs []string
			for _, m := range vueCompTagRe.FindAllStringSubmatch(tmplText, -1) {
				tag := m[1]
				key := "type:" + tag
				if !seenEdges[key] {
					seenEdges[key] = true
					compRefs = append(compRefs, tag)
					res.Edges = append(res.Edges, parser.RawEdge{
						FromSymbolIndex: 0,
						ToName:          tag,
						Kind:            domain.EdgeReferencesType,
						Confidence:      0.9,
					})
				}
			}
			for _, m := range vueEventRe.FindAllStringSubmatch(tmplText, -1) {
				handler := m[1]
				if isTemplateNoiseIdent(handler) {
					continue
				}
				key := "call:" + handler
				if !seenEdges[key] {
					seenEdges[key] = true
					res.Edges = append(res.Edges, parser.RawEdge{
						FromSymbolIndex: 0,
						ToName:          handler,
						Kind:            domain.EdgeCalls,
						Confidence:      0.85,
					})
				}
			}
			if len(compRefs) > 0 {
				skelParts = append(skelParts, "<template><!-- uses: "+strings.Join(compRefs, ", ")+" --></template>")
			}
		}
	}

	res.Skeleton = strings.Join(skelParts, "\n") + "\n"
	return res, nil
}

func extractLeadingHTMLDoc(text string) string {
	loc := htmlCommentRe.FindString(text)
	if loc == "" {
		return ""
	}
	var blocks []string
	for _, m := range singleCommentRe.FindAllStringSubmatch(loc, -1) {
		cleaned := parser.StripBoilerplateComments(m[1])
		if cleaned != "" {
			blocks = append(blocks, cleaned)
		}
	}
	return strings.Join(blocks, "\n")
}

func findLastTemplateClose(b []byte) int {
	locs := templateCloseRe.FindAllIndex(b, -1)
	if len(locs) == 0 {
		return -1
	}
	return locs[len(locs)-1][0]
}

func isTemplateNoiseIdent(name string) bool {
	switch name {
	case "true", "false", "null", "undefined", "event":
		return true
	default:
		return false
	}
}
