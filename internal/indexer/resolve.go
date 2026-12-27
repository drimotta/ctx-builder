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

	// 1. Exact qualified name match (e.g. "AudioAnalyzer.fetch", "Repertorio::Song").
	if cands := filterSelf(byQualified[raw], edge.FromSymbolID); len(cands) > 0 {
		return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
	}

	// Handle Ruby/Go receiver-qualified calls (e.g. "AudioAnalyzer.fetch" -> also try "AudioAnalyzer#fetch").
	if dot := strings.LastIndex(raw, "."); dot > 0 {
		alt := raw[:dot] + "#" + raw[dot+1:]
		if cands := filterSelf(byQualified[alt], edge.FromSymbolID); len(cands) > 0 {
			return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
	}

	shortName := extractShortName(raw)
	if shortName == "" {
		return "", false
	}

	// 2. Same-file match has highest locality confidence.
	if fileMap := byFileAndName[from.FilePath]; fileMap != nil {
		if cands := filterSelf(fileMap[shortName], edge.FromSymbolID); len(cands) > 0 {
			return pickBest(cands, edge.Kind, from.FilePath, imports).Symbol.ID, true
		}
	}

	// 3. Global candidates narrowed by qualified suffix, import path match, or uniqueness.
	cands := filterSelf(byName[shortName], edge.FromSymbolID)
	if len(cands) == 0 {
		return "", false
	}

	// Prefer candidates whose qualified name ends with the raw target (e.g. "AudioAnalyzer.fetch"
	// matches "Repertorio::AudioAnalyzer.fetch").
	var suffixMatches []store.SymbolRecord
	for _, c := range cands {
		if strings.HasSuffix(c.Symbol.QualifiedName, raw) {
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

	// For type references or unique global names, accept a single unambiguous match.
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

func filterSelf(in []store.SymbolRecord, selfID domain.ID) []store.SymbolRecord {
	if len(in) == 0 {
		return nil
	}
	out := make([]store.SymbolRecord, 0, len(in))
	for _, r := range in {
		if r.Symbol.ID != selfID {
			out = append(out, r)
		}
	}
	return out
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
		if score > bestScore {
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
