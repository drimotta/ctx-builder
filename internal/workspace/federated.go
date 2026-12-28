// Package workspace orchestrates federated retrieval, cross-repo AST + contract
// graph expansion, and unified token-budgeted packing across multiple
// cooperating repositories while keeping each repo's SQLite index independent.
package workspace

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// Member pairs a short repository alias with its checked-out root directory
// and open SQLite Store.
type Member struct {
	Alias    string
	RepoRoot string
	Store    store.Store
}

// SearchResult bundles unified hybrid retrieval output alongside raw federated
// Vector-only and FTS-only rankings (used by eval ablations).
type SearchResult struct {
	Result       retriever.Result
	VectorRanked []store.SymbolRecord
	FTSRanked    []store.SymbolRecord
	OwnerBySymID map[domain.ID]*Member
	OrigPathByFP map[string]fileOrigin
}

type fileOrigin struct {
	member  *Member
	relPath string
}

// Search embeds rawQuery once, queries every member repository's vector and
// FTS5 indexes, merges global vector and lexical rankings, and computes unified
// RRF scores with path/identifier boosts and test/CSS demotion.
//
// Returned SymbolRecord FilePaths are prefixed with "<alias>/" so symbols from
// different repos remain unambiguous in bundles and explain output.
func Search(
	ctx context.Context,
	members []Member,
	emb embedder.Embedder,
	rawQuery string,
	opts retriever.Options,
) (SearchResult, error) {
	if len(members) == 0 {
		return SearchResult{}, fmt.Errorf("federated search requires at least one workspace member")
	}
	opts = fillRetrieverDefaults(opts)
	hints := retriever.ScanHints(rawQuery)

	vecs, err := emb.Embed(ctx, []string{rawQuery})
	if err != nil {
		return SearchResult{}, fmt.Errorf("embed federated query: %w", err)
	}
	if len(vecs) != 1 {
		return SearchResult{}, fmt.Errorf("embed federated query: expected 1 vector, got %d", len(vecs))
	}

	type scoredRec struct {
		rec    store.SymbolRecord
		score  float64
		member *Member
	}

	var allVec, allFTS []scoredRec
	ownerBySymID := make(map[domain.ID]*Member)
	origPathByFP := make(map[string]fileOrigin)

	for i := range members {
		m := &members[i]
		vecHits, err := m.Store.SearchVector(ctx, vecs[0], opts.TopKVector)
		if err != nil {
			return SearchResult{}, fmt.Errorf("vector search member %q: %w", m.Alias, err)
		}
		ftsHits, err := m.Store.SearchFTS(ctx, rawQuery, opts.TopKFTS)
		if err != nil {
			return SearchResult{}, fmt.Errorf("fts search member %q: %w", m.Alias, err)
		}

		idSet := make(map[domain.ID]bool, len(vecHits)+len(ftsHits))
		ids := make([]domain.ID, 0, len(vecHits)+len(ftsHits))
		for _, h := range vecHits {
			if !idSet[h.SymbolID] {
				idSet[h.SymbolID] = true
				ids = append(ids, h.SymbolID)
			}
		}
		for _, h := range ftsHits {
			if !idSet[h.SymbolID] {
				idSet[h.SymbolID] = true
				ids = append(ids, h.SymbolID)
			}
		}
		if len(ids) == 0 {
			continue
		}

		recs, err := m.Store.GetSymbolsByIDs(ctx, ids)
		if err != nil {
			return SearchResult{}, fmt.Errorf("load symbols member %q: %w", m.Alias, err)
		}
		byID := make(map[domain.ID]store.SymbolRecord, len(recs))
		for _, rec := range recs {
			origRel := rec.FilePath
			prefixed := prefixFilePath(m.Alias, origRel)
			rec.FilePath = prefixed
			byID[rec.Symbol.ID] = rec
			ownerBySymID[rec.Symbol.ID] = m
			origPathByFP[prefixed] = fileOrigin{member: m, relPath: origRel}
		}

		for _, h := range vecHits {
			if rec, ok := byID[h.SymbolID]; ok {
				allVec = append(allVec, scoredRec{rec: rec, score: h.Score, member: m})
			}
		}
		for _, h := range ftsHits {
			if rec, ok := byID[h.SymbolID]; ok {
				allFTS = append(allFTS, scoredRec{rec: rec, score: h.Score, member: m})
			}
		}
	}

	sortScored := func(s []scoredRec) {
		sort.Slice(s, func(i, j int) bool {
			if s[i].score != s[j].score {
				return s[i].score > s[j].score
			}
			if s[i].rec.FilePath != s[j].rec.FilePath {
				return s[i].rec.FilePath < s[j].rec.FilePath
			}
			return s[i].rec.Symbol.QualifiedName < s[j].rec.Symbol.QualifiedName
		})
	}
	sortScored(allVec)
	sortScored(allFTS)

	if len(allVec) > opts.TopKVector {
		allVec = allVec[:opts.TopKVector]
	}
	if len(allFTS) > opts.TopKFTS {
		allFTS = allFTS[:opts.TopKFTS]
	}

	byID := make(map[domain.ID]*retriever.Candidate)
	order := make([]domain.ID, 0, len(allVec)+len(allFTS))
	getOrCreate := func(rec store.SymbolRecord) *retriever.Candidate {
		c, ok := byID[rec.Symbol.ID]
		if !ok {
			c = &retriever.Candidate{Record: rec}
			byID[rec.Symbol.ID] = c
			order = append(order, rec.Symbol.ID)
		}
		return c
	}

	vecRanked := make([]store.SymbolRecord, len(allVec))
	for i, sv := range allVec {
		vecRanked[i] = sv.rec
		c := getOrCreate(sv.rec)
		c.VecRank = i + 1
		c.VecScore = sv.score
	}
	ftsRanked := make([]store.SymbolRecord, len(allFTS))
	for i, sf := range allFTS {
		ftsRanked[i] = sf.rec
		c := getOrCreate(sf.rec)
		c.FTSRank = i + 1
		c.FTSScore = sf.score
	}

	queryMentionsTest := retriever.QueryTargetsTests(rawQuery)
	queryMentionsStyle := retriever.QueryTargetsStyling(rawQuery)
	candidates := make([]retriever.Candidate, 0, len(order))
	for _, id := range order {
		c := byID[id]
		var score float64
		if c.VecRank > 0 {
			score += opts.VecWeight / (opts.RRFK + float64(c.VecRank))
		}
		if c.FTSRank > 0 {
			score += opts.FTSWeight / (opts.RRFK + float64(c.FTSRank))
		}
		if matchesAnyPathHint(c.Record.FilePath, hints.FilePaths) {
			c.PathBoost = opts.PathBoost
			score += opts.PathBoost
		}
		if matchesAnyIdentHint(c.Record.Symbol, hints.Identifiers) {
			c.IdentBoost = opts.IdentBoost
			score += opts.IdentBoost
		}
		if !queryMentionsTest && domain.IsTestSymbol(c.Record.FilePath, c.Record.Symbol.QualifiedName) {
			score *= opts.TestFileWeight
		}
		if !queryMentionsStyle && c.Record.Language == domain.LangCSS {
			score *= opts.CSSWeight
		}
		c.RRFScore = score
		candidates = append(candidates, *c)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].RRFScore != candidates[j].RRFScore {
			return candidates[i].RRFScore > candidates[j].RRFScore
		}
		if candidates[i].Record.FilePath != candidates[j].Record.FilePath {
			return candidates[i].Record.FilePath < candidates[j].Record.FilePath
		}
		return candidates[i].Record.Symbol.QualifiedName < candidates[j].Record.Symbol.QualifiedName
	})

	if opts.MaxResults > 0 && len(candidates) > opts.MaxResults {
		candidates = candidates[:opts.MaxResults]
	}

	return SearchResult{
		Result: retriever.Result{
			Hints:      hints,
			Candidates: candidates,
		},
		VectorRanked: vecRanked,
		FTSRanked:    ftsRanked,
		OwnerBySymID: ownerBySymID,
		OrigPathByFP: origPathByFP,
	}, nil
}

