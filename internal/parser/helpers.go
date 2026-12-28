package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// ComputeContentHash returns the SHA-256 hex digest of raw file bytes.
func ComputeContentHash(src []byte) string {
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:])
}

// ComputeASTHash returns a deterministic SHA-256 digest of a symbol's AST text.
// Trimming outer whitespace ensures trivial indentation/EOF shifts do not look
// like semantic AST changes.
func ComputeASTHash(nodeBytes []byte) string {
	normalized := strings.TrimSpace(string(nodeBytes))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// ComputeEmbedHash returns a content-addressed SHA-256 hash combining the
// embedding model identifier and the exact symbol text to embed.
// Including modelID guarantees that changing embedding models in
// embedding-providers.yml invalidates cached vectors automatically.
func ComputeEmbedHash(modelID, embedText string) string {
	h := sha256.New()
	h.Write([]byte(modelID))
	h.Write([]byte{'\n'})
	h.Write([]byte(embedText))
	return hex.EncodeToString(h.Sum(nil))
}

// EstimateTokens approximates LLM token count using a fast ~4 chars/token heuristic.
// Keeping estimation O(1) avoids pulling heavy tokenizer tables into indexing hot paths.
func EstimateTokens(text string) int {
	n := len(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// BuildSkeleton replaces the specified byte ranges (typically function/method bodies)
// with placeholder while preserving outer imports, declarations, signatures, and docs.
// Nested or overlapping ranges are merged defensively so replacing a class method body
// never corrupts byte offsets.
func BuildSkeleton(src []byte, bodyRanges [][2]uint, placeholder string) string {
	if len(bodyRanges) == 0 {
		return string(src)
	}

	sorted := make([][2]uint, 0, len(bodyRanges))
	for _, r := range bodyRanges {
		if r[0] < r[1] && int(r[1]) <= len(src) {
			sorted = append(sorted, r)
		}
	}
	if len(sorted) == 0 {
		return string(src)
	}

	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i][0] != sorted[j][0] {
			return sorted[i][0] < sorted[j][0]
		}
		return sorted[i][1] > sorted[j][1]
	})

	// Drop ranges contained inside an earlier outer range to avoid backwards slicing.
	merged := make([][2]uint, 0, len(sorted))
	for _, r := range sorted {
		if len(merged) > 0 && r[0] < merged[len(merged)-1][1] {
			continue
		}
		merged = append(merged, r)
	}

	var b strings.Builder
	b.Grow(len(src))
	var cursor uint
	for _, r := range merged {
		b.Write(src[cursor:r[0]])
		b.WriteString(placeholder)
		cursor = r[1]
	}
	b.Write(src[cursor:])
	return b.String()
}

// ExtractPrecedingComments collects contiguous comments immediately preceding target.
// When a non-doc rationale comment block sits directly above the declaration or inside
// a separate paragraph immediately before the doc comment, both are preserved cleanly.
func ExtractPrecedingComments(
	target *ts.Node,
	src []byte,
	isComment func(kind string) bool,
	clean func(raw string) string,
) (doc string, rationale string) {
	if target == nil {
		return "", ""
	}

	var groups [][]string
	var currentGroup []string
	nextStartRow := target.StartPosition().Row

	for sib := target.PrevSibling(); sib != nil; sib = sib.PrevSibling() {
		// Grammars such as tree-sitter-ruby emit unnamed newline/semicolon
		// terminator tokens between sibling declarations and comments.
		if !sib.IsNamed() {
			continue
		}
		if !isComment(sib.Kind()) {
			break
		}
		endRow := sib.EndPosition().Row
		gap := int(nextStartRow) - int(endRow)
		if gap > 2 {
			// More than one blank line signals an unrelated file/section comment.
			break
		}
		if gap == 2 && len(currentGroup) > 0 {
			groups = append(groups, reverseStrings(currentGroup))
			currentGroup = nil
		}
		cleaned := clean(sib.Utf8Text(src))
		if cleaned != "" {
			currentGroup = append(currentGroup, cleaned)
		}
		nextStartRow = sib.StartPosition().Row
	}
	if len(currentGroup) > 0 {
		groups = append(groups, reverseStrings(currentGroup))
	}
	if len(groups) == 0 {
		return "", ""
	}

	// groups[0] is closest to the declaration; if a second contiguous block sits one
	// blank line above it (common when pairing a rationale block with a doc block),
	// keep the closest block as doc and the preceding block as rationale.
	doc = StripBoilerplateComments(strings.Join(groups[0], "\n"))
	if len(groups) > 1 {
		var older []string
		for i := len(groups) - 1; i >= 1; i-- {
			cleaned := StripBoilerplateComments(strings.Join(groups[i], "\n"))
			if cleaned != "" {
				older = append(older, cleaned)
			}
		}
		rationale = strings.Join(older, "\n")
	}
	return doc, rationale
}

// StripBoilerplateComments removes file-header license and compiler pragma lines
// (such as SPDX-License-Identifier or Ruby frozen_string_literal) that otherwise
// leak into top-of-file module or class doc comments and add noise to embeddings.
func StripBoilerplateComments(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		low := strings.ToLower(trimmed)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(low, "spdx-license-identifier:") ||
			strings.HasPrefix(low, "frozen_string_literal:") ||
			strings.HasPrefix(low, "coding:") ||
			strings.HasPrefix(low, "-*- coding:") ||
			strings.HasPrefix(low, "eslint-disable") ||
			strings.HasPrefix(low, "@ts-nocheck") ||
			strings.HasPrefix(low, "@ts-ignore") ||
			strings.HasPrefix(low, "rubocop:") ||
			strings.HasPrefix(low, "code generated ") ||
			strings.HasPrefix(low, "do not edit") {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "\n")
}

// ExtractLeadingBodyComments captures leading rationale comments placed at the top
// of a function/method/class body before the first executable statement.
// This directly supports the project convention of pairing preceding doc comments
// with in-body rationale comments explaining non-obvious implementation decisions.
func ExtractLeadingBodyComments(
	body *ts.Node,
	src []byte,
	isComment func(kind string) bool,
	clean func(raw string) string,
) string {
	if body == nil {
		return ""
	}
	var lines []string
	count := body.ChildCount()
	for i := uint(0); i < count; i++ {
		child := body.Child(i)
		if child == nil {
			continue
		}
		kind := child.Kind()
		// Skip punctuation tokens such as "{" or "do" at the start of a block.
		if !child.IsNamed() {
			continue
		}
		if !isComment(kind) {
			break
		}
		if cleaned := clean(child.Utf8Text(src)); cleaned != "" {
			lines = append(lines, cleaned)
		}
	}
	return strings.Join(lines, "\n")
}

// AppendRationale merges two rationale comment fragments without adding empty lines.
func AppendRationale(existing, extra string) string {
	existing = strings.TrimSpace(existing)
	extra = strings.TrimSpace(extra)
	switch {
	case existing == "":
		return extra
	case extra == "":
		return existing
	default:
		return existing + "\n" + extra
	}
}

func reverseStrings(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}
