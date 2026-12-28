package eval_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/config"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/eval"
)

func TestEvalCLI_RecordReplayDiffValidateAndStatic(t *testing.T) {
	repo := initEvalFixtureRepo(t)
	cfgDir := t.TempDir()
	dataDir := t.TempDir()
	snapDir := filepath.Join(dataDir, "evals", "fixture-snap")

	if _, err := config.WriteDefaultFiles(cfgDir, true); err != nil {
		t.Fatal(err)
	}

	suitePath := filepath.Join(t.TempDir(), "suite.yml")
	suiteYAML := `name: cli-fixture
budgets: [4000, 12000]
depths: [1]
cases:
  - id: refresh-tempo
    archetype: nl_ticket
    query: "re-fetch song key and tempo when attaching a streaming link"
    must_have_symbols: ["music.RefreshTempo"]
    must_have_collaborators: ["music.normalizeURL"]
    must_have_files: ["music/song.go", "music/helper.go"]
    anti_targets: ["_test.go"]
`
	if err := os.WriteFile(suitePath, []byte(suiteYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := eval.NewRootCmd(eval.CLIDeps{
			Stdout: &stdout,
			Stderr: &stderr,
			EmbedderFactory: func(spec config.ProviderSpec) (embedder.Embedder, error) {
				return embedder.NewHashEmbedder("cli:hash:16", 16), nil
			},
		})
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. Validate labels.
	valOut, err := runCLI("validate", "--repo", repo, "--suite", suitePath)
	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, valOut)
	}
	if !strings.Contains(valOut, "valid") {
		t.Fatalf("expected valid confirmation, got: %s", valOut)
	}

	// 2. Record snapshot.
	recOut, err := runCLI(
		"record",
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--repo", repo,
		"--suite", suitePath,
		"--snapshot", snapDir,
	)
	if err != nil {
		t.Fatalf("record failed: %v\n%s", err, recOut)
	}
	if !strings.Contains(recOut, "ctx-eval Scorecard (record)") {
		t.Fatalf("unexpected record output: %s", recOut)
	}

	// 3. Replay snapshot offline + save candidate report + diff against baseline.
	candPath := filepath.Join(t.TempDir(), "candidate.json")
	repOut, err := runCLI(
		"replay",
		"--repo", repo,
		"--suite", suitePath,
		"--snapshot", snapDir,
		"--mode", "full",
		"--out", candPath,
		"--diff",
		"--fail-on-regression",
	)
	if err != nil {
		t.Fatalf("replay failed: %v\n%s", err, repOut)
	}
	if !strings.Contains(repOut, "ctx-eval Diff: PASS") {
		t.Fatalf("expected PASS diff in replay output, got:\n%s", repOut)
	}

	// 4. Standalone diff subcommand.
	diffOut, err := runCLI(
		"diff",
		"--baseline", filepath.Join(snapDir, "baseline.json"),
		"--candidate", candPath,
		"--fail-on-regression",
	)
	if err != nil {
		t.Fatalf("diff failed: %v\n%s", err, diffOut)
	}
	if !strings.Contains(diffOut, "PASS") {
		t.Fatalf("expected PASS diff output, got:\n%s", diffOut)
	}

	// 5. Standalone static parser/resolver eval.
	staticOut, err := runCLI("static")
	if err != nil {
		t.Fatalf("static failed: %v\n%s", err, staticOut)
	}
	if !strings.Contains(staticOut, "edge_precision=") {
		t.Fatalf("expected static eval summary, got:\n%s", staticOut)
	}
}
