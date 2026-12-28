package eval

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

// ComputeIRMetrics calculates Recall@10, Recall@30, MRR, and nDCG@10 for ranked
// retrieval candidates against ground-truth target labels.
func ComputeIRMetrics(ranked []RankedItem, targets []string) IRMetrics {
	if len(targets) == 0 {
		return IRMetrics{}
	}

	var (
		hit10       = make(map[int]bool)
		hit30       = make(map[int]bool)
		firstHitPos = 0
		dcg10       = 0.0
	)

	// Track which distinct target labels have already been credited so duplicate
	// symbols matching the same label cannot inflate recall above 1.0.
	matchedSoFar := make(map[int]bool)
	for i, item := range ranked {
		rank := i + 1
		idx := matchAnyTarget(item.FilePath, item.QualifiedName, targets)
		if idx < 0 || matchedSoFar[idx] {
			continue
		}
		matchedSoFar[idx] = true
		if firstHitPos == 0 {
			firstHitPos = rank
		}
		if rank <= 10 {
			hit10[idx] = true
			dcg10 += 1.0 / math.Log2(float64(rank+1))
		}
		if rank <= 30 {
			hit30[idx] = true
		}
	}

	idealK := len(targets)
	if idealK > 10 {
		idealK = 10
	}
	idcg10 := 0.0
	for i := 1; i <= idealK; i++ {
		idcg10 += 1.0 / math.Log2(float64(i+1))
	}

	var mrr float64
	if firstHitPos > 0 {
		mrr = 1.0 / float64(firstHitPos)
	}
	var ndcg float64
	if idcg10 > 0 {
		ndcg = dcg10 / idcg10
	}

	return IRMetrics{
		RecallAt10: float64(len(hit10)) / float64(len(targets)),
		RecallAt30: float64(len(hit30)) / float64(len(targets)),
		MRR:        mrr,
		NDCGAt10:   ndcg,
	}
}

// ComputeGraphMetrics measures how many must_have_collaborators are newly
// recovered by AST graph expansion (deltaRecall) alongside the fraction of
// newly expanded hop>0 nodes that match neither must_have_symbols nor
// must_have_collaborators (noiseRate).
func ComputeGraphMetrics(depth0, expanded graph.ExpandedGraph, c Case) (deltaRecall float64, noiseRate float64) {
	if len(c.MustHaveCollaborators) > 0 {
		baseHits := countLabelHitsInNodes(depth0.Nodes, c.MustHaveCollaborators)
		expHits := countLabelHitsInNodes(expanded.Nodes, c.MustHaveCollaborators)
		deltaRecall = float64(expHits-baseHits) / float64(len(c.MustHaveCollaborators))
	}

	var addedNodes, relevantAdded int
	for _, n := range expanded.Nodes {
		if n.Hop == 0 {
			continue
		}
		addedNodes++
		fp := n.Record.FilePath
		qn := n.Record.Symbol.QualifiedName
		if matchAnyTarget(fp, qn, c.MustHaveSymbols) >= 0 ||
			matchAnyTarget(fp, qn, c.MustHaveCollaborators) >= 0 ||
			matchesAnyFile(fp, c.MustHaveFiles) {
			relevantAdded++
		}
	}
	if addedNodes > 0 {
		noiseRate = float64(addedNodes-relevantAdded) / float64(addedNodes)
	}
	return deltaRecall, noiseRate
}

