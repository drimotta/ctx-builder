package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	vec "github.com/asg017/sqlite-vec-go-bindings/cgo"
	_ "github.com/mattn/go-sqlite3"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

var sqliteVecOnce sync.Once

// SQLiteStore implements Store using a single embedded SQLite database with FTS5
// and sqlite-vec virtual tables.
type SQLiteStore struct {
	db         *sql.DB
	dimensions int
}

// OpenSQLite opens (or creates) the SQLite index database at dbPath and ensures
// the schema matches the requested vector dimensions.
// Passing dimensions == 0 opens an existing database using its recorded
// vector_dimensions metadata (useful for read-only inspection such as `status`).
// Creating parent directories automatically lets external XDG database paths work
// without manual setup.
func OpenSQLite(dbPath string, dimensions int) (*SQLiteStore, error) {
	if dimensions < 0 {
		return nil, fmt.Errorf("vector dimensions must be >= 0, got %d", dimensions)
	}
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create index db directory: %w", err)
		}
	}

	// Register sqlite-vec once per process before opening SQLite connections so
	// every connection automatically loads the vec0 virtual table module.
	sqliteVecOnce.Do(func() {
		vec.Auto()
	})

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = dbPath + "?_foreign_keys=on&_busy_timeout=5000"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dbPath, err)
	}
	// Single connection guarantees consistent :memory: visibility and avoids
	// SQLITE_BUSY contention during transactional file replacement.
	db.SetMaxOpenConns(1)

	s := &SQLiteStore{db: db, dimensions: dimensions}
	if err := s.migrate(dbPath != ":memory:"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SQLiteStore) migrate(enableWAL bool) error {
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		return fmt.Errorf("enable foreign keys: %w", err)
	}
	if enableWAL {
		if _, err := s.db.ExecContext(ctx, `PRAGMA journal_mode = WAL;`); err != nil {
			return fmt.Errorf("enable WAL mode: %w", err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS files (
			id           TEXT PRIMARY KEY,
			path         TEXT NOT NULL UNIQUE,
			language     TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			mtime_ns     INTEGER NOT NULL,
			byte_size    INTEGER NOT NULL,
			indexed_at   INTEGER NOT NULL,
			skeleton     TEXT NOT NULL DEFAULT '',
			imports_json TEXT NOT NULL DEFAULT '[]'
		);`,
		`CREATE TABLE IF NOT EXISTS symbols (
			id                TEXT PRIMARY KEY,
			file_id           TEXT NOT NULL REFERENCES files(id) ON DELETE CASCADE,
			parent_symbol_id  TEXT REFERENCES symbols(id) ON DELETE CASCADE,
			kind              TEXT NOT NULL,
			name              TEXT NOT NULL,
			qualified_name    TEXT NOT NULL,
			signature         TEXT NOT NULL,
			doc_comment       TEXT NOT NULL DEFAULT '',
			rationale_comment TEXT NOT NULL DEFAULT '',
			start_line        INTEGER NOT NULL,
			end_line          INTEGER NOT NULL,
			start_byte        INTEGER NOT NULL,
			end_byte          INTEGER NOT NULL,
			ast_hash          TEXT NOT NULL,
			embed_hash        TEXT NOT NULL,
			token_estimate    INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_symbols_file_id ON symbols(file_id);`,
		`CREATE INDEX IF NOT EXISTS idx_symbols_name ON symbols(name);`,
		`CREATE TABLE IF NOT EXISTS edges (
			id              TEXT PRIMARY KEY,
			from_symbol_id  TEXT NOT NULL REFERENCES symbols(id) ON DELETE CASCADE,
			to_symbol_id    TEXT REFERENCES symbols(id) ON DELETE SET NULL,
			to_name         TEXT NOT NULL,
			kind            TEXT NOT NULL,
			confidence      REAL NOT NULL DEFAULT 1.0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_edges_from ON edges(from_symbol_id);`,
		`CREATE INDEX IF NOT EXISTS idx_edges_to ON edges(to_symbol_id);`,
		`CREATE TABLE IF NOT EXISTS contracts (
			id         TEXT PRIMARY KEY,
			symbol_id  TEXT NOT NULL REFERENCES symbols(id) ON DELETE CASCADE,
			direction  TEXT NOT NULL,
			protocol   TEXT NOT NULL,
			key        TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_contracts_symbol ON contracts(symbol_id);`,
		`CREATE INDEX IF NOT EXISTS idx_contracts_lookup ON contracts(protocol, key, direction);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS symbols_fts USING fts5(
			symbol_id UNINDEXED,
			file_path,
			qualified_name,
			signature,
			doc_comment,
			rationale_comment,
			tokenize = "unicode61 tokenchars '_'"
		);`,
		`CREATE TABLE IF NOT EXISTS symbol_vectors (
			rowid      INTEGER PRIMARY KEY AUTOINCREMENT,
			symbol_id  TEXT NOT NULL UNIQUE REFERENCES symbols(id) ON DELETE CASCADE,
			embed_hash TEXT NOT NULL
		);`,
	}

	for _, stmt := range ddl {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate schema: %w", err)
		}
	}

	// Verify or record vector dimensions before creating the vec0 virtual table.
	existingDims, ok, err := s.GetMeta(ctx, "vector_dimensions")
	if err != nil {
		return err
	}
	if ok {
		parsed, convErr := strconv.Atoi(existingDims)
		if convErr != nil || parsed <= 0 {
			return fmt.Errorf("corrupt vector_dimensions metadata %q", existingDims)
		}
		if s.dimensions == 0 {
			s.dimensions = parsed
		} else if parsed != s.dimensions {
			return fmt.Errorf("index database has vector_dimensions=%s, requested %d (re-run with --full to rebuild)", existingDims, s.dimensions)
		}
	} else {
		if s.dimensions <= 0 {
			return fmt.Errorf("cannot initialize new index database without positive vector dimensions")
		}
		if err := s.SetMeta(ctx, "vector_dimensions", strconv.Itoa(s.dimensions)); err != nil {
			return err
		}
	}

	vecDDL := fmt.Sprintf(
		`CREATE VIRTUAL TABLE IF NOT EXISTS vec_symbols USING vec0(embedding float[%d] distance_metric=cosine);`,
		s.dimensions,
	)
	if _, err := s.db.ExecContext(ctx, vecDDL); err != nil {
		return fmt.Errorf("create vec_symbols virtual table: %w", err)
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// GetMeta retrieves a metadata key from the index database.
func (s *SQLiteStore) GetMeta(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get meta %q: %w", key, err)
	}
	return val, true, nil
}

// SetMeta upserts a metadata key/value pair.
func (s *SQLiteStore) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("set meta %q: %w", key, err)
	}
	return nil
}

// ListFiles returns all indexed files ordered by path.
func (s *SQLiteStore) ListFiles(ctx context.Context) ([]domain.File, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, path, language, content_hash, mtime_ns, byte_size, indexed_at FROM files ORDER BY path`,
	)
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	defer rows.Close()

	var out []domain.File
	for rows.Next() {
		var f domain.File
		var id, lang string
		if err := rows.Scan(&id, &f.Path, &lang, &f.ContentHash, &f.MtimeNS, &f.ByteSize, &f.IndexedAt); err != nil {
			return nil, fmt.Errorf("scan file: %w", err)
		}
		f.ID = domain.ID(id)
		f.Language = domain.Language(lang)
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFileByPath looks up a single file record by repo-relative POSIX path.
func (s *SQLiteStore) GetFileByPath(ctx context.Context, path string) (domain.File, bool, error) {
	var f domain.File
	var id, lang string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, path, language, content_hash, mtime_ns, byte_size, indexed_at FROM files WHERE path = ?`,
		path,
	).Scan(&id, &f.Path, &lang, &f.ContentHash, &f.MtimeNS, &f.ByteSize, &f.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.File{}, false, nil
	}
	if err != nil {
		return domain.File{}, false, fmt.Errorf("get file %q: %w", path, err)
	}
	f.ID = domain.ID(id)
	f.Language = domain.Language(lang)
	return f, true, nil
}

// ReplaceFile atomically replaces a file and all of its symbols, edges, FTS5 rows,
// and vec_symbols entries inside one SQLite transaction.
func (s *SQLiteStore) ReplaceFile(ctx context.Context, repl FileReplacement) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace file tx: %w", err)
	}
	defer tx.Rollback()

	// Delete any prior version of this file along with virtual-table entries
	// (FTS5 and vec0 do not participate in ON DELETE CASCADE).
	if err := deleteFileByPathTx(ctx, tx, repl.File.Path); err != nil {
		return err
	}

	importsBytes, err := json.Marshal(repl.Imports)
	if err != nil {
		return fmt.Errorf("marshal imports: %w", err)
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO files(id, path, language, content_hash, mtime_ns, byte_size, indexed_at, skeleton, imports_json)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repl.File.ID.String(),
		repl.File.Path,
		string(repl.File.Language),
		repl.File.ContentHash,
		repl.File.MtimeNS,
		repl.File.ByteSize,
		repl.File.IndexedAt,
		repl.Skeleton,
		string(importsBytes),
	)
	if err != nil {
		return fmt.Errorf("insert file %q: %w", repl.File.Path, err)
	}

	for _, sym := range repl.Symbols {
		var parentID any
		if !sym.ParentSymbolID.IsZero() {
			parentID = sym.ParentSymbolID.String()
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO symbols(
				id, file_id, parent_symbol_id, kind, name, qualified_name, signature,
				doc_comment, rationale_comment, start_line, end_line, start_byte, end_byte,
				ast_hash, embed_hash, token_estimate
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sym.ID.String(),
			sym.FileID.String(),
			parentID,
			string(sym.Kind),
			sym.Name,
			sym.QualifiedName,
			sym.Signature,
			sym.DocComment,
			sym.RationaleComment,
			sym.StartLine,
			sym.EndLine,
			sym.StartByte,
			sym.EndByte,
			sym.ASTHash,
			sym.EmbedHash,
			sym.TokenEstimate,
		)
		if err != nil {
			return fmt.Errorf("insert symbol %q: %w", sym.QualifiedName, err)
		}

		// Append CamelCase and snake_case sub-tokens to the FTS5 qualified_name
		// column (without altering symbols.qualified_name) so lexical queries
		// match undocumented multi-word identifiers like runQueryPipeline or
		// TestCachedEmbedder... alongside exact identifier lookups.
		_, err = tx.ExecContext(ctx,
			`INSERT INTO symbols_fts(symbol_id, file_path, qualified_name, signature, doc_comment, rationale_comment)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			sym.ID.String(),
			repl.File.Path,
			expandFTSIdentifierText(sym.QualifiedName),
			sym.Signature,
			sym.DocComment,
			sym.RationaleComment,
		)
		if err != nil {
			return fmt.Errorf("insert fts symbol %q: %w", sym.QualifiedName, err)
		}

		if vector, ok := repl.Vectors[sym.ID]; ok && len(vector) > 0 {
			if len(vector) != s.dimensions {
				return fmt.Errorf("symbol %q vector length %d != store dimensions %d", sym.QualifiedName, len(vector), s.dimensions)
			}
			res, err := tx.ExecContext(ctx,
				`INSERT INTO symbol_vectors(symbol_id, embed_hash) VALUES(?, ?)`,
				sym.ID.String(),
				sym.EmbedHash,
			)
			if err != nil {
				return fmt.Errorf("insert symbol_vectors %q: %w", sym.QualifiedName, err)
			}
			rowID, err := res.LastInsertId()
			if err != nil {
				return fmt.Errorf("last insert id for symbol_vectors: %w", err)
			}
			blob, err := vec.SerializeFloat32(vector)
			if err != nil {
				return fmt.Errorf("serialize float32 vector: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO vec_symbols(rowid, embedding) VALUES(?, ?)`,
				rowID,
				blob,
			); err != nil {
				return fmt.Errorf("insert vec_symbols %q: %w", sym.QualifiedName, err)
			}
		}
	}

	for _, edge := range repl.Edges {
		var toID any
		if !edge.ToSymbolID.IsZero() {
			toID = edge.ToSymbolID.String()
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO edges(id, from_symbol_id, to_symbol_id, to_name, kind, confidence)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			edge.ID.String(),
			edge.FromSymbolID.String(),
			toID,
			edge.ToName,
			string(edge.Kind),
			edge.Confidence,
		)
		if err != nil {
			return fmt.Errorf("insert edge %q -> %q: %w", edge.FromSymbolID, edge.ToName, err)
		}
	}

	for _, c := range repl.Contracts {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO contracts(id, symbol_id, direction, protocol, key)
			 VALUES(?, ?, ?, ?, ?)`,
			c.ID.String(),
			c.SymbolID.String(),
			string(c.Direction),
			string(c.Protocol),
			c.Key,
		)
		if err != nil {
			return fmt.Errorf("insert contract %q (%s:%s): %w", c.SymbolID, c.Protocol, c.Key, err)
		}
	}

	return tx.Commit()
}

// DeleteFilesNotIn removes any indexed files absent from activePaths along with
// their symbols, edges, FTS5 entries, and vectors.
func (s *SQLiteStore) DeleteFilesNotIn(ctx context.Context, activePaths map[string]struct{}) (int, error) {
	files, err := s.ListFiles(ctx)
	if err != nil {
		return 0, err
	}

	var stale []string
	for _, f := range files {
		if _, ok := activePaths[f.Path]; !ok {
			stale = append(stale, f.Path)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin prune tx: %w", err)
	}
	defer tx.Rollback()

	for _, p := range stale {
		if err := deleteFileByPathTx(ctx, tx, p); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(stale), nil
}

func deleteFileByPathTx(ctx context.Context, tx *sql.Tx, filePath string) error {
	var fileID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM files WHERE path = ?`, filePath).Scan(&fileID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup file %q for delete: %w", filePath, err)
	}

	// Clean vec_symbols and symbols_fts before cascading delete removes symbols/symbol_vectors.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM vec_symbols WHERE rowid IN (
			SELECT sv.rowid FROM symbol_vectors sv
			JOIN symbols sym ON sym.id = sv.symbol_id
			WHERE sym.file_id = ?
		)`, fileID,
	); err != nil {
		return fmt.Errorf("delete vec_symbols for %q: %w", filePath, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM symbols_fts WHERE symbol_id IN (SELECT id FROM symbols WHERE file_id = ?)`,
		fileID,
	); err != nil {
		return fmt.Errorf("delete symbols_fts for %q: %w", filePath, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM files WHERE id = ?`, fileID); err != nil {
		return fmt.Errorf("delete file %q: %w", filePath, err)
	}
	return nil
}

// ListSymbolsByFile returns all symbols belonging to fileID ordered by start line.
func (s *SQLiteStore) ListSymbolsByFile(ctx context.Context, fileID domain.ID) ([]domain.Symbol, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, file_id, parent_symbol_id, kind, name, qualified_name, signature,
		        doc_comment, rationale_comment, start_line, end_line, start_byte, end_byte,
		        ast_hash, embed_hash, token_estimate
		 FROM symbols WHERE file_id = ? ORDER BY start_line`,
		fileID.String(),
	)
	if err != nil {
		return nil, fmt.Errorf("list symbols by file: %w", err)
	}
	defer rows.Close()

	var out []domain.Symbol
	for rows.Next() {
		sym, err := scanSymbol(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sym)
	}
	return out, rows.Err()
}

// ListAllSymbols returns every indexed symbol joined with its file path and language.
func (s *SQLiteStore) ListAllSymbols(ctx context.Context) ([]SymbolRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.file_id, s.parent_symbol_id, s.kind, s.name, s.qualified_name, s.signature,
		        s.doc_comment, s.rationale_comment, s.start_line, s.end_line, s.start_byte, s.end_byte,
		        s.ast_hash, s.embed_hash, s.token_estimate, f.path, f.language
		 FROM symbols s
		 JOIN files f ON f.id = s.file_id
		 ORDER BY f.path, s.start_line`,
	)
	if err != nil {
		return nil, fmt.Errorf("list all symbols: %w", err)
	}
	defer rows.Close()

	var out []SymbolRecord
	for rows.Next() {
		rec, err := scanSymbolRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetSymbolsByIDs loads symbol records for the requested IDs.
func (s *SQLiteStore) GetSymbolsByIDs(ctx context.Context, ids []domain.ID) ([]SymbolRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders, args := idPlaceholders(ids)
	query := fmt.Sprintf(
		`SELECT s.id, s.file_id, s.parent_symbol_id, s.kind, s.name, s.qualified_name, s.signature,
		        s.doc_comment, s.rationale_comment, s.start_line, s.end_line, s.start_byte, s.end_byte,
		        s.ast_hash, s.embed_hash, s.token_estimate, f.path, f.language
		 FROM symbols s
		 JOIN files f ON f.id = s.file_id
		 WHERE s.id IN (%s)`, placeholders,
	)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get symbols by ids: %w", err)
	}
	defer rows.Close()

	var out []SymbolRecord
	for rows.Next() {
		rec, err := scanSymbolRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetFileSkeleton loads the stored AST skeleton for filePath.
func (s *SQLiteStore) GetFileSkeleton(ctx context.Context, filePath string) (domain.FileSkeleton, bool, error) {
	var lang, skel string
	err := s.db.QueryRowContext(ctx,
		`SELECT language, skeleton FROM files WHERE path = ?`, filePath,
	).Scan(&lang, &skel)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FileSkeleton{}, false, nil
	}
	if err != nil {
		return domain.FileSkeleton{}, false, fmt.Errorf("get file skeleton %q: %w", filePath, err)
	}
	return domain.FileSkeleton{
		FilePath: filePath,
		Language: domain.Language(lang),
		Content:  skel,
	}, true, nil
}

// ListFileImports returns each indexed file's recorded import paths.
func (s *SQLiteStore) ListFileImports(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, imports_json FROM files`)
	if err != nil {
		return nil, fmt.Errorf("list file imports: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]string)
	for rows.Next() {
		var p, raw string
		if err := rows.Scan(&p, &raw); err != nil {
			return nil, err
		}
		var imps []string
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &imps)
		}
		out[p] = imps
	}
	return out, rows.Err()
}

// ListEdgesFrom returns all outgoing edges whose source symbol is in symbolIDs.
func (s *SQLiteStore) ListEdgesFrom(ctx context.Context, symbolIDs []domain.ID) ([]domain.Edge, error) {
	if len(symbolIDs) == 0 {
		return nil, nil
	}
	placeholders, args := idPlaceholders(symbolIDs)
	query := fmt.Sprintf(
		`SELECT id, from_symbol_id, to_symbol_id, to_name, kind, confidence FROM edges WHERE from_symbol_id IN (%s)`,
		placeholders,
	)
	return s.queryEdges(ctx, query, args...)
}

// ListEdgesTo returns all incoming edges whose resolved target symbol is in symbolIDs.
func (s *SQLiteStore) ListEdgesTo(ctx context.Context, symbolIDs []domain.ID) ([]domain.Edge, error) {
	if len(symbolIDs) == 0 {
		return nil, nil
	}
	placeholders, args := idPlaceholders(symbolIDs)
	query := fmt.Sprintf(
		`SELECT id, from_symbol_id, to_symbol_id, to_name, kind, confidence FROM edges WHERE to_symbol_id IN (%s)`,
		placeholders,
	)
	return s.queryEdges(ctx, query, args...)
}

// ListAllEdges returns every edge stored in the index.
func (s *SQLiteStore) ListAllEdges(ctx context.Context) ([]domain.Edge, error) {
	return s.queryEdges(ctx, `SELECT id, from_symbol_id, to_symbol_id, to_name, kind, confidence FROM edges`)
}

// ListContractsBySymbols returns boundary contracts attached to any of symbolIDs.
func (s *SQLiteStore) ListContractsBySymbols(ctx context.Context, symbolIDs []domain.ID) ([]domain.Contract, error) {
	if len(symbolIDs) == 0 {
		return nil, nil
	}
	placeholders, args := idPlaceholders(symbolIDs)
	query := fmt.Sprintf(
		`SELECT id, symbol_id, direction, protocol, key FROM contracts WHERE symbol_id IN (%s) ORDER BY protocol ASC, key ASC, direction ASC, symbol_id ASC`,
		placeholders,
	)
	return s.queryContracts(ctx, query, args...)
}

// ListAllContracts returns every boundary contract stored in the index.
func (s *SQLiteStore) ListAllContracts(ctx context.Context) ([]domain.Contract, error) {
	return s.queryContracts(ctx, `SELECT id, symbol_id, direction, protocol, key FROM contracts ORDER BY protocol ASC, key ASC, direction ASC, symbol_id ASC`)
}

func (s *SQLiteStore) queryContracts(ctx context.Context, query string, args ...any) ([]domain.Contract, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query contracts: %w", err)
	}
	defer rows.Close()

	var out []domain.Contract
	for rows.Next() {
		var id, symID, dir, proto, key string
		if err := rows.Scan(&id, &symID, &dir, &proto, &key); err != nil {
			return nil, err
		}
		out = append(out, domain.Contract{
			ID:        domain.ID(id),
			SymbolID:  domain.ID(symID),
			Direction: domain.ContractDirection(dir),
			Protocol:  domain.ContractProtocol(proto),
			Key:       key,
		})
	}
	return out, rows.Err()
}

// UpdateEdgeTargets batch-updates resolved to_symbol_id references inside one transaction.
func (s *SQLiteStore) UpdateEdgeTargets(ctx context.Context, resolved map[domain.ID]domain.ID) error {
	if len(resolved) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update edges tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `UPDATE edges SET to_symbol_id = ? WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("prepare update edge stmt: %w", err)
	}
	defer stmt.Close()

	for edgeID, targetID := range resolved {
		if _, err := stmt.ExecContext(ctx, targetID.String(), edgeID.String()); err != nil {
			return fmt.Errorf("update edge %s -> %s: %w", edgeID, targetID, err)
		}
	}
	return tx.Commit()
}

// SearchFTS executes a BM25 lexical search over symbols_fts.
// Raw query text is translated read-only into quoted OR terms so punctuation from
// stack traces, Ruby :: scopes, or Go signatures never causes FTS5 syntax errors.
func (s *SQLiteStore) SearchFTS(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	if limit <= 0 {
		return nil, nil
	}
	ftsQuery := buildFTSQuery(query)
	if ftsQuery == "" {
		return nil, nil
	}

	// SQLite bm25() returns negative scores where more negative = better match;
	// negating converts to higher-is-better relevance. Secondary ordering on
	// (file_path, qualified_name, symbol_id) keeps equal-score ties stable across
	// re-indexes so offline eval replays stay deterministic.
	rows, err := s.db.QueryContext(ctx,
		`SELECT symbol_id, -bm25(symbols_fts, 1.5, 3.0, 2.0, 2.5, 2.0) AS score
		 FROM symbols_fts
		 WHERE symbols_fts MATCH ?
		 ORDER BY score DESC, file_path ASC, qualified_name ASC, symbol_id ASC
		 LIMIT ?`,
		ftsQuery, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("search fts5 (%q): %w", ftsQuery, err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var id string
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			return nil, err
		}
		hits = append(hits, SearchHit{SymbolID: domain.ID(id), Score: score})
	}
	return hits, rows.Err()
}

// SearchVector runs a cosine nearest-neighbor query against vec_symbols.
func (s *SQLiteStore) SearchVector(ctx context.Context, queryVec []float32, limit int) ([]SearchHit, error) {
	if limit <= 0 || len(queryVec) == 0 {
		return nil, nil
	}
	if len(queryVec) != s.dimensions {
		return nil, fmt.Errorf("query vector length %d != store dimensions %d", len(queryVec), s.dimensions)
	}
	blob, err := vec.SerializeFloat32(queryVec)
	if err != nil {
		return nil, fmt.Errorf("serialize query vector: %w", err)
	}

	// Join symbols and files for deterministic tie-breaking on equal cosine
	// distances so vec0 rowid order never leaks into ranking or eval replays.
	rows, err := s.db.QueryContext(ctx,
		`SELECT sv.symbol_id, v.distance
		 FROM vec_symbols v
		 JOIN symbol_vectors sv ON sv.rowid = v.rowid
		 JOIN symbols s ON s.id = sv.symbol_id
		 JOIN files f ON f.id = s.file_id
		 WHERE v.embedding MATCH ? AND k = ?
		 ORDER BY v.distance ASC, f.path ASC, s.qualified_name ASC, sv.symbol_id ASC`,
		blob, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("search vec_symbols: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var id string
		var dist float64
		if err := rows.Scan(&id, &dist); err != nil {
			return nil, err
		}
		// Cosine distance in sqlite-vec lies in [0, 2]; 1 - dist gives cosine similarity.
		hits = append(hits, SearchHit{
			SymbolID: domain.ID(id),
			Score:    1.0 - dist,
		})
	}
	return hits, rows.Err()
}

// Stats returns aggregate counts across the index database.
func (s *SQLiteStore) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files`).Scan(&st.Files); err != nil {
		return Stats{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM symbols`).Scan(&st.Symbols); err != nil {
		return Stats{}, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM symbols WHERE TRIM(doc_comment) != '' OR TRIM(rationale_comment) != ''`,
	).Scan(&st.DocumentedSymbols); err != nil {
		return Stats{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges`).Scan(&st.Edges); err != nil {
		return Stats{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM symbol_vectors`).Scan(&st.Vectors); err != nil {
		return Stats{}, err
	}
	return st, nil
}

func (s *SQLiteStore) queryEdges(ctx context.Context, query string, args ...any) ([]domain.Edge, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query edges: %w", err)
	}
	defer rows.Close()

	var out []domain.Edge
	for rows.Next() {
		var id, fromID, toName, kind string
		var toID sql.NullString
		var conf float64
		if err := rows.Scan(&id, &fromID, &toID, &toName, &kind, &conf); err != nil {
			return nil, err
		}
		e := domain.Edge{
			ID:           domain.ID(id),
			FromSymbolID: domain.ID(fromID),
			ToName:       toName,
			Kind:         domain.EdgeKind(kind),
			Confidence:   conf,
		}
		if toID.Valid {
			e.ToSymbolID = domain.ID(toID.String)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func scanSymbol(scanner interface{ Scan(...any) error }) (domain.Symbol, error) {
	var sym domain.Symbol
	var id, fileID, kind string
	var parentID sql.NullString
	err := scanner.Scan(
		&id, &fileID, &parentID, &kind, &sym.Name, &sym.QualifiedName, &sym.Signature,
		&sym.DocComment, &sym.RationaleComment, &sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte,
		&sym.ASTHash, &sym.EmbedHash, &sym.TokenEstimate,
	)
	if err != nil {
		return domain.Symbol{}, err
	}
	sym.ID = domain.ID(id)
	sym.FileID = domain.ID(fileID)
	sym.Kind = domain.SymbolKind(kind)
	if parentID.Valid {
		sym.ParentSymbolID = domain.ID(parentID.String)
	}
	return sym, nil
}

func scanSymbolRecord(scanner interface{ Scan(...any) error }) (SymbolRecord, error) {
	var rec SymbolRecord
	var id, fileID, kind, lang string
	var parentID sql.NullString
	err := scanner.Scan(
		&id, &fileID, &parentID, &kind, &rec.Symbol.Name, &rec.Symbol.QualifiedName, &rec.Symbol.Signature,
		&rec.Symbol.DocComment, &rec.Symbol.RationaleComment, &rec.Symbol.StartLine, &rec.Symbol.EndLine,
		&rec.Symbol.StartByte, &rec.Symbol.EndByte, &rec.Symbol.ASTHash, &rec.Symbol.EmbedHash,
		&rec.Symbol.TokenEstimate, &rec.FilePath, &lang,
	)
	if err != nil {
		return SymbolRecord{}, err
	}
	rec.Symbol.ID = domain.ID(id)
	rec.Symbol.FileID = domain.ID(fileID)
	rec.Symbol.Kind = domain.SymbolKind(kind)
	if parentID.Valid {
		rec.Symbol.ParentSymbolID = domain.ID(parentID.String)
	}
	rec.Language = domain.Language(lang)
	return rec, nil
}

func idPlaceholders(ids []domain.ID) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id.String()
	}
	return strings.Join(placeholders, ","), args
}

// expandFTSIdentifierText preserves qualifiedName verbatim for exact matches
// and appends deduplicated lowercase CamelCase/snake_case sub-tokens so SQLite
// FTS5 unicode61 can match natural-language terms against compound identifiers.
func expandFTSIdentifierText(qualifiedName string) string {
	rawTokens := strings.FieldsFunc(qualifiedName, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	seen := make(map[string]bool)
	var extras []string
	addExtra := func(tok string) {
		low := strings.ToLower(strings.Trim(tok, "_"))
		if len(low) < 2 || seen[low] {
			return
		}
		seen[low] = true
		extras = append(extras, low)
	}
	for _, tok := range rawTokens {
		if strings.Contains(tok, "_") {
			for _, part := range strings.Split(tok, "_") {
				addExtra(part)
			}
		}
		for _, part := range splitCamel(tok) {
			addExtra(part)
		}
	}
	if len(extras) == 0 {
		return qualifiedName
	}
	return qualifiedName + " " + strings.Join(extras, " ")
}

// buildFTSQuery extracts alphanumeric/underscore tokens (plus CamelCase and
// snake_case sub-tokens) into a safe quoted FTS5 OR query without mutating raw.
//
// Scanning the entire raw input and prioritizing code-like tokens (CamelCase,
// snake_case) ahead of general prose prevents noisy leading metadata (timestamps,
// trace IDs, Slack chatter) from exhausting the FTS term cap before reaching
// stack frames or symbol names at the tail of the query.
func buildFTSQuery(raw string) string {
	const maxFTSTerms = 64

	var priority, prose []string
	rawTokens := strings.FieldsFunc(raw, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	for _, tok := range rawTokens {
		clean := strings.Trim(tok, "_")
		if len(clean) < 2 || isNumericOrHexNoise(clean) {
			continue
		}
		camelParts := splitCamel(clean)
		hasSnake := strings.Contains(clean, "_")
		if len(camelParts) > 1 || hasSnake {
			priority = append(priority, clean)
			if hasSnake {
				for _, part := range strings.Split(clean, "_") {
					if !isNumericOrHexNoise(part) {
						priority = append(priority, part)
					}
				}
			}
			for _, part := range camelParts {
				if !isNumericOrHexNoise(part) {
					priority = append(priority, part)
				}
			}
		} else {
			prose = append(prose, clean)
		}
	}

	seen := make(map[string]bool)
	var terms []string
	addTerm := func(tok string) {
		if len(terms) >= maxFTSTerms {
			return
		}
		low := strings.ToLower(strings.Trim(tok, "_"))
		if len(low) < 2 || isFTSStopword(low) || isNumericOrHexNoise(low) || seen[low] {
			return
		}
		seen[low] = true
		terms = append(terms, `"`+strings.ReplaceAll(low, `"`, `""`)+`"`)
	}

	for _, tok := range priority {
		addTerm(tok)
	}
	for _, tok := range prose {
		addTerm(tok)
	}
	return strings.Join(terms, " OR ")
}

// isNumericOrHexNoise identifies pure numbers (timestamps, line numbers, ports)
// and long hexadecimal hashes (trace IDs, SHA digests) that waste FTS5 OR slots.
func isNumericOrHexNoise(tok string) bool {
	if tok == "" {
		return true
	}
	allDigits := true
	allHex := true
	hasDigit := false
	for _, r := range tok {
		if !unicode.IsDigit(r) {
			allDigits = false
		} else {
			hasDigit = true
		}
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
		if !isHex {
			allHex = false
		}
	}
	if allDigits {
		return true
	}
	// Long mixed hex strings (>=8 chars containing at least one digit) are almost
	// always trace IDs, UUID segments, or SHA digests rather than code words.
	return len(tok) >= 8 && allHex && hasDigit
}

func splitCamel(s string) []string {
	var parts []string
	runes := []rune(s)
	start := 0
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			parts = append(parts, string(runes[start:i]))
			start = i
		}
	}
	if start > 0 && start < len(runes) {
		parts = append(parts, string(runes[start:]))
	}
	return parts
}

func isFTSStopword(w string) bool {
	switch w {
	case "the", "and", "for", "with", "that", "this", "from", "into", "when", "then",
		"after", "before", "about", "there", "their", "have", "has", "had", "was", "were",
		"are", "but", "not", "can", "will", "should", "would", "could", "all", "any",
		"of", "to", "in", "on", "at", "by", "as", "is", "it", "be", "an", "or", "if",
		"we", "our", "you", "your", "new", "build", "feature", "existing", "adding":
		return true
	default:
		return false
	}
}
