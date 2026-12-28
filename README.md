# `ctx-builder`

`ctx-builder` is a local-first Go CLI that turns natural-language work items (Jira/Linear tickets, Slack threads, Sentry alerts) into a **token-budgeted, dependency-aware context bundle** to kickstart an agentic coding session without bloating the context window.

## How It Works
1. **AST, SFC & template parsing (12 language packs)** extracts functions, methods, classes, structs, traits, interfaces, frontend components/templates, doc + rationale comments, imports, call/type edges, boundary contracts, and file skeletons across **Go, Ruby, Rust, TypeScript/JS (including TSX/JSX and browser IIFE exports), Python, C/headers/Objective-C (`.c`/`.h`/`.m`), Vue SFCs (`.vue`)**, frontend templating languages (**Go `.templ`**, **Ruby `.erb`/`.haml`/`.slim`**, and **Jinja2/Askama/Tera `.jinja`/`.jinja2`/`.j2`**), plus **SQL DDL (`.sql`)** and **authored CSS (`.css`)** (skipping minified/vendored bundles).
2. **Externalized embedded SQLite index** stores the AST graph, boundary contracts, **FTS5 BM25** lexical index (with index-side CamelCase/snake_case sub-token expansion), and vector embeddings outside the target repository (`$XDG_DATA_HOME/ctx-builder/`), leaving target repos and git worktrees completely untouched.
3. **Hybrid retrieval + AST & contract graph expansion** fuses semantic vector similarity and BM25 lexical recall via Reciprocal Rank Fusion (RRF) with non-destructive path/identifier boosts, expands across referenced types, callees, callers, and **cross-language/cross-repo boundary contracts (FFI, HTTP routes, CLI subprocesses, and DI containers)** so agents reuse existing helpers and delegate to owning libraries instead of re-implementing logic, and packs results into three tiers under your `--budget`:
   - **Tier 1**: Full source implementation for top matches and critical types.
   - **Tier 2**: Doc/rationale comments + signatures for expanded collaborators.
   - **Tier 3**: Body-stripped file AST skeletons for surrounding context.
4. **Federated multi-repo workspaces**: Query or index cooperating repositories together via named `workspaces:` in `config.yml` (`--workspace <name>`), explicit `--repos`, MCP `workspace`/`repos` parameters, or by pointing `--repo` at a non-git umbrella directory containing nested git repositories (auto-discovered automatically). Each repo keeps its own independent SQLite index while sharing one content-addressed embedding cache.
5. **Privacy by default**: Embedding providers are declared in `~/.config/ctx-builder/embedding-providers.yml` and default to local Ollama (`local_only: true`). Remote providers are blocked unless the repository (or every member of a workspace) explicitly opts in via `allow_remote: true` in `config.yml` or `--allow-remote`.

## Prerequisites
- Go 1.27+
- C compiler (Xcode Command Line Tools on macOS or GCC on Linux) for CGO Tree-sitter grammars and SQLite FTS5
- Local [Ollama](https://ollama.com/) (default: `nomic-embed-text`) or an explicitly opted-in remote embedding provider

## Build, Test & Evals
Always use the single `Makefile` entrypoint (sets `CGO_ENABLED=1` and `-tags "fts5"`):

```bash
make build          # builds ./bin/ctx-builder
make build-eval     # builds ./bin/ctx-eval (standalone eval & snapshot replay CLI)
make test           # runs go test -race -tags "fts5" ./...
make vet            # runs go vet -tags "fts5" ./...
make eval-validate  # validates ground-truth labels in evals/ctx-builder.yml
make eval-static    # runs 12-language static AST & edge-resolver accuracy evals
make eval-record    # records a frozen, replayable snapshot under $XDG_DATA_HOME/ctx-builder/evals/
make eval-replay EVAL_SNAPSHOT=/path/to/snapshot EVAL_MODE=full EVAL_STRICT=1
```

## Quickstart

```bash
# 1. Create ~/.config/ctx-builder/{config.yml,embedding-providers.yml}
./bin/ctx-builder init

# 2. Check resolved external DB paths and active provider
./bin/ctx-builder status --repo /path/to/repo

# 3. Build or incrementally refresh the repository index
./bin/ctx-builder index --repo /path/to/repo

# 4. Assemble a token-budgeted context bundle from stdin, file, or inline text
pbpaste | ./bin/ctx-builder query --repo /path/to/repo --budget 12000 --format xml
./bin/ctx-builder query --repo /path/to/repo -f sentry-alert.txt --format md
./bin/ctx-builder query --repo /path/to/repo --compact "how does packing work?"

# 5. Query across multiple cooperating repos (umbrella dir, --repos, or named --workspace)
./bin/ctx-builder query --workspace my-stack "how does the frontend trigger the native signing lib?"
./bin/ctx-builder query --repos /path/to/api,/path/to/web,/path/to/core "where is currency formatted?"

# 6. Inspect scores, RRF ranks, graph/contract hops, and budget cutoffs
./bin/ctx-builder explain --repo /path/to/repo "re-fetch key/tempo after adding a streaming link"

# 7. Run as a concurrent stdio MCP server (exposes ctx_query, ctx_index, ctx_explain, ctx_status; 4000-token inline-friendly default budget; supports repo, repos, and workspace)
./bin/ctx-builder mcp
```

### Multi-Repo Workspaces (`config.yml`)
Declare reusable multi-repo groups in `~/.config/ctx-builder/config.yml`:

```yaml
workspaces:
  my-stack:
    repos:
      api: /path/to/my-api/src
      web: /path/to/my-web/src
      core: /path/to/my-core-lib/src
```

### Deterministic Evaluation & Replay (`ctx-eval`)
`ctx-eval record` freezes a self-contained snapshot (`manifest.json`, `embeddings.db`, `index.db` or per-repo `indexes/<alias>.db`, and `baseline.json`) pinned to exact git commit SHAs (single-repo or composite multi-repo). `ctx-eval replay` materializes the pinned commits via `git archive` and runs 100% offline using `FailOnMissEmbedder` (`--mode query` against frozen indexes or `--mode full` rebuilding indexes with frozen vectors), diffing results against `baseline.json`.

### Using a Public Remote Embedding Provider
For public repositories, configure `repos[<canonical-path>].allow_remote: true` in `~/.config/ctx-builder/config.yml` or pass `--provider <name> --allow-remote` with the corresponding API key exported in the environment variable named by `api_key_env` in `embedding-providers.yml`.

## License
Licensed under the **GNU General Public License v3.0 or later (`GPL-3.0-or-later`)**. See [LICENSE](LICENSE) for full license terms.