// ComputeBundleMetrics evaluates a packed ContextBundle against a labeled Case.
func ComputeBundleMetrics(bundle domain.ContextBundle, c Case) BudgetMetrics {
	tier1Hits := make(map[int]bool)
	collabHits := make(map[int]bool)
	seenFiles := make(map[string]bool)

	var antiCount int
	var tier1Signatures []string
	var totalContentBuilder strings.Builder

	for _, sym := range bundle.Symbols {
		seenFiles[sym.FilePath] = true
		totalContentBuilder.WriteString(sym.Source)
		totalContentBuilder.WriteByte('\n')

		if sym.Tier == domain.TierFull {
			if idx := matchAnyTarget(sym.FilePath, sym.Symbol.QualifiedName, c.MustHaveSymbols); idx >= 0 {
				tier1Hits[idx] = true
			}
			if sig := strings.TrimSpace(sym.Symbol.Signature); sig != "" {
				tier1Signatures = append(tier1Signatures, sig)
			}
		}
		if idx := matchAnyTarget(sym.FilePath, sym.Symbol.QualifiedName, c.MustHaveCollaborators); idx >= 0 {
			collabHits[idx] = true
		}
		if matchesAnyAntiTarget(sym.FilePath, sym.Symbol.QualifiedName, c.AntiTargets) {
			antiCount++
		}
	}

	var skeletonLines, duplicatedLines int
	for _, skel := range bundle.Skeletons {
		seenFiles[skel.FilePath] = true
		totalContentBuilder.WriteString(skel.Content)
		totalContentBuilder.WriteByte('\n')
		for _, line := range strings.Split(skel.Content, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			skeletonLines++
			for _, sig := range tier1Signatures {
				if strings.Contains(trimmed, sig) {
					duplicatedLines++
					break
				}
			}
		}
	}

	var tier1Recall float64
	if len(c.MustHaveSymbols) > 0 {
		tier1Recall = float64(len(tier1Hits)) / float64(len(c.MustHaveSymbols))
	}
	var collabRecall float64
	if len(c.MustHaveCollaborators) > 0 {
		collabRecall = float64(len(collabHits)) / float64(len(c.MustHaveCollaborators))
	}
	var fileRecall float64
	if len(c.MustHaveFiles) > 0 {
		hits := 0
		for _, want := range c.MustHaveFiles {
			if seenFiles[want] {
				hits++
			}
		}
		fileRecall = float64(hits) / float64(len(c.MustHaveFiles))
	}
	var antiRate float64
	if len(bundle.Symbols) > 0 && len(c.AntiTargets) > 0 {
		antiRate = float64(antiCount) / float64(len(bundle.Symbols))
	}

	adhered := bundle.TokenBudget <= 0 || bundle.TokenCount <= bundle.TokenBudget
	adhereRate := 0.0
	if adhered {
		adhereRate = 1.0
	}

	rawText := totalContentBuilder.String()
	estTokens := parser.EstimateTokens(rawText)
	refTokens := ReferenceTokenCount(rawText)
	var driftPct float64
	if refTokens > 0 {
		driftPct = (float64(estTokens-refTokens) / float64(refTokens)) * 100.0
	}

	var redundancy float64
	if skeletonLines > 0 {
		redundancy = float64(duplicatedLines) / float64(skeletonLines)
	}

	return BudgetMetrics{
		Tier1Recall:       tier1Recall,
		CollabRecall:      collabRecall,
		FileRecall:        fileRecall,
		AntiTargetRate:    antiRate,
		BudgetAdhered:     adhered,
		BudgetAdhereRate:  adhereRate,
		EstimatorTokens:   estTokens,
		ReferenceTokens:   refTokens,
		EstimatorDriftPct: driftPct,
		RedundancyRatio:   redundancy,
	}
}

// ReferenceTokenCount provides a zero-dependency, code-aware subword token
// count used to calibrate parser.EstimateTokens (len/4) across languages.
// Splitting camelCase/snake_case subwords, numeric literals, and punctuation
// runs closely tracks BPE tokenizers such as cl100k_base on source code.
func ReferenceTokenCount(text string) int {
	if text == "" {
		return 0
	}
	count := 0
	runes := []rune(text)
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case unicode.IsSpace(r):
			if r == '\n' {
				count++
			}
			i++
		case unicode.IsLetter(r):
			start := i
			i++
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) {
				// Split CamelCase boundaries into separate subword tokens.
				if unicode.IsUpper(runes[i]) && unicode.IsLower(runes[i-1]) {
					break
				}
				i++
			}
			segLen := i - start
			count += (segLen + 6) / 7
		case unicode.IsDigit(r):
			start := i
			for i < len(runes) && unicode.IsDigit(runes[i]) {
				i++
			}
			count += ((i - start) + 2) / 3
		default:
			// Punctuation / operator token (merge short repeating runs like "::" or "==").
			start := i
			i++
			for i < len(runes) && runes[i] == r && i-start < 3 {
				i++
			}
			count++
		}
	}
	return count
}

