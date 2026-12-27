# `ctx-builder`

`ctx-builder` is a local-first Go CLI that turns natural-language work items (Jira/Linear tickets, Slack threads, Sentry alerts) into a **token-budgeted, dependency-aware context bundle** to kickstart an agentic coding session without bloating the context window.

## How It Works
1. **AST & template parsing** extracts functions, methods, classes, structs, traits, interfaces, frontend templates, doc + rationale comments, imports, call/type edges, and file skeletons across **Go, Ruby, Rust, TypeScript/JS (including TSX/JSX and browser IIFE exports), Python**, frontend templating languages (**Go `.templ`**, **Ruby `.erb`/`.haml`/`.slim`**, and **Jinja2/Askama/Tera `.jinja`/`.jinja2`/`.j2`**), plus **SQL DDL (`.sql`)** and **authored CSS (`.css`)** (skipping minified/vendored bundles).
2. **Externalized embedded SQLite index** stores the AST graph, **FTS5 BM25** lexical index, and vector embeddings outside the target repository (`$XDG_DATA_HOME/ctx-builder/`), leaving target repos and git worktrees completely untouched.
3. **Hybrid retrieval + AST graph expansion** fuses semantic vector similarity and BM25 lexical recall via Reciprocal Rank Fusion (RRF), expands 1–2 hops across referenced types, callees, and callers (including undocumented helpers so agents reuse existing code), and packs results into three tiers under your `--budget`:
   - **Tier 1**: Full source implementation for top matches and critical types.
   - **Tier 2**: Doc/rationale comments + signatures for expanded collaborators.
   - **Tier 3**: Body-stripped file AST skeletons for surrounding context.
4. **Privacy by default**: Embedding providers are declared in `~/.config/ctx-builder/embedding-providers.yml` and default to local Ollama (`local_only: true`). Remote providers are blocked unless the repository explicitly opts in via `allow_remote: true` in `config.yml` or `--allow-remote`.

## Prerequisites
- Go 1.27+
- C compiler (Xcode Command Line Tools on macOS or GCC on Linux) for CGO Tree-sitter grammars and SQLite FTS5
- Local [Ollama](https://ollama.com/) (default: `nomic-embed-text`) or an explicitly opted-in remote embedding provider

## Build & Test
Always use the single `Makefile` entrypoint (sets `CGO_ENABLED=1` and `-tags "fts5"`):

```bash
make build   # builds ./bin/ctx-builder
make test    # runs go test -race -tags "fts5" ./...
make vet     # runs go vet -tags "fts5" ./...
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

# 5. Inspect scores, RRF ranks, graph hops, and budget cutoffs
./bin/ctx-builder explain --repo /path/to/repo "re-fetch key/tempo after adding a streaming link"

# 6. Run as a concurrent stdio MCP server (exposes ctx_query, ctx_index, ctx_explain, ctx_status; 4000-token inline-friendly default budget)
./bin/ctx-builder mcp
```

### Using a Public Remote Embedding Provider
For public repositories, configure `repos[<canonical-path>].allow_remote: true` in `~/.config/ctx-builder/config.yml` or pass `--provider <name> --allow-remote` with the corresponding API key exported in the environment variable named by `api_key_env` in `embedding-providers.yml`.

## License
Licensed under the **GNU General Public License v3.0 or later (`GPL-3.0-or-later`)**. See [LICENSE](LICENSE) for full license terms.
