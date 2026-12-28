// Package indexer orchestrates incremental repository walking, Tree-sitter AST
// parsing, content-addressed embedding reuse, transactional SQLite storage, and
// cross-file edge resolution.
package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"softwares.drimotta.dev/ctx-builder/internal/contracts"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

// Options configures a single indexing pass over a repository worktree.
type Options struct {
	RepoRoot    string
	ExtraIgnore []string
	Full        bool
}

// Summary reports counts produced by an indexing pass.
type Summary struct {
	FilesScanned   int
	FilesIndexed   int
	FilesSkipped   int
	FilesPruned    int
	SymbolsIndexed int
	EdgesResolved  int
}

// Runner coordinates parsing, embedding, and persistence for a repository index.
type Runner struct {
	registry *parser.Registry
	store    store.Store
	embedder embedder.Embedder
}

// New constructs an incremental indexing Runner.
func New(registry *parser.Registry, st store.Store, emb embedder.Embedder) *Runner {
	return &Runner{
		registry: registry,
		store:    st,
		embedder: emb,
	}
}

// Index incrementally synchronizes the target repository worktree into the store.
// Unchanged files skip disk reads via (mtime, byte_size) checks and skip parsing
// via SHA-256 content hashes; body-only symbol edits still reuse cached vectors
// whenever the symbol's EmbedHash is unchanged.
func (r *Runner) Index(ctx context.Context, opts Options) (Summary, error) {
	walked, err := parser.WalkRepo(opts.RepoRoot, opts.ExtraIgnore, r.registry)
	if err != nil {
		return Summary{}, fmt.Errorf("walk repo %q: %w", opts.RepoRoot, err)
	}

	existingFiles, err := r.store.ListFiles(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("list indexed files: %w", err)
	}
	existingByPath := make(map[string]domain.File, len(existingFiles))
	for _, f := range existingFiles {
		existingByPath[f.Path] = f
	}

	activePaths := make(map[string]struct{}, len(walked))
	for _, wf := range walked {
		activePaths[wf.RelPath] = struct{}{}
	}

	pruned, err := r.store.DeleteFilesNotIn(ctx, activePaths)
	if err != nil {
		return Summary{}, fmt.Errorf("prune removed files: %w", err)
	}

	sum := Summary{
		FilesScanned: len(walked),
		FilesPruned:  pruned,
	}

	repoNameHint := inferRepoNameHint(opts.RepoRoot)
	modelID := r.embedder.ModelID()
	for _, wf := range walked {
		if err := ctx.Err(); err != nil {
			return sum, err
		}

		prev, exists := existingByPath[wf.RelPath]
		if !opts.Full && exists && prev.MtimeNS == wf.MtimeNS && prev.ByteSize == wf.ByteSize {
			sum.FilesSkipped++
			continue
		}

		rawBytes, err := os.ReadFile(wf.AbsPath)
		if err != nil {
			return sum, fmt.Errorf("read %q: %w", wf.RelPath, err)
		}
		contentHash := parser.ComputeContentHash(rawBytes)
		if !opts.Full && exists && prev.ContentHash == contentHash {
			sum.FilesSkipped++
			continue
		}

		parsed, err := r.registry.ParseFile(wf.RelPath, rawBytes)
		if err != nil {
			return sum, fmt.Errorf("parse %q: %w", wf.RelPath, err)
		}

		fileID, err := domain.NewID()
		if err != nil {
			return sum, err
		}

		symbols := make([]domain.Symbol, len(parsed.Symbols))
		embedTexts := make([]string, len(parsed.Symbols))
		for i, ps := range parsed.Symbols {
			symID, err := domain.NewID()
			if err != nil {
				return sum, err
			}
			sym := ps.Symbol
			sym.ID = symID
			sym.FileID = fileID
			embedText := sym.EmbeddingText(wf.RelPath)
			sym.EmbedHash = parser.ComputeEmbedHash(modelID, embedText)
			symbols[i] = sym
			embedTexts[i] = embedText
		}

		// Link intra-file parent symbols now that every symbol has a UUIDv7 ID.
		for i, ps := range parsed.Symbols {
			if ps.ParentIndex >= 0 && ps.ParentIndex < len(symbols) {
				symbols[i].ParentSymbolID = symbols[ps.ParentIndex].ID
			}
		}

		var vectors map[domain.ID][]float32
		if len(embedTexts) > 0 {
			vecs, err := r.embedder.Embed(ctx, embedTexts)
			if err != nil {
				return sum, fmt.Errorf("embed symbols for %q: %w", wf.RelPath, err)
			}
			vectors = make(map[domain.ID][]float32, len(symbols))
			for i, sym := range symbols {
				vectors[sym.ID] = vecs[i]
			}
		}

		edges := make([]domain.Edge, 0, len(parsed.Edges))
		for _, re := range parsed.Edges {
			if re.FromSymbolIndex < 0 || re.FromSymbolIndex >= len(symbols) {
				continue
			}
			edgeID, err := domain.NewID()
			if err != nil {
				return sum, err
			}
			edges = append(edges, domain.Edge{
				ID:           edgeID,
				FromSymbolID: symbols[re.FromSymbolIndex].ID,
				ToName:       re.ToName,
				Kind:         re.Kind,
				Confidence:   re.Confidence,
			})
		}

		extractedContracts := contracts.Extract(wf.RelPath, wf.Language, rawBytes, symbols, repoNameHint)
		for i := range extractedContracts {
			cid, err := domain.NewID()
			if err != nil {
				return sum, err
			}
			extractedContracts[i].ID = cid
		}

		repl := store.FileReplacement{
			File: domain.File{
				ID:          fileID,
				Path:        wf.RelPath,
				Language:    wf.Language,
				ContentHash: contentHash,
				MtimeNS:     wf.MtimeNS,
				ByteSize:    wf.ByteSize,
				IndexedAt:   time.Now().Unix(),
			},
			Skeleton:  parsed.Skeleton,
			Imports:   parsed.Imports,
			Symbols:   symbols,
			Edges:     edges,
			Contracts: extractedContracts,
			Vectors:   vectors,
		}

		if err := r.store.ReplaceFile(ctx, repl); err != nil {
			return sum, fmt.Errorf("store %q: %w", wf.RelPath, err)
		}
		sum.FilesIndexed++
		sum.SymbolsIndexed += len(symbols)
	}

	if err := r.store.SetMeta(ctx, "repo_root", opts.RepoRoot); err != nil {
		return sum, err
	}
	if err := r.store.SetMeta(ctx, "embedding_model", modelID); err != nil {
		return sum, err
	}

	if sum.FilesIndexed > 0 || sum.FilesPruned > 0 || opts.Full {
		resolved, err := ResolveEdges(ctx, r.store)
		if err != nil {
			return sum, fmt.Errorf("resolve cross-file edges: %w", err)
		}
		sum.EdgesResolved = resolved
	}

	return sum, nil
}