// AggregateReports rolls per-case metrics into a single suite-level scorecard.
func AggregateReports(cases []CaseReport) AggregateMetrics {
	agg := AggregateMetrics{
		CaseCount: len(cases),
		Budgets:   make(map[string]BudgetMetrics),
	}
	if len(cases) == 0 {
		return agg
	}

	var (
		posCount         int
		collabCaseCount  int
		fileCaseCount    = make(map[string]int)
		tier1CaseCount   = make(map[string]int)
		collabBudgetCnt  = make(map[string]int)
		antiBudgetCnt    = make(map[string]int)
		budgetTotalCount = make(map[string]int)
		latencies        = make([]float64, 0, len(cases))
	)

	for _, cr := range cases {
		latencies = append(latencies, cr.QueryMS)
		hasSyms := cr.HasSymbols || (!cr.IsNegative && !cr.HasSymbols && !cr.HasCollaborators && !cr.HasFiles)
		hasCollabs := cr.HasCollaborators
		hasFiles := cr.HasFiles || (!cr.IsNegative && !cr.HasSymbols && !cr.HasCollaborators && !cr.HasFiles)
		hasAnti := cr.HasAntiTargets

		if cr.IsNegative {
			agg.NegativeCaseCount++
		} else {
			posCount++
			agg.VectorOnly = addIR(agg.VectorOnly, cr.VectorOnly)
			agg.FTSOnly = addIR(agg.FTSOnly, cr.FTSOnly)
			agg.Hybrid = addIR(agg.Hybrid, cr.Hybrid)
			agg.GraphNoiseRate += cr.GraphNoiseRate
			if hasCollabs {
				collabCaseCount++
				agg.GraphDeltaRecall += cr.GraphDeltaRecall
			}
		}

		for bk, bm := range cr.Budgets {
			cur := agg.Budgets[bk]
			budgetTotalCount[bk]++
			cur.BudgetAdhereRate += bm.BudgetAdhereRate
			cur.EstimatorDriftPct += bm.EstimatorDriftPct
			cur.RedundancyRatio += bm.RedundancyRatio
			if hasAnti {
				antiBudgetCnt[bk]++
				cur.AntiTargetRate += bm.AntiTargetRate
			}
			if !cr.IsNegative {
				if hasSyms {
					tier1CaseCount[bk]++
					cur.Tier1Recall += bm.Tier1Recall
				}
				if hasCollabs {
					collabBudgetCnt[bk]++
					cur.CollabRecall += bm.CollabRecall
				}
				if hasFiles {
					fileCaseCount[bk]++
					cur.FileRecall += bm.FileRecall
				}
			}
			agg.Budgets[bk] = cur
		}
	}

	agg.PositiveCaseCount = posCount
	if posCount > 0 {
		agg.VectorOnly = divIR(agg.VectorOnly, float64(posCount))
		agg.FTSOnly = divIR(agg.FTSOnly, float64(posCount))
		agg.Hybrid = divIR(agg.Hybrid, float64(posCount))
		agg.GraphNoiseRate /= float64(posCount)
	}
	if collabCaseCount > 0 {
		agg.GraphDeltaRecall /= float64(collabCaseCount)
	}

	for bk, cur := range agg.Budgets {
		if n := budgetTotalCount[bk]; n > 0 {
			cur.BudgetAdhereRate /= float64(n)
			cur.BudgetAdhered = cur.BudgetAdhereRate == 1.0
			cur.EstimatorDriftPct /= float64(n)
			cur.RedundancyRatio /= float64(n)
		}
		if n := antiBudgetCnt[bk]; n > 0 {
			cur.AntiTargetRate /= float64(n)
		}
		if n := tier1CaseCount[bk]; n > 0 {
			cur.Tier1Recall /= float64(n)
		}
		if n := collabBudgetCnt[bk]; n > 0 {
			cur.CollabRecall /= float64(n)
		}
		if n := fileCaseCount[bk]; n > 0 {
			cur.FileRecall /= float64(n)
		}
		agg.Budgets[bk] = cur
	}

	sort.Float64s(latencies)
	agg.P50QueryMS = percentile(latencies, 0.50)
	agg.P95QueryMS = percentile(latencies, 0.95)
	return agg
}

