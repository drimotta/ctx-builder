package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// SQLiteEmbeddingCache persists content-addressed embedding vectors across
// repositories and sibling git worktrees so unchanged symbols never re-embed.
type SQLiteEmbeddingCache struct {
	db *sql.DB
}

// OpenEmbeddingCache opens or creates the shared embedding cache SQLite database.
func OpenEmbeddingCache(dbPath string) (*SQLiteEmbeddingCache, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create embedding cache directory: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = dbPath + "?_busy_timeout=5000"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open embedding cache %q: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)

	if dbPath != ":memory:" {
		_, _ = db.Exec(`PRAGMA journal_mode = WAL;`)
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS cached_embeddings (
		model_id   TEXT NOT NULL,
		embed_hash TEXT NOT NULL,
		dimensions INTEGER NOT NULL,
		vector     BLOB NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (model_id, embed_hash)
	);`)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate embedding cache schema: %w", err)
	}
	return &SQLiteEmbeddingCache{db: db}, nil
}

// Get retrieves a cached float32 vector for (modelID, embedHash).
func (c *SQLiteEmbeddingCache) Get(ctx context.Context, modelID, embedHash string) ([]float32, bool, error) {
	var dims int
	var blob []byte
	err := c.db.QueryRowContext(ctx,
		`SELECT dimensions, vector FROM cached_embeddings WHERE model_id = ? AND embed_hash = ?`,
		modelID, embedHash,
	).Scan(&dims, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get cached embedding: %w", err)
	}
	vec, err := decodeFloat32Blob(blob, dims)
	if err != nil {
		return nil, false, err
	}
	return vec, true, nil
}

// Put stores a float32 vector under (modelID, embedHash).
func (c *SQLiteEmbeddingCache) Put(ctx context.Context, modelID, embedHash string, vector []float32) error {
	if len(vector) == 0 {
		return nil
	}
	blob := encodeFloat32Blob(vector)
	_, err := c.db.ExecContext(ctx,
		`INSERT INTO cached_embeddings(model_id, embed_hash, dimensions, vector, created_at)
		 VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(model_id, embed_hash) DO UPDATE SET
		   dimensions = excluded.dimensions,
		   vector = excluded.vector,
		   created_at = excluded.created_at`,
		modelID, embedHash, len(vector), blob, time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("put cached embedding: %w", err)
	}
	return nil
}

// Close closes the embedding cache SQLite connection.
func (c *SQLiteEmbeddingCache) Close() error {
	return c.db.Close()
}

func encodeFloat32Blob(v []float32) []byte {
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func decodeFloat32Blob(blob []byte, dims int) ([]float32, error) {
	if len(blob) != dims*4 {
		return nil, fmt.Errorf("corrupt cached vector blob: len=%d want=%d", len(blob), dims*4)
	}
	out := make([]float32, dims)
	for i := 0; i < dims; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return out, nil
}
