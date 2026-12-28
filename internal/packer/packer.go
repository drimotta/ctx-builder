// Package packer selects and compresses expanded AST symbols into a three-tier
// token-budgeted ContextBundle (Tier 1 full implementation, Tier 2 signature +
// comments, Tier 3 file-level AST skeletons).
package packer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// Request configures one token-budgeted context packing run.
type Request struct {
	RepoRoot  string
	GitBranch string
	GitCommit string
	Query     string
	Expanded  graph.ExpandedGraph
	Budget    int
	// Compact restricts output to symbol map, dependency edges, and Tier 2
	// signatures + doc/rationale comments, skipping Tier 1 bodies and Tier 3 skeletons.
	Compact bool
	// ReadFile optionally overrides reading raw source bytes for a bundle's
	// relative file path (used by federated multi-repo packing).
	ReadFile func(relPath string) []byte
	// LoadSkeleton optionally overrides loading a file's AST skeleton (used by
	// federated multi-repo packing where each repo owns a separate Store).
	LoadSkeleton func(ctx context.Context, relPath string) (domain.FileSkeleton, bool, error)
}

// DroppedItem explains why a candidate symbol was omitted during packing.
type DroppedItem struct {
	QualifiedName string
	FilePath      string
	Score         float64
	Reason        string
}

// Result pairs the packed ContextBundle with diagnostic drop records for `explain`.
type Result struct {
	Bundle  domain.ContextBundle
	Dropped []DroppedItem
}

const (
	// largeContainerTokenThreshold prevents huge module/class wrappers from
	// consuming the entire Tier 1 budget when individual methods + file skeletons
	// convey the relevant implementation far more densely.
	largeContainerTokenThreshold = 350
	// topSeedClassSoftCap lets high-ranked hop-0 class seeds (such as Ruby/Hanami
	// operation or service classes whose doc comment lives on the class itself)
	// pack into Tier 1 as long as they stay reasonably compact and leave room
	// for collaborators.
	topSeedClassSoftCap = 1200
)

