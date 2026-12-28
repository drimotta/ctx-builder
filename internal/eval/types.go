// Package eval implements a replayable evaluation harness for ctx-builder
// covering hybrid retrieval quality (Vector, FTS, RRF), AST graph expansion
// lift, three-tier token-budget packing, static multi-language parser/resolver
// precision, and operational/privacy invariants.
//
// Recording a snapshot freezes the target repository git commit, index SQLite
// database, and content-addressed embedding cache so subsequent replays run
// 100% offline with identical real vectors and zero API drift.
package eval

import (
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
)

// ReplayMode controls whether an offline replay reads a frozen index database
// directly or rebuilds the index from scratch using frozen embeddings.
type ReplayMode string

const (
	// ReplayModeQuery replays retrieval, graph expansion, and packing against a
	// read-only copy of the snapshot's index.db (with auto_index disabled).
	ReplayModeQuery ReplayMode = "query"
	// ReplayModeFull rebuilds the SQLite index from the pinned git commit using
	// the snapshot's frozen embeddings.db (fail-on-miss) and runs all queries.
	ReplayModeFull ReplayMode = "full"
)

// Suite defines a declarative collection of labeled evaluation queries and
// execution budgets loaded from YAML.
type Suite struct {
	Name        string            `yaml:"name" json:"name"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Repos       map[string]string `yaml:"repos,omitempty" json:"repos,omitempty"`
	Budgets     []int             `yaml:"budgets,omitempty" json:"budgets,omitempty"`
	Depths      []int             `yaml:"depths,omitempty" json:"depths,omitempty"`
	Ignore      []string          `yaml:"ignore,omitempty" json:"ignore,omitempty"`
	Cases       []Case            `yaml:"cases" json:"cases"`
}

// Case defines a single natural-language work item, stack trace, or negative
// query together with ground-truth symbol, collaborator, file, and anti-target labels.
type Case struct {
	ID                    string   `yaml:"id" json:"id"`
	Archetype             string   `yaml:"archetype" json:"archetype"`
	Query                 string   `yaml:"query" json:"query"`
	MustHaveSymbols       []string `yaml:"must_have_symbols,omitempty" json:"must_have_symbols,omitempty"`
	MustHaveCollaborators []string `yaml:"must_have_collaborators,omitempty" json:"must_have_collaborators,omitempty"`
	MustHaveFiles         []string `yaml:"must_have_files,omitempty" json:"must_have_files,omitempty"`
	AntiTargets           []string `yaml:"anti_targets,omitempty" json:"anti_targets,omitempty"`
	Depth                 *int     `yaml:"depth,omitempty" json:"depth,omitempty"`
}

// RepoSnapshot pins one member repository's canonical root and git commit SHA
// inside a composite multi-repo SnapshotManifest.
type RepoSnapshot struct {
	Root   string `json:"root"`
	Commit string `json:"commit"`
}

// SnapshotManifest captures the immutable provenance required to deterministically
// replay a recorded evaluation state offline (single-repo or composite multi-repo).
type SnapshotManifest struct {
	ID           domain.ID               `json:"id"`
	CreatedAt    string                  `json:"created_at"`
	SuiteName    string                  `json:"suite_name"`
	RepoRoot     string                  `json:"repo_root"`
	RepoCommit   string                  `json:"repo_commit"`
	Repos        map[string]RepoSnapshot `json:"repos,omitempty"`
	ToolCommit   string                  `json:"tool_commit,omitempty"`
	ProviderName string                  `json:"provider_name"`
	ModelID      string                  `json:"model_id"`
	Dimensions   int                     `json:"dimensions"`
	Ignore       []string                `json:"ignore,omitempty"`
	Budgets      []int                   `json:"budgets"`
	Depths       []int                   `json:"depths"`
}

// RankedItem represents one ranked symbol candidate returned by a retrieval arm.
type RankedItem struct {
	QualifiedName string  `json:"qualified_name"`
	FilePath      string  `json:"file_path"`
	Score         float64 `json:"score"`
}

// IRMetrics summarizes standard ranked-retrieval metrics over must_have_symbols.
type IRMetrics struct {
	RecallAt10 float64 `json:"recall_at_10"`
	RecallAt30 float64 `json:"recall_at_30"`
	MRR        float64 `json:"mrr"`
	NDCGAt10   float64 `json:"ndcg_at_10"`
}

// BudgetMetrics measures packing quality, token discipline, and contamination
// for one (budget, compact) configuration.
type BudgetMetrics struct {
	Tier1Recall       float64 `json:"tier1_recall"`
	CollabRecall      float64 `json:"collab_recall"`
	FileRecall        float64 `json:"file_recall"`
	AntiTargetRate    float64 `json:"anti_target_rate"`
	BudgetAdhered     bool    `json:"budget_adhered"`
	BudgetAdhereRate  float64 `json:"budget_adhere_rate"`
	EstimatorTokens   int     `json:"estimator_tokens,omitempty"`
	ReferenceTokens   int     `json:"reference_tokens,omitempty"`
	EstimatorDriftPct float64 `json:"estimator_drift_pct"`
	RedundancyRatio   float64 `json:"redundancy_ratio"`
}

// CaseReport records full diagnostic and scoring results for one evaluation case.
type CaseReport struct {
	CaseID           string                   `json:"case_id"`
	Archetype        string                   `json:"archetype"`
	IsNegative       bool                     `json:"is_negative"`
	HasSymbols       bool                     `json:"has_symbols"`
	HasCollaborators bool                     `json:"has_collaborators"`
	HasFiles         bool                     `json:"has_files"`
	HasAntiTargets   bool                     `json:"has_anti_targets"`
	QueryMS          float64                  `json:"query_ms"`
	VectorOnly       IRMetrics                `json:"vector_only"`
	FTSOnly          IRMetrics                `json:"fts_only"`
	Hybrid           IRMetrics                `json:"hybrid"`
	GraphDeltaRecall float64                  `json:"graph_delta_recall"`
	GraphNoiseRate   float64                  `json:"graph_noise_rate"`
	Budgets          map[string]BudgetMetrics `json:"budgets"`
	TopHybridSymbols []string                 `json:"top_hybrid_symbols,omitempty"`
	MissingTier1     []string                 `json:"missing_tier1,omitempty"`
	MissingCollabs   []string                 `json:"missing_collabs,omitempty"`
}

// AggregateMetrics averages metrics across all labeled cases in a suite run.
type AggregateMetrics struct {
	CaseCount         int                      `json:"case_count"`
	PositiveCaseCount int                      `json:"positive_case_count"`
	NegativeCaseCount int                      `json:"negative_case_count"`
	VectorOnly        IRMetrics                `json:"vector_only"`
	FTSOnly           IRMetrics                `json:"fts_only"`
	Hybrid            IRMetrics                `json:"hybrid"`
	GraphDeltaRecall  float64                  `json:"graph_delta_recall"`
	GraphNoiseRate    float64                  `json:"graph_noise_rate"`
	Budgets           map[string]BudgetMetrics `json:"budgets"`
	P50QueryMS        float64                  `json:"p50_query_ms"`
	P95QueryMS        float64                  `json:"p95_query_ms"`
}

// OperationalReport verifies incremental indexing, orphan cleanup, privacy
// fail-closed enforcement, and zero-footprint repository cleanliness.
type OperationalReport struct {
	BodyEditEmbedCalls     int  `json:"body_edit_embed_calls"`
	DeletedFileOrphanFTS   int  `json:"deleted_file_orphan_fts"`
	DeletedFileOrphanVec   int  `json:"deleted_file_orphan_vec"`
	RemoteBlockedByDefault bool `json:"remote_blocked_by_default"`
	TargetRepoUntouched    bool `json:"target_repo_untouched"`
}

// LanguageEvalStats reports static parser and edge-resolver accuracy for one language.
type LanguageEvalStats struct {
	Language            domain.Language `json:"language"`
	SymbolsParsed       int             `json:"symbols_parsed"`
	UndocumentedSymbols int             `json:"undocumented_symbols"`
	ExpectedEdges       int             `json:"expected_edges"`
	MatchedEdges        int             `json:"matched_edges"`
	FalseEdges          int             `json:"false_edges"`
	CompressionRatio    float64         `json:"compression_ratio"`
}

// StaticParserReport aggregates Layer 2 static AST and edge resolution metrics.
type StaticParserReport struct {
	Languages                []LanguageEvalStats `json:"languages"`
	EdgePrecision            float64             `json:"edge_precision"`
	EdgeRecall               float64             `json:"edge_recall"`
	ForbiddenCollisions      int                 `json:"forbidden_collisions"`
	UndocumentedCoverageRate float64             `json:"undocumented_coverage_rate"`
	SkeletonCompressionRatio float64             `json:"skeleton_compression_ratio"`
}

// RunReport is the top-level serialized artifact emitted by Record and Replay.
type RunReport struct {
	RunID        domain.ID           `json:"run_id"`
	SnapshotID   domain.ID           `json:"snapshot_id"`
	Mode         string              `json:"mode"`
	Manifest     SnapshotManifest    `json:"manifest"`
	Summary      AggregateMetrics    `json:"summary"`
	Cases        []CaseReport        `json:"cases"`
	Operational  *OperationalReport  `json:"operational,omitempty"`
	StaticParser *StaticParserReport `json:"static_parser,omitempty"`
}

// DiffThresholds configures maximum tolerated metric drops before DiffReports
// flags a regression.
type DiffThresholds struct {
	MaxRecallDrop     float64 `json:"max_recall_drop"`
	MaxMRRDrop        float64 `json:"max_mrr_drop"`
	MaxTier1Drop      float64 `json:"max_tier1_drop"`
	MaxCollabDrop     float64 `json:"max_collab_drop"`
	MaxAntiTargetRise float64 `json:"max_anti_target_rise"`
}

// MetricDelta captures one baseline-vs-candidate metric comparison.
type MetricDelta struct {
	Name      string  `json:"name"`
	Baseline  float64 `json:"baseline"`
	Candidate float64 `json:"candidate"`
	Delta     float64 `json:"delta"`
	Regressed bool    `json:"regressed"`
}

// DiffResult summarizes all metric deltas and any detected regressions.
type DiffResult struct {
	HasRegression bool          `json:"has_regression"`
	Deltas        []MetricDelta `json:"deltas"`
	Regressions   []MetricDelta `json:"regressions,omitempty"`
}

// RecordOptions configures recording a frozen evaluation state snapshot.
type RecordOptions struct {
	RepoRoot     string
	Commit       string
	SnapshotDir  string
	Suite        Suite
	ProviderName string
	Embedder     embedder.Embedder
	// SeedCachePath optionally seeds the snapshot's embeddings.db from an existing
	// shared cache so previously embedded symbols do not hit the provider again.
	SeedCachePath   string
	IncludeOperEval bool
	IncludeStatic   bool
}

// ReplayOptions configures offline replay against a previously recorded snapshot.
type ReplayOptions struct {
	RepoRoot        string
	SnapshotDir     string
	Suite           Suite
	Mode            ReplayMode
	IncludeOperEval bool
	IncludeStatic   bool
}