// DefaultDiffThresholds returns conservative regression tolerances for CI and
// local A/B replay comparisons.
func DefaultDiffThresholds() DiffThresholds {
	return DiffThresholds{
		MaxRecallDrop:     0.02,
		MaxMRRDrop:        0.02,
		MaxTier1Drop:      0.02,
		MaxCollabDrop:     0.03,
		MaxAntiTargetRise: 0.02,
	}
}

// DiffReports compares candidate against baseline and flags regressions that
// exceed the configured thresholds.
func DiffReports(baseline, candidate RunReport, thresh DiffThresholds) DiffResult {
	var res DiffResult
	addHigherBetter := func(name string, baseVal, candVal, maxDrop float64) {
		delta := candVal - baseVal
		reg := delta < -maxDrop-1e-9
		md := MetricDelta{
			Name:      name,
			Baseline:  baseVal,
			Candidate: candVal,
			Delta:     delta,
			Regressed: reg,
		}
		res.Deltas = append(res.Deltas, md)
		if reg {
			res.HasRegression = true
			res.Regressions = append(res.Regressions, md)
		}
	}
	addLowerBetter := func(name string, baseVal, candVal, maxRise float64) {
		delta := candVal - baseVal
		reg := delta > maxRise+1e-9
		md := MetricDelta{
			Name:      name,
			Baseline:  baseVal,
			Candidate: candVal,
			Delta:     delta,
			Regressed: reg,
		}
		res.Deltas = append(res.Deltas, md)
		if reg {
			res.HasRegression = true
			res.Regressions = append(res.Regressions, md)
		}
	}

	addHigherBetter("hybrid.recall@10", baseline.Summary.Hybrid.RecallAt10, candidate.Summary.Hybrid.RecallAt10, thresh.MaxRecallDrop)
	addHigherBetter("hybrid.recall@30", baseline.Summary.Hybrid.RecallAt30, candidate.Summary.Hybrid.RecallAt30, thresh.MaxRecallDrop)
	addHigherBetter("hybrid.mrr", baseline.Summary.Hybrid.MRR, candidate.Summary.Hybrid.MRR, thresh.MaxMRRDrop)
	addHigherBetter("hybrid.ndcg@10", baseline.Summary.Hybrid.NDCGAt10, candidate.Summary.Hybrid.NDCGAt10, thresh.MaxMRRDrop)
	addHigherBetter("graph.delta_recall", baseline.Summary.GraphDeltaRecall, candidate.Summary.GraphDeltaRecall, thresh.MaxCollabDrop)

	keys := sortedBudgetKeys(baseline.Summary.Budgets, candidate.Summary.Budgets)
	for _, k := range keys {
		b := baseline.Summary.Budgets[k]
		c := candidate.Summary.Budgets[k]
		addHigherBetter("budget["+k+"].tier1_recall", b.Tier1Recall, c.Tier1Recall, thresh.MaxTier1Drop)
		addHigherBetter("budget["+k+"].collab_recall", b.CollabRecall, c.CollabRecall, thresh.MaxCollabDrop)
		addHigherBetter("budget["+k+"].file_recall", b.FileRecall, c.FileRecall, thresh.MaxRecallDrop)
		addLowerBetter("budget["+k+"].anti_target_rate", b.AntiTargetRate, c.AntiTargetRate, thresh.MaxAntiTargetRise)
	}
	return res
}