// Expand performs bounded intra-repo AST graph expansion inside each member
// repository AND cross-repo contract edge traversal (FFI, HTTP, CLI, DI) across
// all members, merging into one ranked ExpandedGraph.
func Expand(
	ctx context.Context,
	members []Member,
	sr SearchResult,
	opts graph.Options,
) (graph.ExpandedGraph, error) {
	if len(sr.Result.Candidates) == 0 {
		return graph.ExpandedGraph{}, nil
	}
	if opts.MaxSeeds <= 0 {
		opts.MaxSeeds = graph.DefaultOptions().MaxSeeds
	}
	if opts.MaxNodes <= 0 {
		opts.MaxNodes = graph.DefaultOptions().MaxNodes
	}
	if opts.ContractWeight <= 0 {
		opts.ContractWeight = graph.DefaultOptions().ContractWeight
	}

	nodesByID := make(map[domain.ID]*graph.Node)
	seenEdges := make(map[domain.ID]domain.Edge)
	memberByAlias := make(map[string]*Member, len(members))
	for i := range members {
		memberByAlias[members[i].Alias] = &members[i]
	}

	// Group seeds by owning member so each repo runs its own intra-repo AST
	// expansion with identical weights.
	seedsByAlias := make(map[string][]graph.Seed)
	var frontierIDs []domain.ID
	for i, c := range sr.Result.Candidates {
		seed := graph.Seed{
			Record: c.Record,
			Score:  c.RRFScore,
			Reason: fmt.Sprintf("seed (rrf=%.4f, vec=#%d, fts=#%d)", c.RRFScore, c.VecRank, c.FTSRank),
		}
		nodesByID[c.Record.Symbol.ID] = &graph.Node{
			Record: c.Record,
			Score:  c.RRFScore,
			Hop:    0,
			Reason: seed.Reason,
		}
		if i < opts.MaxSeeds {
			frontierIDs = append(frontierIDs, c.Record.Symbol.ID)
			if m := sr.OwnerBySymID[c.Record.Symbol.ID]; m != nil {
				seedsByAlias[m.Alias] = append(seedsByAlias[m.Alias], seed)
			}
		}
	}

	// 1. Per-member intra-repo AST expansion.
	if opts.Depth > 0 {
		for alias, memberSeeds := range seedsByAlias {
			m := memberByAlias[alias]
			if m == nil {
				continue
			}
			// Temporarily pass unprefixed records? graph.Expand only needs IDs and
			// returns Store records, which we re-prefix below.
			subExp, err := graph.Expand(ctx, m.Store, memberSeeds, opts)
			if err != nil {
				return graph.ExpandedGraph{}, fmt.Errorf("expand member %q: %w", alias, err)
			}
			for _, n := range subExp.Nodes {
				origRel := n.Record.FilePath
				if !strings.HasPrefix(origRel, alias+"/") {
					n.Record.FilePath = prefixFilePath(alias, origRel)
					sr.OrigPathByFP[n.Record.FilePath] = fileOrigin{member: m, relPath: origRel}
				}
				sr.OwnerBySymID[n.Record.Symbol.ID] = m
				if existing, ok := nodesByID[n.Record.Symbol.ID]; ok {
					if n.Score > existing.Score {
						existing.Score = n.Score
					}
				} else {
					copyN := n
					nodesByID[n.Record.Symbol.ID] = &copyN
				}
			}
			for _, e := range subExp.Edges {
				seenEdges[e.ID] = e
			}
		}

		// 2. Cross-repo contract edge expansion (FFI, HTTP, CLI, DI).
		if err := expandCrossRepoContracts(ctx, members, sr, frontierIDs, nodesByID, seenEdges, opts); err != nil {
			return graph.ExpandedGraph{}, err
		}
	}

	nodes := make([]graph.Node, 0, len(nodesByID))
	for _, n := range nodesByID {
		nodes = append(nodes, *n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Score != nodes[j].Score {
			return nodes[i].Score > nodes[j].Score
		}
		if nodes[i].Hop != nodes[j].Hop {
			return nodes[i].Hop < nodes[j].Hop
		}
		if nodes[i].Record.FilePath != nodes[j].Record.FilePath {
			return nodes[i].Record.FilePath < nodes[j].Record.FilePath
		}
		return nodes[i].Record.Symbol.QualifiedName < nodes[j].Record.Symbol.QualifiedName
	})

	if opts.MaxNodes > 0 && len(nodes) > opts.MaxNodes {
		nodes = nodes[:opts.MaxNodes]
	}

	kept := make(map[domain.ID]bool, len(nodes))
	for _, n := range nodes {
		kept[n.Record.Symbol.ID] = true
	}

	var edges []domain.Edge
	for _, e := range seenEdges {
		if kept[e.FromSymbolID] && kept[e.ToSymbolID] {
			edges = append(edges, e)
		}
	}
	sort.Slice(edges, func(i, j int) bool {
		fi, fj := nodesByID[edges[i].FromSymbolID], nodesByID[edges[j].FromSymbolID]
		if fi != nil && fj != nil {
			if fi.Record.FilePath != fj.Record.FilePath {
				return fi.Record.FilePath < fj.Record.FilePath
			}
			if fi.Record.Symbol.QualifiedName != fj.Record.Symbol.QualifiedName {
				return fi.Record.Symbol.QualifiedName < fj.Record.Symbol.QualifiedName
			}
		}
		if edges[i].Kind != edges[j].Kind {
			return edges[i].Kind < edges[j].Kind
		}
		return edges[i].ToName < edges[j].ToName
	})

	return graph.ExpandedGraph{Nodes: nodes, Edges: edges}, nil
}

