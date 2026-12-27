package formatter_test

import (
	"encoding/json"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/formatter"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
)

func sampleBundle() domain.ContextBundle {
	s1, _ := domain.NewID()
	s2, _ := domain.NewID()
	e1, _ := domain.NewID()
	return domain.ContextBundle{
		RepoRoot:    "/Users/dev/repertorio",
		GitBranch:   "main",
		GitCommit:   "abc1234",
		Query:       "re-fetch key/tempo after adding a streaming link",
		TokenBudget: 8000,
		TokenCount:  350,
		Symbols: []domain.BundleSymbol{
			{
				Symbol: domain.Symbol{
					ID:            s1,
					Kind:          domain.SymbolMethod,
					Name:          "refresh_key_and_tempo",
					QualifiedName: "Song#refresh_key_and_tempo",
					Signature:     "def refresh_key_and_tempo(link)",
					DocComment:    "Re-fetches key and tempo.",
					StartLine:     10,
					EndLine:       18,
				},
				FilePath: "app/models/song.rb",
				Score:    0.032,
				Tier:     domain.TierFull,
				Source:   "def refresh_key_and_tempo(link)\n  AudioAnalyzer.fetch(link.url)\nend",
				Reason:   "seed",
			},
			{
				Symbol: domain.Symbol{
					ID:            s2,
					Kind:          domain.SymbolMethod,
					Name:          "fetch",
					QualifiedName: "AudioAnalyzer.fetch",
					Signature:     "def self.fetch(url)",
					StartLine:     4,
					EndLine:       10,
				},
				FilePath: "app/services/audio_analyzer.rb",
				Score:    0.021,
				Tier:     domain.TierSignature,
				Source:   "def self.fetch(url)",
				Reason:   "1-hop callee of Song#refresh_key_and_tempo",
			},
		},
		Skeletons: []domain.FileSkeleton{
			{
				FilePath: "app/models/song.rb",
				Language: domain.LangRuby,
				Content:  "class Song\n  def refresh_key_and_tempo(link)\n    # ...\n  end\nend",
			},
		},
		Edges: []domain.Edge{
			{ID: e1, FromSymbolID: s1, ToSymbolID: s2, ToName: "AudioAnalyzer.fetch", Kind: domain.EdgeCalls, Confidence: 0.9},
		},
	}
}

func TestFormatXMLMarkdownAndJSON(t *testing.T) {
	b := sampleBundle()

	xmlOut, err := formatter.Format(b, "xml")
	if err != nil {
		t.Fatalf("Format(xml) error: %v", err)
	}
	for _, want := range []string{"<context ", "<symbols>", `tier="full"`, "Song#refresh_key_and_tempo", "<skeletons>", "app/models/song.rb"} {
		if !strings.Contains(xmlOut, want) {
			t.Errorf("xml output missing %q:\n%s", want, xmlOut)
		}
	}

	mdOut, err := formatter.Format(b, "md")
	if err != nil {
		t.Fatalf("Format(md) error: %v", err)
	}
	for _, want := range []string{"# Context Bundle", "Song#refresh_key_and_tempo", "app/models/song.rb:10-18", "```ruby"} {
		if !strings.Contains(mdOut, want) {
			t.Errorf("md output missing %q:\n%s", want, mdOut)
		}
	}

	jsonOut, err := formatter.Format(b, "json")
	if err != nil {
		t.Fatalf("Format(json) error: %v", err)
	}
	var decoded domain.ContextBundle
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("json output failed to unmarshal: %v\n%s", err, jsonOut)
	}
	if len(decoded.Symbols) != 2 || decoded.TokenBudget != 8000 {
		t.Fatalf("unexpected decoded bundle: %+v", decoded)
	}

	if _, err := formatter.Format(b, "yaml"); err == nil {
		t.Fatal("expected error for unsupported format")
	}
}

func TestFormatExplainShowsScoresHopsAndCutoffs(t *testing.T) {
	b := sampleBundle()
	ret := retriever.Result{
		Hints: retriever.Hints{FilePaths: []string{"app/models/song.rb"}, Identifiers: []string{"AudioAnalyzer"}},
		Candidates: []retriever.Candidate{
			{
				Record:   store.SymbolRecord{Symbol: b.Symbols[0].Symbol, FilePath: b.Symbols[0].FilePath, Language: domain.LangRuby},
				VecRank:  1,
				VecScore: 0.91,
				FTSRank:  1,
				FTSScore: 8.5,
				RRFScore: 0.0328,
			},
		},
	}
	exp := graph.ExpandedGraph{
		Nodes: []graph.Node{
			{Record: ret.Candidates[0].Record, Score: 0.0328, Hop: 0, Reason: "seed"},
		},
	}
	packed := packer.Result{
		Bundle: b,
		Dropped: []packer.DroppedItem{
			{QualifiedName: "Billing#charge", FilePath: "app/services/billing.rb", Score: 0.005, Reason: "token budget exceeded"},
		},
	}

	out := formatter.FormatExplain(b.Query, ret, exp, packed)
	for _, want := range []string{"Song#refresh_key_and_tempo", "0.0328", "Billing#charge", "token budget exceeded"} {
		if !strings.Contains(out, want) {
			t.Errorf("explain output missing %q:\n%s", want, out)
		}
	}
}
