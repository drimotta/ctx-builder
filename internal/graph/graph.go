// Package graph expands top retrieval seed symbols across resolved AST edges
// (referenced types, callees, and callers) with decaying hop weights so downstream
// coding harnesses see existing collaborators and avoid reinventing helpers.
package graph

import (
	"context"
	"fmt"
	"sort"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// Seed represents a high-ranked symbol entering graph expansion from retrieval.
type Seed struct {
	Record store.SymbolRecord
	Score  float64
	Reason string
}

// Options controls bounded AST graph traversal depth and edge-type decay weights.
type Options struct {
	Depth         int
	MaxSeeds      int
	MaxNodes      int
	TypeRefWeight float64
	CalleeWeight  float64
	CallerWeight  float64
	SiblingWeight float64
	// IncludeTests allows graph expansion to traverse into automated test files.
	// Left false on production queries so test callers (e.g. TestFoo -> Foo) do
	// not crowd out production collaborators in packed bundles.
	IncludeTests bool
}

// DefaultOptions returns conservative 1-hop expansion weights prioritizing types
// and direct callees over callers.
func DefaultOptions() Options {
	return Options{
		Depth:         1,
		MaxSeeds:      15,
		MaxNodes:      40,
		TypeRefWeight: 0.75,
		CalleeWeight:  0.65,
		CallerWeight:  0.50,
	}
}

// Node represents a symbol retained after graph expansion along with its hop
// distance, decayed relevance score, and inclusion provenance.
type Node struct {
	Record store.SymbolRecord
	Score  float64
	Hop    int
	Reason string
}

// ExpandedGraph contains ranked symbols and the connecting AST edges among them.
type ExpandedGraph struct {
	Nodes []Node
	Edges []domain.Edge
}

// Expand performs bounded breadth-first expansion from seeds across outbound
// type references, implementations, callees, and inbound callers.
// Undocumented symbols are traversed identically to documented ones so helper
// chains remain visible to lower-effort coding models.
func Expand(ctx context.Context, st store.Store, seeds []Seed, opts Options) (ExpandedGraph, error) {
	opts = fillDefaults(opts)
	if len(seeds) == 0 {
		return ExpandedGraph{}, nil
	}

	nodesByID := make(map[domain.ID]*Node)
	frontier := make([]domain.ID, 0, opts.MaxSeeds)

	limitSeeds := len(seeds)
	if opts.MaxSeeds > 0 && limitSeeds > opts.MaxSeeds {
		limitSeeds = opts.MaxSeeds
	}
	for i := 0; i < limitSeeds; i++ {
		s := seeds[i]
		nodesByID[s.Record.Symbol.ID] = &Node{
			Record: s.Record,
			Score:  s.Score,
			Hop:    0,
			Reason: s.Reason,
		}
		frontier = append(frontier, s.Record.Symbol.ID)
	}
	// Preserve any extra non-seed retrieval hits at hop 0 without expanding them,
	// so strong secondary retrieval hits are not discarded before packing.
	for i := limitSeeds; i < len(seeds); i++ {
		s := seeds[i]
		if _, exists := nodesByID[s.Record.Symbol.ID]; !exists {
			nodesByID[s.Record.Symbol.ID] = &Node{
				Record: s.Record,
				Score:  s.Score,
				Hop:    0,
				Reason: s.Reason,
			}
		}
	}

	seenEdges := make(map[domain.ID]domain.Edge)

	for hop := 1; hop <= opts.Depth && len(frontier) > 0; hop++ {
		outEdges, err := st.ListEdgesFrom(ctx, frontier)
		if err != nil {
			return ExpandedGraph{}, fmt.Errorf("list outgoing edges at hop %d: %w", hop, err)
		}
		inEdges, err := st.ListEdgesTo(ctx, frontier)
		if err != nil {
			return ExpandedGraph{}, fmt.Errorf("list incoming edges at hop %d: %w", hop, err)
		}

		type pendingProposal struct {
			targetID domain.ID
			score    float64
			reason   string
		}
		proposals := make(map[domain.ID]pendingProposal)

		propose := func(targetID domain.ID, score float64, reason string) {
			if targetID.IsZero() {
				return
			}
			if existing, ok := nodesByID[targetID]; ok {
				if score > existing.Score {
					existing.Score = score
				}
				return
			}
			if prev, ok := proposals[targetID]; !ok || score > prev.score || (score == prev.score && reason < prev.reason) {
				proposals[targetID] = pendingProposal{
					targetID: targetID,
					score:    score,
					reason:   reason,
				}
			}
		}

		for _, e := range outEdges {
			if e.ToSymbolID.IsZero() {
				continue
			}
			seenEdges[e.ID] = e
			srcNode := nodesByID[e.FromSymbolID]
			if srcNode == nil {
				continue
			}
			weight := opts.CalleeWeight
			label := "callee"
			if e.Kind == domain.EdgeReferencesType || e.Kind == domain.EdgeImplements {
				weight = opts.TypeRefWeight
				label = "type_ref"
			}
			conf := e.Confidence
			if conf <= 0 {
				conf = 1.0
			}
			propose(
				e.ToSymbolID,
				srcNode.Score*weight*conf,
				fmt.Sprintf("%d-hop %s of %s", hop, label, srcNode.Record.Symbol.QualifiedName),
			)
		}

		for _, e := range inEdges {
			if e.FromSymbolID.IsZero() {
				continue
			}
			seenEdges[e.ID] = e
			dstNode := nodesByID[e.ToSymbolID]
			if dstNode == nil {
				continue
			}
			if e.Kind != domain.EdgeCalls {
				continue
			}
			conf := e.Confidence
			if conf <= 0 {
				conf = 1.0
			}
			propose(
				e.FromSymbolID,
				dstNode.Score*opts.CallerWeight*conf,
				fmt.Sprintf("%d-hop caller of %s", hop, dstNode.Record.Symbol.QualifiedName),
			)
		}

		if len(proposals) == 0 {
			break
		}

		nextIDs := make([]domain.ID, 0, len(proposals))
		for id := range proposals {
			nextIDs = append(nextIDs, id)
		}
		records, err := st.GetSymbolsByIDs(ctx, nextIDs)
		if err != nil {
			return ExpandedGraph{}, fmt.Errorf("load hop %d symbols: %w", hop, err)
		}

		nextFrontier := make([]domain.ID, 0, len(records))
		for _, rec := range records {
			if !opts.IncludeTests && domain.IsTestFilePath(rec.FilePath) {
				continue
			}
			prop := proposals[rec.Symbol.ID]
			nodesByID[rec.Symbol.ID] = &Node{
				Record: rec,
				Score:  prop.score,
				Hop:    hop,
				Reason: prop.reason,
			}
			nextFrontier = append(nextFrontier, rec.Symbol.ID)
		}
		frontier = nextFrontier
	}

	nodes := make([]Node, 0, len(nodesByID))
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
	// Sort edges by deterministic symbol identity (file path + qualified name +
	// kind) rather than freshly minted UUIDv7 symbol IDs so repeated full
	// indexes produce identical bundle output.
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
		ti, tj := nodesByID[edges[i].ToSymbolID], nodesByID[edges[j].ToSymbolID]
		if ti != nil && tj != nil {
			if ti.Record.FilePath != tj.Record.FilePath {
				return ti.Record.FilePath < tj.Record.FilePath
			}
			if ti.Record.Symbol.QualifiedName != tj.Record.Symbol.QualifiedName {
				return ti.Record.Symbol.QualifiedName < tj.Record.Symbol.QualifiedName
			}
		}
		return edges[i].ToName < edges[j].ToName
	})

	return ExpandedGraph{Nodes: nodes, Edges: edges}, nil
}

func fillDefaults(opts Options) Options {
	def := DefaultOptions()
	if opts.Depth < 0 {
		opts.Depth = def.Depth
	}
	if opts.MaxSeeds <= 0 {
		opts.MaxSeeds = def.MaxSeeds
	}
	if opts.MaxNodes <= 0 {
		opts.MaxNodes = def.MaxNodes
	}
	if opts.TypeRefWeight <= 0 {
		opts.TypeRefWeight = def.TypeRefWeight
	}
	if opts.CalleeWeight <= 0 {
		opts.CalleeWeight = def.CalleeWeight
	}
	if opts.CallerWeight <= 0 {
		opts.CallerWeight = def.CallerWeight
	}
	return opts
}