// Pack builds one unified token-budgeted ContextBundle from a federated
// ExpandedGraph, reading Tier 1 source bytes and Tier 3 skeletons from each
// file's owning member repository.
func Pack(
	ctx context.Context,
	workspaceLabel string,
	rawQuery string,
	sr SearchResult,
	expanded graph.ExpandedGraph,
	budget int,
	compact bool,
) (packer.Result, error) {
	return packer.Pack(ctx, nil, packer.Request{
		RepoRoot: workspaceLabel,
		Query:    rawQuery,
		Expanded: expanded,
		Budget:   budget,
		Compact:  compact,
		ReadFile: func(prefixedPath string) []byte {
			orig, ok := sr.OrigPathByFP[prefixedPath]
			if !ok || orig.member == nil {
				return nil
			}
			data, err := os.ReadFile(filepath.Join(orig.member.RepoRoot, filepath.FromSlash(orig.relPath)))
			if err != nil {
				return nil
			}
			return data
		},
		LoadSkeleton: func(ctx context.Context, prefixedPath string) (domain.FileSkeleton, bool, error) {
			orig, ok := sr.OrigPathByFP[prefixedPath]
			if !ok || orig.member == nil {
				return domain.FileSkeleton{}, false, nil
			}
			skel, found, err := orig.member.Store.GetFileSkeleton(ctx, orig.relPath)
			if err != nil || !found {
				return domain.FileSkeleton{}, found, err
			}
			skel.FilePath = prefixedPath
			return skel, true, nil
		},
	})
}