// FormatScorecard renders a compact, human-readable CLI summary table for a RunReport.
func FormatScorecard(r RunReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== ctx-eval Scorecard (%s) ===\n", r.Mode)
	commitLabel := shortSHA(r.Manifest.RepoCommit)
	if len(r.Manifest.Repos) > 0 {
		commitLabel = fmt.Sprintf("multi(%d repos)", len(r.Manifest.Repos))
	}
	fmt.Fprintf(&b, "suite=%s snapshot=%s commit=%s model=%s cases=%d (pos=%d neg=%d)\n",
		r.Manifest.SuiteName, r.SnapshotID, commitLabel, r.Manifest.ModelID,
		r.Summary.CaseCount, r.Summary.PositiveCaseCount, r.Summary.NegativeCaseCount)
	fmt.Fprintf(&b, "\nSeed Retrieval:\n")
	fmt.Fprintf(&b, "  %-10s  R@10=%-6.3f  R@30=%-6.3f  MRR=%-6.3f  nDCG@10=%-6.3f\n",
		"Vector", r.Summary.VectorOnly.RecallAt10, r.Summary.VectorOnly.RecallAt30, r.Summary.VectorOnly.MRR, r.Summary.VectorOnly.NDCGAt10)
	fmt.Fprintf(&b, "  %-10s  R@10=%-6.3f  R@30=%-6.3f  MRR=%-6.3f  nDCG@10=%-6.3f\n",
		"FTS5", r.Summary.FTSOnly.RecallAt10, r.Summary.FTSOnly.RecallAt30, r.Summary.FTSOnly.MRR, r.Summary.FTSOnly.NDCGAt10)
	fmt.Fprintf(&b, "  %-10s  R@10=%-6.3f  R@30=%-6.3f  MRR=%-6.3f  nDCG@10=%-6.3f\n",
		"Hybrid", r.Summary.Hybrid.RecallAt10, r.Summary.Hybrid.RecallAt30, r.Summary.Hybrid.MRR, r.Summary.Hybrid.NDCGAt10)

	fmt.Fprintf(&b, "\nGraph Expansion & Latency:\n")
	fmt.Fprintf(&b, "  Graph ΔRecall=%+.3f  GraphNoise=%.3f  p50=%.1fms  p95=%.1fms\n",
		r.Summary.GraphDeltaRecall, r.Summary.GraphNoiseRate, r.Summary.P50QueryMS, r.Summary.P95QueryMS)

	fmt.Fprintf(&b, "\nPacking Budgets:\n")
	for _, k := range sortedBudgetKeys(r.Summary.Budgets, nil) {
		bm := r.Summary.Budgets[k]
		fmt.Fprintf(&b, "  %-13s  Tier1=%.3f  Collab=%.3f  Files=%.3f  Anti=%.3f  Adhere=%.0f%%  Drift=%+.1f%%  Redund=%.3f\n",
			k, bm.Tier1Recall, bm.CollabRecall, bm.FileRecall, bm.AntiTargetRate,
			bm.BudgetAdhereRate*100, bm.EstimatorDriftPct, bm.RedundancyRatio)
	}

	if r.Operational != nil {
		op := r.Operational
		fmt.Fprintf(&b, "\nOperational Invariants:\n")
		fmt.Fprintf(&b, "  body_edit_embeds=%d  orphan_fts=%d  orphan_vec=%d  remote_blocked=%v  repo_untouched=%v\n",
			op.BodyEditEmbedCalls, op.DeletedFileOrphanFTS, op.DeletedFileOrphanVec,
			op.RemoteBlockedByDefault, op.TargetRepoUntouched)
	}

	if r.StaticParser != nil {
		sp := r.StaticParser
		fmt.Fprintf(&b, "\nStatic Parser & Resolver (%d languages):\n", len(sp.Languages))
		fmt.Fprintf(&b, "  edge_precision=%.3f  edge_recall=%.3f  forbidden_collisions=%d  undoc_cov=%.3f  skel_compress=%.1f%%\n",
			sp.EdgePrecision, sp.EdgeRecall, sp.ForbiddenCollisions, sp.UndocumentedCoverageRate, sp.SkeletonCompressionRatio*100)
	}
	return b.String()
}