// Pack greedily packs ranked graph nodes into a ContextBundle strictly respecting
// req.Budget tokens across Tier 1 (full source), Tier 2 (signature + docs), and
// Tier 3 (body-stripped file AST skeletons).
func Pack(ctx context.Context, st store.Store, req Request) (Result, error) {
	budget := req.Budget
	if budget <= 0 {
		budget = 12000
	}

	// Reserve compact header overhead scaled safely for very small test budgets.
	headerTokens := 120
	if headerTokens > budget/4 {
		headerTokens = budget / 4
	}
	used := headerTokens

	tier1Cap := used + int(float64(budget-used)*0.65)
	tier2Cap := used + int(float64(budget-used)*0.85)
	if req.Compact {
		// In compact mode, devote the entire remaining budget to Tier 2
		// signatures + comments so callers get maximal symbol coverage inline.
		tier1Cap = used
		tier2Cap = budget
	}

	fileCache := make(map[string][]byte)
	loadFile := func(relPath string) []byte {
		if b, ok := fileCache[relPath]; ok {
			return b
		}
		var data []byte
		if req.ReadFile != nil {
			data = req.ReadFile(relPath)
		} else {
			data, _ = os.ReadFile(filepath.Join(req.RepoRoot, filepath.FromSlash(relPath)))
		}
		fileCache[relPath] = data
		return data
	}

	bundle := domain.ContextBundle{
		RepoRoot:    req.RepoRoot,
		GitBranch:   req.GitBranch,
		GitCommit:   req.GitCommit,
		Query:       req.Query,
		TokenBudget: budget,
	}

	var dropped []DroppedItem
	includedIDs := make(map[domain.ID]bool)
	includedSyms := make(map[domain.ID]domain.Symbol)
	touchedFilesOrder := make([]string, 0)
	touchedFilesSeen := make(map[string]bool)

	recordTouched := func(filePath string) {
		if !touchedFilesSeen[filePath] {
			touchedFilesSeen[filePath] = true
			touchedFilesOrder = append(touchedFilesOrder, filePath)
		}
	}

	for idx, node := range req.Expanded.Nodes {
		sym := node.Record.Symbol
		filePath := node.Record.FilePath
		if includedIDs[sym.ID] {
			continue
		}

		fullSnippet := renderFullSnippet(loadFile(filePath), sym, node.Record.Language)
		fullCost := parser.EstimateTokens(fullSnippet) + 12

		sigSnippet := renderSignatureSnippet(sym, node.Record.Language)
		sigCost := parser.EstimateTokens(sigSnippet) + 10

		isTopSeedClass := sym.Kind == domain.SymbolClass && node.Hop == 0 && idx < 5 && fullCost <= topSeedClassSoftCap
		isLargeContainer := (sym.Kind == domain.SymbolModule && fullCost > largeContainerTokenThreshold) ||
			(sym.Kind == domain.SymbolClass && fullCost > largeContainerTokenThreshold && !isTopSeedClass)

		// Prefer Tier 1 for top seeds and high-value non-container symbols within Tier 1 cap.
		if !req.Compact && !isLargeContainer && used+fullCost <= tier1Cap && used+fullCost <= budget {
			bundle.Symbols = append(bundle.Symbols, domain.BundleSymbol{
				Symbol:   sym,
				FilePath: filePath,
				Score:    node.Score,
				Tier:     domain.TierFull,
				Source:   fullSnippet,
				Reason:   node.Reason,
			})
			used += fullCost
			includedIDs[sym.ID] = true
			includedSyms[sym.ID] = sym
			recordTouched(filePath)
			continue
		}

		// Demote gracefully to Tier 2 (signature + doc/rationale comments).
		if used+sigCost <= tier2Cap && used+sigCost <= budget {
			bundle.Symbols = append(bundle.Symbols, domain.BundleSymbol{
				Symbol:   sym,
				FilePath: filePath,
				Score:    node.Score,
				Tier:     domain.TierSignature,
				Source:   sigSnippet,
				Reason:   node.Reason,
			})
			used += sigCost
			includedIDs[sym.ID] = true
			includedSyms[sym.ID] = sym
			recordTouched(filePath)
			continue
		}

		// If nothing has been packed yet and the symbol fits inside total budget as Tier 2,
		// include it so tight budgets still produce useful output.
		if len(bundle.Symbols) == 0 && used+sigCost <= budget {
			bundle.Symbols = append(bundle.Symbols, domain.BundleSymbol{
				Symbol:   sym,
				FilePath: filePath,
				Score:    node.Score,
				Tier:     domain.TierSignature,
				Source:   sigSnippet,
				Reason:   node.Reason,
			})
			used += sigCost
			includedIDs[sym.ID] = true
			includedSyms[sym.ID] = sym
			recordTouched(filePath)
			continue
		}

		dropped = append(dropped, DroppedItem{
			QualifiedName: sym.QualifiedName,
			FilePath:      filePath,
			Score:         node.Score,
			Reason:        "token budget exceeded",
		})
	}

	// Tier 3: Pack condensed AST skeletons for files touched by Tier 1/2 symbols.
	if !req.Compact {
		for _, fp := range touchedFilesOrder {
			var (
				skel domain.FileSkeleton
				ok   bool
				err  error
			)
			if req.LoadSkeleton != nil {
				skel, ok, err = req.LoadSkeleton(ctx, fp)
			} else {
				skel, ok, err = st.GetFileSkeleton(ctx, fp)
			}
			if err != nil {
				return Result{}, fmt.Errorf("load skeleton for %q: %w", fp, err)
			}
			if !ok || strings.TrimSpace(skel.Content) == "" {
				continue
			}
			cost := parser.EstimateTokens(skel.Content) + 10
			if used+cost > budget {
				continue
			}
			bundle.Skeletons = append(bundle.Skeletons, skel)
			used += cost
		}
	}

	// Retain only edges connecting symbols actually included in the bundle,
	// suppressing trivial method-to-receiver type_ref self-edges that are
	// already implicit in the method's qualified name (e.g. pkg.Client.Poll -> pkg.Client).
	for _, e := range req.Expanded.Edges {
		if !includedIDs[e.FromSymbolID] || !includedIDs[e.ToSymbolID] {
			continue
		}
		if isRedundantReceiverEdge(includedSyms[e.FromSymbolID], includedSyms[e.ToSymbolID], e.Kind) {
			continue
		}
		bundle.Edges = append(bundle.Edges, e)
	}

	bundle.TokenCount = used
	return Result{
		Bundle:  bundle,
		Dropped: dropped,
	}, nil
}

