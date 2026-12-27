package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/cli"
	"softwares.drimotta.dev/ctx-builder/internal/config"
)

func TestCLIMCPSubcommandDispatchesAndEnforcesPrivacyGuard(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteDefaultFiles(cfgDir, false); err != nil {
		t.Fatal(err)
	}

	rawQuery := "2026-12-27T12:15:00Z trace_id=019555aa-1234-7000-8000-abcdef123456 ERROR Billing.Charge"
	queryCall, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "ctx_query",
			"arguments": map[string]any{
				"query":  rawQuery,
				"budget": 7500,
				"format": "md",
			},
		},
	})

	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		string(queryCall),
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ctx_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ctx_status","arguments":{"provider":"gemini-public"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ctx_status","arguments":{"provider":"gemini-public","allow_remote":true}}}`,
	}, "\n") + "\n"

	stub := &stubQuerier{}
	var stdout, stderr bytes.Buffer

	cmd := cli.NewRootCmd(cli.Dependencies{
		Stdin:   strings.NewReader(requests),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Querier: stub,
	})
	cmd.SetArgs([]string{
		"mcp",
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--repo", repoDir,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp subcommand failed: %v (stderr=%s)", err, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses, got %d:\n%s", len(lines), stdout.String())
	}

	// Verify ctx_query preserved raw text and applied explicit budget/format + default auto-index.
	if stub.gotReq.RawQuery != rawQuery {
		t.Errorf("RawQuery = %q, want %q", stub.gotReq.RawQuery, rawQuery)
	}
	if stub.gotReq.Budget != 7500 || stub.gotReq.Format != "md" || !stub.gotReq.AutoIndex {
		t.Errorf("unexpected QueryRequest: %+v", stub.gotReq)
	}

	type toolResp struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	byID := make(map[string]toolResp, len(lines))
	for _, line := range lines {
		var r toolResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response line %q: %v", line, err)
		}
		byID[strings.TrimSpace(string(r.ID))] = r
	}

	// Response 3: ctx_status with default local provider succeeds.
	statusOK := byID["3"]
	if statusOK.Result.IsError || len(statusOK.Result.Content) == 0 || !strings.Contains(statusOK.Result.Content[0].Text, "local-ollama") {
		t.Errorf("unexpected ctx_status response: %+v", statusOK)
	}

	// Response 4: remote provider blocked by privacy guard.
	statusBlocked := byID["4"]
	if !statusBlocked.Result.IsError || len(statusBlocked.Result.Content) == 0 || !strings.Contains(statusBlocked.Result.Content[0].Text, "remote") {
		t.Errorf("expected privacy guard error for remote provider, got: %+v", statusBlocked)
	}

	// Response 5: remote provider permitted when allow_remote is true.
	statusAllowed := byID["5"]
	if statusAllowed.Result.IsError || len(statusAllowed.Result.Content) == 0 || !strings.Contains(statusAllowed.Result.Content[0].Text, "gemini-public") {
		t.Errorf("expected gemini-public to succeed with allow_remote=true, got: %+v", statusAllowed)
	}
}

func TestCLIMCPDefaultQueryBudgetIsInlineFriendlyAndPropagatesCompact(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteDefaultFiles(cfgDir, false); err != nil {
		t.Fatal(err)
	}

	requests := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ctx_query","arguments":{"query":"find streaming resolver","compact":true}}}` + "\n"
	stub := &stubQuerier{}
	var stdout, stderr bytes.Buffer

	cmd := cli.NewRootCmd(cli.Dependencies{
		Stdin:   strings.NewReader(requests),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Querier: stub,
	})
	cmd.SetArgs([]string{
		"mcp",
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--repo", repoDir,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp subcommand failed: %v (stderr=%s)", err, stderr.String())
	}
	if stub.gotReq.Budget != 4000 {
		t.Errorf("default MCP budget = %d, want 4000", stub.gotReq.Budget)
	}
	if !stub.gotReq.Compact {
		t.Errorf("expected Compact=true to propagate to QueryRequest")
	}
}