// FormatDiff renders a tabular baseline-vs-candidate diff report.
func FormatDiff(d DiffResult) string {
	var b strings.Builder
	status := "PASS"
	if d.HasRegression {
		status = fmt.Sprintf("FAIL (%d regression(s))", len(d.Regressions))
	}
	fmt.Fprintf(&b, "=== ctx-eval Diff: %s ===\n", status)
	for _, m := range d.Deltas {
		marker := "  "
		if m.Regressed {
			marker = "!!"
		} else if m.Delta > 0.0005 && !strings.Contains(m.Name, "anti_target") {
			marker = "++"
		} else if m.Delta < -0.0005 && strings.Contains(m.Name, "anti_target") {
			marker = "++"
		}
		fmt.Fprintf(&b, "%s %-32s  base=%.4f  cand=%.4f  delta=%+.4f\n",
			marker, m.Name, m.Baseline, m.Candidate, m.Delta)
	}
	return b.String()
}

func matchAnyTarget(filePath, qualifiedName string, targets []string) int {
	for i, target := range targets {
		if matchesSymbolLabel(filePath, qualifiedName, target) {
			return i
		}
	}
	return -1
}

// matchesSymbolLabel supports exact QualifiedName matches as well as explicit
// "file/path.rb:Module::Symbol" syntax for disambiguating duplicate names even
// when the symbol itself contains "::" namespace separators.
func matchesSymbolLabel(filePath, qualifiedName, label string) bool {
	label = strings.TrimSpace(label)
	if label == "" {
		return false
	}
	// Find the first single ':' (not part of "::") that follows a file-like prefix.
	for i := 0; i < len(label); i++ {
		if label[i] != ':' {
			continue
		}
		if i+1 < len(label) && label[i+1] == ':' {
			i++
			continue
		}
		if i > 0 {
			wantFile := label[:i]
			wantSym := label[i+1:]
			if strings.ContainsAny(wantFile, "/.") {
				return filePath == wantFile && qualifiedName == wantSym
			}
		}
		break
	}
	return qualifiedName == label
}

func matchesAnyFile(filePath string, files []string) bool {
	for _, f := range files {
		if filePath == f {
			return true
		}
	}
	return false
}

func matchesAnyAntiTarget(filePath, qualifiedName string, anti []string) bool {
	for _, pat := range anti {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if matchesSymbolLabel(filePath, qualifiedName, pat) || strings.Contains(filePath, pat) {
			return true
		}
	}
	return false
}

func countLabelHitsInNodes(nodes []graph.Node, labels []string) int {
	hits := make(map[int]bool)
	for _, n := range nodes {
		if idx := matchAnyTarget(n.Record.FilePath, n.Record.Symbol.QualifiedName, labels); idx >= 0 {
			hits[idx] = true
		}
	}
	return len(hits)
}

func addIR(a, b IRMetrics) IRMetrics {
	return IRMetrics{
		RecallAt10: a.RecallAt10 + b.RecallAt10,
		RecallAt30: a.RecallAt30 + b.RecallAt30,
		MRR:        a.MRR + b.MRR,
		NDCGAt10:   a.NDCGAt10 + b.NDCGAt10,
	}
}

func divIR(a IRMetrics, n float64) IRMetrics {
	return IRMetrics{
		RecallAt10: a.RecallAt10 / n,
		RecallAt30: a.RecallAt30 / n,
		MRR:        a.MRR / n,
		NDCGAt10:   a.NDCGAt10 / n,
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func sortedBudgetKeys(a, b map[string]BudgetMetrics) []string {
	seen := make(map[string]bool)
	var keys []string
	for k := range a {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range b {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
