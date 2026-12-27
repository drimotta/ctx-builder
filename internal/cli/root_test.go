package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/cli"
	"softwares.drimotta.dev/ctx-builder/internal/config"
)

type stubQuerier struct {
	gotReq cli.QueryRequest
}

func (s *stubQuerier) Query(_ context.Context, req cli.QueryRequest) (string, error) {
	s.gotReq = req
	return "<context>ok</context>\n", nil
}

func TestCLIInitCreatesConfigFiles(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	var stdout, stderr bytes.Buffer

	cmd := cli.NewRootCmd(cli.Dependencies{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	cmd.SetArgs([]string{"init", "--config-dir", cfgDir})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init command failed: %v (stderr=%s)", err, stderr.String())
	}

	for _, name := range []string{config.AppConfigFilename, config.ProvidersConfigFilename} {
		path := filepath.Join(cfgDir, name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s to exist: %v", path, err)
		}
		if !strings.Contains(stdout.String(), path) {
			t.Errorf("expected stdout to mention %q, got:\n%s", path, stdout.String())
		}
	}
}

func TestCLIStatusReportsExternalPathsAndEnforcesPrivacyGuard(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "private-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteDefaultFiles(cfgDir, false); err != nil {
		t.Fatal(err)
	}

	t.Run("default local provider succeeds and prints external DB paths", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCmd(cli.Dependencies{
			Stdin:  strings.NewReader(""),
			Stdout: &stdout,
			Stderr: &stderr,
		})
		cmd.SetArgs([]string{
			"status",
			"--config-dir", cfgDir,
			"--data-dir", dataDir,
			"--repo", repoDir,
		})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("status failed: %v", err)
		}
		out := stdout.String()
		for _, want := range []string{"local-ollama", filepath.Join(dataDir, "indexes"), filepath.Join(dataDir, "embeddings.db")} {
			if !strings.Contains(out, want) {
				t.Errorf("status output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("remote provider blocked without --allow-remote", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCmd(cli.Dependencies{
			Stdin:  strings.NewReader(""),
			Stdout: &stdout,
			Stderr: &stderr,
		})
		cmd.SetArgs([]string{
			"status",
			"--config-dir", cfgDir,
			"--data-dir", dataDir,
			"--repo", repoDir,
			"--provider", "gemini-public",
		})

		err := cmd.Execute()
		if !errors.Is(err, config.ErrRemoteProviderBlocked) {
			t.Fatalf("expected ErrRemoteProviderBlocked, got %v", err)
		}
	})

	t.Run("remote provider allowed with --allow-remote", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCmd(cli.Dependencies{
			Stdin:  strings.NewReader(""),
			Stdout: &stdout,
			Stderr: &stderr,
		})
		cmd.SetArgs([]string{
			"status",
			"--config-dir", cfgDir,
			"--data-dir", dataDir,
			"--repo", repoDir,
			"--provider", "gemini-public",
			"--allow-remote",
		})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("status with --allow-remote failed: %v", err)
		}
		if !strings.Contains(stdout.String(), "gemini-public") {
			t.Errorf("expected gemini-public in output:\n%s", stdout.String())
		}
	})
}

func TestCLIQueryPreservesRawStdinVerbatim(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawAlert := "2026-12-27T11:22:37Z trace_id=019555aa-1234-7000-8000-abcdef123456 ERROR Song.RefreshMetadata failed"
	stub := &stubQuerier{}
	var stdout, stderr bytes.Buffer

	cmd := cli.NewRootCmd(cli.Dependencies{
		Stdin:   strings.NewReader(rawAlert),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Querier: stub,
	})
	cmd.SetArgs([]string{
		"query",
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--repo", repoDir,
		"--budget", "9000",
		"--format", "md",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("query failed: %v", err)
	}
	if stub.gotReq.RawQuery != rawAlert {
		t.Fatalf("query text was modified!\ngot:  %q\nwant: %q", stub.gotReq.RawQuery, rawAlert)
	}
	if stub.gotReq.Budget != 9000 || stub.gotReq.Format != "md" {
		t.Fatalf("unexpected query options: budget=%d format=%q", stub.gotReq.Budget, stub.gotReq.Format)
	}
	if stdout.String() != "<context>ok</context>\n" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}

func TestCLIQueryReadsRawFileAndRejectsEmptyInput(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ticketFile := filepath.Join(tmp, "ticket.txt")
	wantText := "re-fetch key/tempo after adding a new streaming link"
	if err := os.WriteFile(ticketFile, []byte(wantText), 0o600); err != nil {
		t.Fatal(err)
	}

	stub := &stubQuerier{}
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCmd(cli.Dependencies{
		Stdin:   strings.NewReader(""),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Querier: stub,
	})
	cmd.SetArgs([]string{
		"query",
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--repo", repoDir,
		"-f", ticketFile,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("query -f failed: %v", err)
	}
	if stub.gotReq.RawQuery != wantText {
		t.Fatalf("got RawQuery=%q, want %q", stub.gotReq.RawQuery, wantText)
	}

	// Empty stdin and no args/file should fail clearly.
	cmdEmpty := cli.NewRootCmd(cli.Dependencies{
		Stdin:   strings.NewReader("   \n"),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Querier: stub,
	})
	cmdEmpty.SetArgs([]string{"query", "--config-dir", cfgDir, "--data-dir", dataDir, "--repo", repoDir})
	if err := cmdEmpty.Execute(); err == nil {
		t.Fatal("expected error for empty query input")
	}
}
