package domain_test

import (
	"testing"

	"github.com/google/uuid"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

func TestNewIDGeneratesValidUUIDv7(t *testing.T) {
	id, err := domain.NewID()
	if err != nil {
		t.Fatalf("NewID() unexpected error: %v", err)
	}
	if id.IsZero() {
		t.Fatal("NewID() returned zero ID")
	}

	parsed, err := uuid.Parse(id.String())
	if err != nil {
		t.Fatalf("uuid.Parse(%q) failed: %v", id.String(), err)
	}
	if parsed.Version() != 7 {
		t.Fatalf("expected UUID version 7, got %d", parsed.Version())
	}
}

func TestNewIDIsUniqueAcrossCalls(t *testing.T) {
	first, err := domain.NewID()
	if err != nil {
		t.Fatalf("first NewID() failed: %v", err)
	}
	second, err := domain.NewID()
	if err != nil {
		t.Fatalf("second NewID() failed: %v", err)
	}
	if first == second {
		t.Fatalf("expected distinct IDs, got %q twice", first)
	}
}

func TestParseIDRejectsNonUUIDv7(t *testing.T) {
	v7, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid.NewV7() failed: %v", err)
	}
	v4 := uuid.New()

	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "valid v7", raw: v7.String(), wantErr: false},
		{name: "rejects v4", raw: v4.String(), wantErr: true},
		{name: "rejects empty", raw: "", wantErr: true},
		{name: "rejects garbage", raw: "not-a-uuid", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := domain.ParseID(tc.raw)
			if tc.wantErr && err == nil {
				t.Fatalf("ParseID(%q) expected error, got ID %q", tc.raw, got)
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("ParseID(%q) unexpected error: %v", tc.raw, err)
				}
				if got.String() != tc.raw {
					t.Fatalf("ParseID(%q) = %q, want %q", tc.raw, got.String(), tc.raw)
				}
			}
		})
	}
}
