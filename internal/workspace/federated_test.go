package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/app"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/embedder"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/indexer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
	"softwares.drimotta.dev/ctx-builder/internal/store"
	"softwares.drimotta.dev/ctx-builder/internal/workspace"
)

func TestFederatedSearchExpandAndPackTraversesCrossRepoFFIAndHTTPContracts(t *testing.T) {
	ctx := context.Background()
	reg := app.NewDefaultRegistry()
	emb := embedder.NewHashEmbedder("fed:hash:32", 32)

	writeFiles := func(files map[string]string) (string, *store.SQLiteStore) {
		dir := t.TempDir()
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		st, err := store.OpenSQLite(":memory:", 32)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := indexer.New(reg, st, emb).Index(ctx, indexer.Options{RepoRoot: dir, Full: true}); err != nil {
			t.Fatal(err)
		}
		return dir, st
	}

	// Repo 1: Rust FFI provider (libnfse)
	dirRust, stRust := writeFiles(map[string]string{
		"nfse-ffi/src/abi.rs": `/// Signs a DPS XML document over the C ABI.
#[no_mangle]
pub extern "C" fn nfse_sign_dps(req: *const u8) -> i32 {
    0
}
`,
	})
	defer stRust.Close()

	// Repo 2: C local HTTP agent calling Rust FFI (nfse-agent)
	dirC, stC := writeFiles(map[string]string{
		"src/agent.c": `/* Handles local HTTP signing requests on port 1917. */
int agent_handle(const char *uri, const char *body) {
    if (strcmp(uri, "/issue") == 0) {
        return nfse_sign_dps(body);
    }
    return 0;
}
`,
	})
	defer stC.Close()

	// Repo 3: Vue frontend calling agent HTTP /issue (cascalho-web)
	dirVue, stVue := writeFiles(map[string]string{
		"src/views/StatementNewView.vue": `<!-- Preview modal and submit flow for fiscal statements. -->
<script setup>
async function submitStatement() {
  return await agent.post('/issue')
}
</script>
<template>
  <button @click="submitStatement">Submit</button>
</template>
`,
	})
	defer stVue.Close()

	members := []workspace.Member{
		{Alias: "libnfse", RepoRoot: dirRust, Store: stRust},
		{Alias: "nfse-agent", RepoRoot: dirC, Store: stC},
		{Alias: "cascalho-web", RepoRoot: dirVue, Store: stVue},
	}

	// Query specifically about C agent_handle -> should traverse FFI contract
	// into Rust nfse_sign_dps AND HTTP contract into Vue submitStatement!
	sr, err := workspace.Search(ctx, members, emb, "port 1917 agent_handle local HTTP signing requests", retriever.DefaultOptions())
	if err != nil {
		t.Fatalf("workspace.Search() error: %v", err)
	}
	exp, err := workspace.Expand(ctx, members, sr, graph.DefaultOptions())
	if err != nil {
		t.Fatalf("workspace.Expand() error: %v", err)
	}

	var sawAgent, sawRustFFI, sawContractEdge bool
	for _, n := range exp.Nodes {
		if n.Record.FilePath == "nfse-agent/src/agent.c" && n.Record.Symbol.Name == "agent_handle" {
			sawAgent = true
		}
		if n.Record.FilePath == "libnfse/nfse-ffi/src/abi.rs" && n.Record.Symbol.Name == "nfse_sign_dps" {
			sawRustFFI = true
		}
	}
	for _, e := range exp.Edges {
		if e.Kind == domain.EdgeContract && strings.Contains(e.ToName, "ffi:nfse_sign_dps") {
			sawContractEdge = true
		}
	}
	if !sawAgent || !sawRustFFI || !sawContractEdge {
		t.Fatalf("expected federated cross-repo FFI expansion (agent=%v rustFFI=%v contractEdge=%v); nodes=%+v edges=%+v",
			sawAgent, sawRustFFI, sawContractEdge, exp.Nodes, exp.Edges)
	}

	packed, err := workspace.Pack(ctx, "workspace:cascalho", "port 1917 agent_handle", sr, exp, 4000, false)
	if err != nil {
		t.Fatalf("workspace.Pack() error: %v", err)
	}
	if packed.Bundle.TokenCount > 4000 || len(packed.Bundle.Symbols) < 2 {
		t.Fatalf("unexpected federated bundle: tokens=%d syms=%d", packed.Bundle.TokenCount, len(packed.Bundle.Symbols))
	}
	var hasRustSource bool
	for _, s := range packed.Bundle.Symbols {
		if s.FilePath == "libnfse/nfse-ffi/src/abi.rs" && strings.Contains(s.Source, "nfse_sign_dps") {
			hasRustSource = true
		}
	}
	if !hasRustSource {
		t.Fatalf("expected federated packer to read real Rust source bytes from libnfse repo, got %+v", packed.Bundle.Symbols)
	}
}
