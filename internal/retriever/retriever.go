// Package retriever executes non-destructive lexical hint scanning and hybrid
// vector + FTS5 BM25 retrieval combined with Reciprocal Rank Fusion (RRF).
package retriever

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

var (
	filePathPattern = regexp.MustCompile(`[A-Za-z0-9_.\-/]+\.(?:go|rb|rake|rs|ts|tsx|js|jsx|mjs|cjs|py|templ|erb|haml|slim|jinja|jinja2|j2|sql|css|vue|c|h|m)\b`)
	identPattern    = regexp.MustCompile(`\b(?:[A-Z][A-Za-z0-9]*(?:(?:::|\.)[A-Za-z0-9_]+)*|[a-z][a-z0-9]*(?:_[a-z0-9]+)+|[a-z][a-z0-9]*[A-Z][A-Za-z0-9]*)\b`)
)

// Hints holds non-destructively extracted file paths and code identifiers found
// inside the raw user query to boost lexical and path-aware ranking.
type Hints struct {
	FilePaths   []string
	Identifiers []string
}

// Options tunes hybrid candidate retrieval and RRF weights.
type Options struct {
	TopKVector     int
	TopKFTS        int
	RRFK           float64
	VecWeight      float64
	FTSWeight      float64
	PathBoost      float64
	IdentBoost     float64
	TestFileWeight float64
	CSSWeight      float64
	MaxResults     int
}

// DefaultOptions returns balanced hybrid retrieval defaults.
// Using RRFK=20 keeps rank-1 exact matches competitive against mediocre dual-list
// hits while still rewarding strong agreement between dense and lexical search.
func DefaultOptions() Options {
	return Options{
		TopKVector:     40,
		TopKFTS:        40,
		RRFK:           20.0,
		VecWeight:      1.0,
		FTSWeight:      1.0,
		PathBoost:      0.025,
		IdentBoost:     0.025,
		TestFileWeight: 0.25,
		CSSWeight:      0.45,
		MaxResults:     30,
	}
}

// Candidate captures a ranked symbol along with transparent per-signal scores
// used by both downstream graph expansion and `ctx-builder explain`.
type Candidate struct {
	Record     store.SymbolRecord
	VecRank    int
	VecScore   float64
	FTSRank    int
	FTSScore   float64
	PathBoost  float64
	IdentBoost float64
	RRFScore   float64
}

// Result bundles the scanned hints and ranked hybrid candidates for a query.
type Result struct {
	Hints      Hints
	Candidates []Candidate
}

// Retriever executes hybrid dense + lexical search against a Store.
type Retriever struct {
	store    store.Store
	embedder embedder.Embedder
}

// New constructs a hybrid Retriever.
func New(st store.Store, emb embedder.Embedder) *Retriever {
	return &Retriever{store: st, embedder: emb}
}

// ScanHints non-destructively extracts file paths and identifier-like tokens
// (CamelCase, snake_case, scoped constants) from rawQuery without modifying it.
func ScanHints(rawQuery string) Hints {
	seenPaths := map[string]bool{}
	var paths []string
	for _, m := range filePathPattern.FindAllString(rawQuery, -1) {
		clean := strings.TrimPrefix(m, "./")
		if !seenPaths[clean] {
			seenPaths[clean] = true
			paths = append(paths, clean)
		}
	}

	seenIdents := map[string]bool{}
	var idents []string
	for _, m := range identPattern.FindAllString(rawQuery, -1) {
		if len(m) < 3 || seenIdents[m] {
			continue
		}
		seenIdents[m] = true
		idents = append(idents, m)
	}
	return Hints{FilePaths: paths, Identifiers: idents}
}

