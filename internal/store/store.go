// Package store defines the persistence interfaces and embedded SQLite backend
// (relational AST graph, FTS5 BM25 lexical index, sqlite-vec cosine search, and
// shared content-addressed embedding cache).
package store

import (
	"context"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

// SymbolRecord joins a Symbol with its owning file's relative path and language.
type SymbolRecord struct {
	Symbol   domain.Symbol
	FilePath string
	Language domain.Language
}

// SearchHit pairs a matched symbol ID with a higher-is-better relevance score.
type SearchHit struct {
	SymbolID domain.ID
	Score    float64
}

// FileReplacement bundles every AST and vector artifact for a single source file
// to be committed atomically in one transaction.
type FileReplacement struct {
	File      domain.File
	Skeleton  string
	Imports   []string
	Symbols   []domain.Symbol
	Edges     []domain.Edge
	Contracts []domain.Contract
	Vectors   map[domain.ID][]float32
}

// Stats summarizes the health and coverage of a repository index database.
type Stats struct {
	Files             int
	Symbols           int
	DocumentedSymbols int
	Edges             int
	Vectors           int
}

// Store is the storage contract consumed by the indexer, retriever, graph expander,
// and packer.
type Store interface {
	Close() error
	GetMeta(ctx context.Context, key string) (string, bool, error)
	SetMeta(ctx context.Context, key, value string) error
	ListFiles(ctx context.Context) ([]domain.File, error)
	GetFileByPath(ctx context.Context, path string) (domain.File, bool, error)
	ReplaceFile(ctx context.Context, repl FileReplacement) error
	DeleteFilesNotIn(ctx context.Context, activePaths map[string]struct{}) (int, error)
	ListSymbolsByFile(ctx context.Context, fileID domain.ID) ([]domain.Symbol, error)
	ListAllSymbols(ctx context.Context) ([]SymbolRecord, error)
	GetSymbolsByIDs(ctx context.Context, ids []domain.ID) ([]SymbolRecord, error)
	GetFileSkeleton(ctx context.Context, filePath string) (domain.FileSkeleton, bool, error)
	ListFileImports(ctx context.Context) (map[string][]string, error)
	ListEdgesFrom(ctx context.Context, symbolIDs []domain.ID) ([]domain.Edge, error)
	ListEdgesTo(ctx context.Context, symbolIDs []domain.ID) ([]domain.Edge, error)
	ListAllEdges(ctx context.Context) ([]domain.Edge, error)
	ListContractsBySymbols(ctx context.Context, symbolIDs []domain.ID) ([]domain.Contract, error)
	ListAllContracts(ctx context.Context) ([]domain.Contract, error)
	UpdateEdgeTargets(ctx context.Context, resolved map[domain.ID]domain.ID) error
	SearchFTS(ctx context.Context, query string, limit int) ([]SearchHit, error)
	SearchVector(ctx context.Context, queryVec []float32, limit int) ([]SearchHit, error)
	Stats(ctx context.Context) (Stats, error)
}

// EmbeddingCache stores content-addressed vectors across repositories and sibling
// git worktrees, keyed by (modelID, embedHash).
type EmbeddingCache interface {
	Get(ctx context.Context, modelID, embedHash string) ([]float32, bool, error)
	Put(ctx context.Context, modelID, embedHash string, vector []float32) error
	Close() error
}