func expandCrossRepoContracts(
	ctx context.Context,
	members []Member,
	sr SearchResult,
	frontierIDs []domain.ID,
	nodesByID map[domain.ID]*graph.Node,
	seenEdges map[domain.ID]domain.Edge,
	opts graph.Options,
) error {
	type contractRef struct {
		contract domain.Contract
		member   *Member
	}
	type cKey struct {
		proto domain.ContractProtocol
		key   string
	}

	providers := make(map[cKey][]contractRef)
	consumers := make(map[cKey][]contractRef)
	bySym := make(map[domain.ID][]contractRef)

	for i := range members {
		m := &members[i]
		all, err := m.Store.ListAllContracts(ctx)
		if err != nil {
			return fmt.Errorf("list contracts member %q: %w", m.Alias, err)
		}
		for _, c := range all {
			ref := contractRef{contract: c, member: m}
			bySym[c.SymbolID] = append(bySym[c.SymbolID], ref)
			k := cKey{proto: c.Protocol, key: c.Key}
			if c.Direction == domain.ContractProvides {
				providers[k] = append(providers[k], ref)
			} else {
				consumers[k] = append(consumers[k], ref)
			}
		}
	}

	type proposal struct {
		member *Member
		symID  domain.ID
		score  float64
		reason string
	}
	proposals := make(map[domain.ID]proposal)

	for _, symID := range frontierIDs {
		srcNode := nodesByID[symID]
		if srcNode == nil {
			continue
		}
		srcMember := sr.OwnerBySymID[symID]
		for _, sc := range bySym[symID] {
			// DI contracts are strictly intra-repo; FFI/HTTP/CLI bridge across repos.
			if sc.contract.Protocol == domain.ContractDI {
				continue
			}
			k := cKey{proto: sc.contract.Protocol, key: sc.contract.Key}
			var matches []contractRef
			if sc.contract.Direction == domain.ContractConsumes {
				matches = providers[k]
			} else {
				matches = consumers[k]
			}
			if len(matches) == 0 || len(matches) > 8 {
				continue
			}
			for _, mc := range matches {
				if mc.contract.SymbolID == symID {
					continue
				}
				if srcMember != nil && mc.member.Alias == srcMember.Alias {
					continue
				}
				score := srcNode.Score * opts.ContractWeight
				reason := fmt.Sprintf("1-hop contract:%s of %s (%s)", sc.contract.Protocol, srcNode.Record.Symbol.QualifiedName, sc.contract.Key)
				if existing, ok := nodesByID[mc.contract.SymbolID]; ok {
					if score > existing.Score {
						existing.Score = score
					}
				} else if prev, ok := proposals[mc.contract.SymbolID]; !ok || score > prev.score || (score == prev.score && reason < prev.reason) {
					proposals[mc.contract.SymbolID] = proposal{
						member: mc.member,
						symID:  mc.contract.SymbolID,
						score:  score,
						reason: reason,
					}
				}

				edgeID, _ := domain.NewID()
				fromID, toID := symID, mc.contract.SymbolID
				if sc.contract.Direction == domain.ContractProvides {
					fromID, toID = mc.contract.SymbolID, symID
				}
				seenEdges[edgeID] = domain.Edge{
					ID:           edgeID,
					FromSymbolID: fromID,
					ToSymbolID:   toID,
					ToName:       fmt.Sprintf("%s:%s", sc.contract.Protocol, sc.contract.Key),
					Kind:         domain.EdgeContract,
					Confidence:   0.85,
				}
			}
		}
	}

	if len(proposals) == 0 {
		return nil
	}

	// Hydrate proposed cross-repo symbols grouped by member.
	idsByMember := make(map[*Member][]domain.ID)
	for _, p := range proposals {
		idsByMember[p.member] = append(idsByMember[p.member], p.symID)
	}
	for m, ids := range idsByMember {
		recs, err := m.Store.GetSymbolsByIDs(ctx, ids)
		if err != nil {
			return fmt.Errorf("hydrate contract symbols member %q: %w", m.Alias, err)
		}
		for _, rec := range recs {
			origRel := rec.FilePath
			prefixed := prefixFilePath(m.Alias, origRel)
			if !opts.IncludeTests && domain.IsTestSymbol(prefixed, rec.Symbol.QualifiedName) {
				continue
			}
			rec.FilePath = prefixed
			sr.OwnerBySymID[rec.Symbol.ID] = m
			sr.OrigPathByFP[prefixed] = fileOrigin{member: m, relPath: origRel}
			p := proposals[rec.Symbol.ID]
			nodesByID[rec.Symbol.ID] = &graph.Node{
				Record: rec,
				Score:  p.score,
				Hop:    1,
				Reason: p.reason,
			}
		}
	}
	return nil
}

