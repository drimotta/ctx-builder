package indexer

import (
	"context"
	"path"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// ResolveEdges matches unresolved AST edges against indexed symbols across the
// entire repository using locality-aware heuristics (exact qualified name > same
// file > imported file > unique global symbol) and persists resolved target IDs.
func ResolveEdges(ctx context.Context, st store.Store) (int, error) {
	allSymbols, err := st.ListAllSymbols(ctx)
	if err != nil {
		return 0, err
	}
	allEdges, err := st.ListAllEdges(ctx)
	if err != nil {
		return 0, err
	}
	fileImports, err := st.ListFileImports(ctx)
	if err != nil {
		return 0, err
	}

	symByID := make(map[domain.ID]store.SymbolRecord, len(allSymbols))
	byQualified := make(map[string][]store.SymbolRecord)
	byName := make(map[string][]store.SymbolRecord)
	byFileAndName := make(map[string]map[string][]store.SymbolRecord)

	for _, rec := range allSymbols {
		symByID[rec.Symbol.ID] = rec
		byQualified[rec.Symbol.QualifiedName] = append(byQualified[rec.Symbol.QualifiedName], rec)
		byName[rec.Symbol.Name] = append(byName[rec.Symbol.Name], rec)
		if byFileAndName[rec.FilePath] == nil {
			byFileAndName[rec.FilePath] = make(map[string][]store.SymbolRecord)
		}
		byFileAndName[rec.FilePath][rec.Symbol.Name] = append(byFileAndName[rec.FilePath][rec.Symbol.Name], rec)
	}

	resolved := make(map[domain.ID]domain.ID)
	for _, edge := range allEdges {
		fromRec, ok := symByID[edge.FromSymbolID]
		if !ok {
			continue
		}
		targetID, matched := resolveOneEdge(edge, fromRec, fileImports[fromRec.FilePath], byQualified, byName, byFileAndName)
		if matched && targetID != edge.ToSymbolID {
			resolved[edge.ID] = targetID
		}
	}

	if err := st.UpdateEdgeTargets(ctx, resolved); err != nil {
		return 0, err
	}
	return len(resolved), nil
}

func resolveOneEdge(
	edge domain.Edge,
	from store.SymbolRecord,
	imports []string,
	byQualified map[string][]store.SymbolRecord,
	byName map[string][]store.SymbolRecord,
	byFileAndName map[string]map[string][]store.SymbolRecord,
) (domain.ID, bool) {
	raw := strings.TrimSpace(edge.ToName)
	if raw == "" {
		return "", false
	}

	// Standard-library qualified references (e.g. Go net/http's http.Client or
	// strings.TrimSpace) must never fall back to unrelated repository symbols
	// that happen to share the unqualified short name.
	if isStdlibQualifiedRef(raw, from.Language, imports) {
		return "", false
	}

	shortName := extractShortName(raw)
	if shortName == "" {
		return "", false
	}
	hasQual := raw != shortName

	// 1. Exact qualified name match (e.g. "AudioAnalyzer.fetch", "Repertorio::Song").
	if cands := filterCompatible(byQualified[raw], from); len(cands) > 0 {
		if hasQual {
			return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
		// Unqualified symbols (common in JS IIFEs like `t` or `save`) can collide
		// across unrelated files; only resolve when locality, imports, or global
		// uniqueness disambiguates them.
		if chosen, ok := pickDisambiguated(cands, edge.Kind, from.FilePath, imports); ok {
			return chosen.Symbol.ID, true
		}
		return "", false
	}

	// Handle receiver-qualified and multi-segment calls (e.g. "AudioAnalyzer.fetch" ->
	// "AudioAnalyzer#fetch", or "global.RepertorioDetails.savePending" -> "RepertorioDetails.savePending").
	if dot := strings.LastIndex(raw, "."); dot > 0 {
		alt := raw[:dot] + "#" + raw[dot+1:]
		if cands := filterCompatible(byQualified[alt], from); len(cands) > 0 {
			return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
		if prevDot := strings.LastIndex(raw[:dot], "."); prevDot >= 0 {
			tail := raw[prevDot+1:]
			if cands := filterCompatible(byQualified[tail], from); len(cands) > 0 {
				return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
			}
		}
	}

	// Qualified type references (e.g. "http.Client", "pkg.Type") carry an explicit
	// package/module namespace. Never strip the qualifier to match an unrelated
	// same-file or global type when the qualified name itself did not match.
	if hasQual && (edge.Kind == domain.EdgeReferencesType || edge.Kind == domain.EdgeImplements) {
		cands := filterCompatible(byName[shortName], from)
		var suffixMatches []store.SymbolRecord
		for _, c := range cands {
			if hasQualifiedBoundarySuffix(c.Symbol.QualifiedName, raw) {
				suffixMatches = append(suffixMatches, c)
			}
		}
		if len(suffixMatches) > 0 {
			return pickBest(suffixMatches, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
		qual := extractQualifier(raw)
		var importMatches []store.SymbolRecord
		for _, c := range cands {
			if isTypeKind(c.Symbol.Kind) && fileMatchesQualifiedImport(c.FilePath, qual, imports) {
				importMatches = append(importMatches, c)
			}
		}
		if len(importMatches) > 0 {
			return pickBest(importMatches, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
		return "", false
	}

	// 2. Same-file match has highest locality confidence (covers same-file helpers
	// and receiver-variable method calls like `c.doJSON`).
	if fileMap := byFileAndName[from.FilePath]; fileMap != nil {
		if cands := filterCompatible(fileMap[shortName], from); len(cands) > 0 {
			return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
	}

	// 3. Global compatible candidates narrowed by same-package directory,
	// qualified boundary suffix, import path match, or uniqueness.
	cands := filterCompatible(byName[shortName], from)
	if len(cands) == 0 {
		return "", false
	}

	// In Go and Go Templ, sibling files in the same directory share one package
	// namespace without explicit imports.
	if from.Language == domain.LangGo || from.Language == domain.LangTempl {
		fromDir := path.Dir(from.FilePath)
		var sameDir []store.SymbolRecord
		for _, c := range cands {
			if path.Dir(c.FilePath) == fromDir {
				sameDir = append(sameDir, c)
			}
		}
		if len(sameDir) > 0 && !hasQual {
			return pickBest(sameDir, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
	}

	// Prefer candidates whose qualified name ends with the raw target at a
	// namespace separator boundary (e.g. "AudioAnalyzer.fetch" matches
	// "Repertorio::AudioAnalyzer.fetch").
	var suffixMatches []store.SymbolRecord
	for _, c := range cands {
		if hasQualifiedBoundarySuffix(c.Symbol.QualifiedName, raw) {
			suffixMatches = append(suffixMatches, c)
		}
	}
	if len(suffixMatches) > 0 {
		return pickBest(suffixMatches, edge.Kind, from.FilePath, imports).Symbol.ID, true
	}

	// Prefer candidates inside files referenced by the caller's imports.
	var importMatches []store.SymbolRecord
	for _, c := range cands {
		if fileMatchesImports(c.FilePath, imports) {
			importMatches = append(importMatches, c)
		}
	}
	if len(importMatches) > 0 {
		return pickBest(importMatches, edge.Kind, from.FilePath, imports).Symbol.ID, true
	}

	// For unambiguous global names, accept a single compatible match.
	if len(cands) == 1 {
		return cands[0].Symbol.ID, true
	}
	if edge.Kind == domain.EdgeReferencesType || edge.Kind == domain.EdgeImplements {
		var typesOnly []store.SymbolRecord
		for _, c := range cands {
			if isTypeKind(c.Symbol.Kind) {
				typesOnly = append(typesOnly, c)
			}
		}
		if len(typesOnly) == 1 {
			return typesOnly[0].Symbol.ID, true
		}
	}
	return "", false
}

// languagesCompatible reports whether an AST edge originating in from can
// validly target a symbol declared in to. Go and .templ share a package
// namespace, and Ruby templates invoke Ruby helpers directly; all other
// cross-language links are rejected to prevent accidental name collisions.
func languagesCompatible(from, to domain.Language) bool {
	if from == "" || to == "" || from == to {
		return true
	}
	switch {
	case (from == domain.LangGo && to == domain.LangTempl) || (from == domain.LangTempl && to == domain.LangGo):
		return true
	case (from == domain.LangRuby && to == domain.LangRubyTemplate) || (from == domain.LangRubyTemplate && to == domain.LangRuby):
		return true
	case (from == domain.LangVue && to == domain.LangTypeScript) || (from == domain.LangTypeScript && to == domain.LangVue):
		return true
	default:
		return false
	}
}

func filterCompatible(in []store.SymbolRecord, from store.SymbolRecord) []store.SymbolRecord {
	if len(in) == 0 {
		return nil
	}
	out := make([]store.SymbolRecord, 0, len(in))
	for _, r := range in {
		if r.Symbol.ID != from.Symbol.ID && languagesCompatible(from.Language, r.Language) {
			out = append(out, r)
		}
	}
	return out
}

func pickDisambiguated(cands []store.SymbolRecord, kind domain.EdgeKind, fromFile string, imports []string) (store.SymbolRecord, bool) {
	var sameFile []store.SymbolRecord
	for _, c := range cands {
		if c.FilePath == fromFile {
			sameFile = append(sameFile, c)
		}
	}
	if len(sameFile) > 0 {
		return pickBest(sameFile, kind, fromFile, imports), true
	}
	var imported []store.SymbolRecord
	for _, c := range cands {
		if fileMatchesImports(c.FilePath, imports) {
			imported = append(imported, c)
		}
	}
	if len(imported) > 0 {
		return pickBest(imported, kind, fromFile, imports), true
	}
	if len(cands) == 1 {
		return cands[0], true
	}
	return store.SymbolRecord{}, false
}

func isStdlibQualifiedRef(raw string, lang domain.Language, imports []string) bool {
	if lang != domain.LangGo && lang != domain.LangTempl {
		return false
	}
	qual := extractQualifier(raw)
	if qual == "" {
		return false
	}
	for _, imp := range imports {
		// Go standard library import paths contain no domain dot in their first
		// path segment (e.g. "net/http", "strings", "encoding/json").
		firstSeg := imp
		if slash := strings.IndexByte(imp, '/'); slash >= 0 {
			firstSeg = imp[:slash]
		}
		if strings.ContainsRune(firstSeg, '.') {
			continue
		}
		if path.Base(imp) == qual {
			return true
		}
	}
	return false
}

func extractQualifier(raw string) string {
	for _, sep := range []string{"::", ".", "#"} {
		if idx := strings.Index(raw, sep); idx > 0 {
			return strings.TrimSpace(raw[:idx])
		}
	}
	return ""
}

func hasQualifiedBoundarySuffix(qn, raw string) bool {
	if qn == raw {
		return true
	}
	for _, sep := range []string{".", "::", "#"} {
		if strings.HasSuffix(qn, sep+raw) {
			return true
		}
	}
	return false
}

func fileMatchesQualifiedImport(filePath, qual string, imports []string) bool {
	if qual == "" || len(imports) == 0 {
		return false
	}
	dir := path.Dir(filePath)
	noExt := strings.TrimSuffix(filePath, path.Ext(filePath))
	for _, imp := range imports {
		clean := strings.TrimPrefix(strings.Trim(imp, "./"), "../")
		if clean == "" || path.Base(clean) != qual {
			continue
		}
		if strings.HasSuffix(dir, clean) || strings.HasSuffix(noExt, clean) || path.Base(dir) == qual {
			return true
		}
	}
	return false
}

func pickBest(cands []store.SymbolRecord, kind domain.EdgeKind, fromFile string, imports []string) store.SymbolRecord {
	best := cands[0]
	bestScore := -1
	for _, c := range cands {
		score := 0
		if c.FilePath == fromFile {
			score += 4
		}
		if fileMatchesImports(c.FilePath, imports) {
			score += 3
		}
		if (kind == domain.EdgeReferencesType || kind == domain.EdgeImplements) && isTypeKind(c.Symbol.Kind) {
			score += 2
		}
		if kind == domain.EdgeCalls && (c.Symbol.Kind == domain.SymbolFunction || c.Symbol.Kind == domain.SymbolMethod) {
			score += 2
		}
		if score > bestScore ||
			(score == bestScore && (c.FilePath < best.FilePath ||
				(c.FilePath == best.FilePath && c.Symbol.QualifiedName < best.Symbol.QualifiedName))) {
			bestScore = score
			best = c
		}
	}
	return best
}

func extractShortName(raw string) string {
	s := raw
	for _, sep := range []string{"::", ".", "#"} {
		if idx := strings.LastIndex(s, sep); idx >= 0 {
			s = s[idx+len(sep):]
		}
	}
	return strings.TrimSpace(s)
}

func fileMatchesImports(filePath string, imports []string) bool {
	if len(imports) == 0 {
		return false
	}
	noExt := strings.TrimSuffix(filePath, path.Ext(filePath))
	base := path.Base(noExt)
	dir := path.Dir(filePath)
	for _, imp := range imports {
		clean := strings.TrimPrefix(strings.Trim(imp, "./"), "../")
		if clean == "" {
			continue
		}
		if strings.HasSuffix(noExt, clean) || strings.HasSuffix(dir, clean) || base == path.Base(clean) {
			return true
		}
	}
	return false
}

func isTypeKind(k domain.SymbolKind) bool {
	switch k {
	case domain.SymbolClass, domain.SymbolStruct, domain.SymbolInterface, domain.SymbolTrait, domain.SymbolModule:
		return true
	default:
		return false
	}
}