func renderFullSnippet(fileBytes []byte, sym domain.Symbol, lang domain.Language) string {
	var body string
	if len(fileBytes) > 0 && sym.StartByte >= 0 && sym.EndByte > sym.StartByte && sym.EndByte <= len(fileBytes) {
		body = strings.TrimSpace(string(fileBytes[sym.StartByte:sym.EndByte]))
	} else {
		body = sym.Signature
	}

	var b strings.Builder
	if doc := strings.TrimSpace(sym.DocComment); doc != "" {
		writeCommentBlock(&b, lang, "Doc", doc)
	}
	b.WriteString(body)
	return b.String()
}

func renderSignatureSnippet(sym domain.Symbol, lang domain.Language) string {
	var b strings.Builder
	if doc := strings.TrimSpace(sym.DocComment); doc != "" {
		writeCommentBlock(&b, lang, "Doc", doc)
	}
	if rat := strings.TrimSpace(sym.RationaleComment); rat != "" {
		writeCommentBlock(&b, lang, "Rationale", rat)
	}
	b.WriteString(sym.Signature)
	return b.String()
}

// writeCommentBlock renders a doc or rationale annotation using the target
// language's native comment syntax so packed snippets stay valid inside
// language-fenced Markdown and XML code blocks.
func writeCommentBlock(b *strings.Builder, lang domain.Language, label, text string) {
	switch lang {
	case domain.LangPython, domain.LangRuby, domain.LangRubyTemplate, domain.LangJinja:
		b.WriteString("# ")
		b.WriteString(label)
		b.WriteString(": ")
		b.WriteString(strings.ReplaceAll(text, "\n", "\n# "))
		b.WriteByte('\n')
	case domain.LangSQL:
		b.WriteString("-- ")
		b.WriteString(label)
		b.WriteString(": ")
		b.WriteString(strings.ReplaceAll(text, "\n", "\n-- "))
		b.WriteByte('\n')
	case domain.LangCSS:
		b.WriteString("/* ")
		b.WriteString(label)
		b.WriteString(": ")
		b.WriteString(strings.ReplaceAll(text, "*/", "* /"))
		b.WriteString(" */\n")
	default:
		b.WriteString("// ")
		b.WriteString(label)
		b.WriteString(": ")
		b.WriteString(strings.ReplaceAll(text, "\n", "\n// "))
		b.WriteByte('\n')
	}
}

// isRedundantReceiverEdge reports whether an edge merely links a method back to
// its own owning receiver/class type, which is already conveyed by the method's
// qualified name. Keeping the edge in SQLite still enables 1-hop graph expansion
// across files while stripping it here avoids bloating the packed edge list.
func isRedundantReceiverEdge(from, to domain.Symbol, kind domain.EdgeKind) bool {
	if kind != domain.EdgeReferencesType || from.Kind != domain.SymbolMethod || to.QualifiedName == "" {
		return false
	}
	return strings.HasPrefix(from.QualifiedName, to.QualifiedName+".") ||
		strings.HasPrefix(from.QualifiedName, to.QualifiedName+"#") ||
		strings.HasPrefix(from.QualifiedName, to.QualifiedName+"::")
}
