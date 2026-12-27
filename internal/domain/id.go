// Package domain defines the pure, storage-agnostic core types for ctx-builder.
// Keeping this package free of SQLite, YAML, Tree-sitter, and CLI dependencies
// guarantees strict separation of concerns and lets every other package share
// one canonical vocabulary without circular imports.
package domain

import (
	"fmt"

	"github.com/google/uuid"
)

// ID is a validated UUIDv7 entity identifier used across files, symbols, and edges.
// Using a dedicated string-backed type instead of raw strings enforces UUIDv7
// invariants at construction/parse boundaries while remaining directly usable
// as a SQLite TEXT primary key.
type ID string

// NewID generates a new time-ordered UUIDv7 identifier.
// UUIDv7 is required by project conventions and preserves B-tree insertion
// locality inside the embedded SQLite index.
func NewID() (ID, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate uuid v7: %w", err)
	}
	return ID(u.String()), nil
}

// ParseID validates that raw is a well-formed UUIDv7 string and returns it as an ID.
// Rejecting non-v7 UUIDs catches accidental mixing of legacy v4 IDs or arbitrary
// strings before they enter the relational graph.
func ParseID(raw string) (ID, error) {
	u, err := uuid.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse id %q: %w", raw, err)
	}
	if u.Version() != 7 {
		return "", fmt.Errorf("parse id %q: expected UUID version 7, got %d", raw, u.Version())
	}
	return ID(u.String()), nil
}

// IsZero reports whether the identifier is unset.
func (id ID) IsZero() bool {
	return id == ""
}

// String returns the canonical string representation of the UUIDv7.
func (id ID) String() string {
	return string(id)
}