func prefixFilePath(alias, relPath string) string {
	if alias == "" {
		return relPath
	}
	return alias + "/" + relPath
}

func fillRetrieverDefaults(opts retriever.Options) retriever.Options {
	def := retriever.DefaultOptions()
	if opts.TopKVector <= 0 {
		opts.TopKVector = def.TopKVector
	}
	if opts.TopKFTS <= 0 {
		opts.TopKFTS = def.TopKFTS
	}
	if opts.RRFK <= 0 {
		opts.RRFK = def.RRFK
	}
	if opts.VecWeight <= 0 {
		opts.VecWeight = def.VecWeight
	}
	if opts.FTSWeight <= 0 {
		opts.FTSWeight = def.FTSWeight
	}
	if opts.PathBoost <= 0 {
		opts.PathBoost = def.PathBoost
	}
	if opts.IdentBoost <= 0 {
		opts.IdentBoost = def.IdentBoost
	}
	if opts.TestFileWeight <= 0 {
		opts.TestFileWeight = def.TestFileWeight
	}
	if opts.CSSWeight <= 0 {
		opts.CSSWeight = def.CSSWeight
	}
	if opts.MaxResults <= 0 {
		opts.MaxResults = def.MaxResults
	}
	return opts
}

func matchesAnyPathHint(filePath string, hints []string) bool {
	if len(hints) == 0 {
		return false
	}
	base := path.Base(filePath)
	for _, h := range hints {
		if filePath == h || strings.HasSuffix(filePath, "/"+h) || base == path.Base(h) {
			return true
		}
	}
	return false
}

func matchesAnyIdentHint(sym domain.Symbol, hints []string) bool {
	if len(hints) == 0 {
		return false
	}
	symNameLow := strings.ToLower(sym.Name)
	symQNLow := strings.ToLower(sym.QualifiedName)
	for _, h := range hints {
		hl := strings.ToLower(h)
		if symNameLow == hl || symQNLow == hl {
			return true
		}
		for _, sep := range []string{".", "::", "#"} {
			if strings.HasSuffix(symQNLow, sep+hl) {
				return true
			}
		}
	}
	return false
}