// Search embeds rawQuery verbatim, queries sqlite-vec and SQLite FTS5 in tandem,
// and merges results via Reciprocal Rank Fusion plus path-mention boosts.
func (r *Retriever) Search(ctx context.Context, rawQuery string, opts Options) (Result, error) {
	opts = fillDefaults(opts)
	hints := ScanHints(rawQuery)

	vecs, err := r.embedder.Embed(ctx, []string{rawQuery})
	if err != nil {
		return Result{}, fmt.Errorf("embed query: %w", err)
	}
	if len(vecs) != 1 {
		return Result{}, fmt.Errorf("embed query: expected 1 vector, got %d", len(vecs))
	}

	vecHits, err := r.store.SearchVector(ctx, vecs[0], opts.TopKVector)
	if err != nil {
		return Result{}, fmt.Errorf("vector search: %w", err)
	}
	ftsHits, err := r.store.SearchFTS(ctx, rawQuery, opts.TopKFTS)
	if err != nil {
		return Result{}, fmt.Errorf("fts search: %w", err)
	}

	byID := make(map[domain.ID]*Candidate)
	ids := make([]domain.ID, 0, len(vecHits)+len(ftsHits))
	getOrCreate := func(id domain.ID) *Candidate {
		c, ok := byID[id]
		if !ok {
			c = &Candidate{}
			byID[id] = c
			ids = append(ids, id)
		}
		return c
	}

	for i, h := range vecHits {
		c := getOrCreate(h.SymbolID)
		c.VecRank = i + 1
		c.VecScore = h.Score
	}
	for i, h := range ftsHits {
		c := getOrCreate(h.SymbolID)
		c.FTSRank = i + 1
		c.FTSScore = h.Score
	}

	if len(ids) == 0 {
		return Result{Hints: hints}, nil
	}

	records, err := r.store.GetSymbolsByIDs(ctx, ids)
	if err != nil {
		return Result{}, fmt.Errorf("load candidate symbols: %w", err)
	}

	queryMentionsTest := QueryTargetsTests(rawQuery)
	queryMentionsStyle := QueryTargetsStyling(rawQuery)
	candidates := make([]Candidate, 0, len(records))
	for _, rec := range records {
		c := byID[rec.Symbol.ID]
		c.Record = rec
		var score float64
		if c.VecRank > 0 {
			score += opts.VecWeight / (opts.RRFK + float64(c.VecRank))
		}
		if c.FTSRank > 0 {
			score += opts.FTSWeight / (opts.RRFK + float64(c.FTSRank))
		}
		if matchesAnyPathHint(rec.FilePath, hints.FilePaths) {
			c.PathBoost = opts.PathBoost
			score += opts.PathBoost
		}
		if matchesAnyIdentHint(rec.Symbol, hints.Identifiers) {
			c.IdentBoost = opts.IdentBoost
			score += opts.IdentBoost
		}
		// Demote test files and inline test modules (such as Rust `tests::*`)
		// on feature/bug queries so production code occupies top seed slots.
		if !queryMentionsTest && domain.IsTestSymbol(rec.FilePath, rec.Symbol.QualifiedName) {
			score *= opts.TestFileWeight
		}
		// Lightly demote CSS rules on behavioral/logic queries so selector names
		// like `.modal` or `button` do not outrank executable component/service code.
		if !queryMentionsStyle && rec.Language == domain.LangCSS {
			score *= opts.CSSWeight
		}
		c.RRFScore = score
		candidates = append(candidates, *c)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].RRFScore != candidates[j].RRFScore {
			return candidates[i].RRFScore > candidates[j].RRFScore
		}
		return candidates[i].Record.Symbol.QualifiedName < candidates[j].Record.Symbol.QualifiedName
	})

	if opts.MaxResults > 0 && len(candidates) > opts.MaxResults {
		candidates = candidates[:opts.MaxResults]
	}
	return Result{
		Hints:      hints,
		Candidates: candidates,
	}, nil
}

func fillDefaults(opts Options) Options {
	def := DefaultOptions()
	if opts.TopKVector <= 0 {
		opts.TopKVector = def.TopKVector
	}
	if opts.TopKFTS <= 0 {
		opts.TopKFTS = def.TopKFTS
	}
	if opts.RRFK <= 0 {
		opts.RRFK = def.RRFK
	}
	if opts.VecWeight <= 0 {
		opts.VecWeight = def.VecWeight
	}
	if opts.FTSWeight <= 0 {
		opts.FTSWeight = def.FTSWeight
	}
	if opts.PathBoost <= 0 {
		opts.PathBoost = def.PathBoost
	}
	if opts.IdentBoost <= 0 {
		opts.IdentBoost = def.IdentBoost
	}
	if opts.TestFileWeight <= 0 {
		opts.TestFileWeight = def.TestFileWeight
	}
	if opts.CSSWeight <= 0 {
		opts.CSSWeight = def.CSSWeight
	}
	if opts.MaxResults <= 0 {
		opts.MaxResults = def.MaxResults
	}
	return opts
}

// QueryTargetsStyling reports whether rawQuery explicitly targets CSS, styling,
// theming, or visual layout rules.
func QueryTargetsStyling(rawQuery string) bool {
	tokens := strings.FieldsFunc(strings.ToLower(rawQuery), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, tok := range tokens {
		switch tok {
		case "css", "style", "styles", "stylesheet", "stylesheets", "theme", "theming",
			"color", "colors", "colour", "font", "fonts", "margin", "padding", "spacing",
			"flex", "flexbox", "grid", "responsive", "dark", "keyframes", "animation",
			"hover", "layout", "tokens", "minified", "vendored", "fontawesome":
			return true
		}
	}
	return false
}

// QueryTargetsTests reports whether rawQuery explicitly asks about automated
// tests or specs using whole-word token matching so unrelated words such as
// "latest", "specify", or "inspect" never disable test-file demotion.
func QueryTargetsTests(rawQuery string) bool {
	tokens := strings.FieldsFunc(strings.ToLower(rawQuery), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, tok := range tokens {
		switch tok {
		case "test", "tests", "testing", "unittest", "spec", "specs", "tdd", "pytest", "rspec", "minitest":
			return true
		}
	}
	return false
}

func matchesAnyIdentHint(sym domain.Symbol, hints []string) bool {
	if len(hints) == 0 {
		return false
	}
	symNameLow := strings.ToLower(sym.Name)
	symQNLow := strings.ToLower(sym.QualifiedName)
	for _, h := range hints {
		hl := strings.ToLower(h)
		if symNameLow == hl || symQNLow == hl {
			return true
		}
		for _, sep := range []string{".", "::", "#"} {
			if strings.HasSuffix(symQNLow, sep+hl) {
				return true
			}
		}
	}
	return false
}

func matchesAnyPathHint(filePath string, hints []string) bool {
	if len(hints) == 0 {
		return false
	}
	base := path.Base(filePath)
	for _, h := range hints {
		if filePath == h || strings.HasSuffix(filePath, "/"+h) || base == path.Base(h) {
			return true
		}
	}
	return false
}