// CountStale returns how many files in repoRoot are new, modified, or deleted
// compared to the current SQLite index.
func (r *Runner) CountStale(ctx context.Context, repoRoot string, extraIgnore []string) (int, error) {
	walked, err := parser.WalkRepo(repoRoot, extraIgnore, r.registry)
	if err != nil {
		return 0, err
	}
	indexed, err := r.store.ListFiles(ctx)
	if err != nil {
		return 0, err
	}
	indexedByPath := make(map[string]domain.File, len(indexed))
	for _, f := range indexed {
		indexedByPath[f.Path] = f
	}

	stale := 0
	seen := make(map[string]struct{}, len(walked))
	for _, wf := range walked {
		seen[wf.RelPath] = struct{}{}
		prev, ok := indexedByPath[wf.RelPath]
		if !ok || prev.MtimeNS != wf.MtimeNS || prev.ByteSize != wf.ByteSize {
			stale++
		}
	}
	for _, f := range indexed {
		if _, ok := seen[f.Path]; !ok {
			stale++
		}
	}
	return stale, nil
}

// inferRepoNameHint extracts a meaningful binary/crate name for CLI contract
// extraction (preferring the parent folder when RepoRoot ends in `/src`).
func inferRepoNameHint(repoRoot string) string {
	clean := filepath.Clean(repoRoot)
	base := filepath.Base(clean)
	if strings.EqualFold(base, "src") {
		parent := filepath.Base(filepath.Dir(clean))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			return parent
		}
	}
	return base
}
