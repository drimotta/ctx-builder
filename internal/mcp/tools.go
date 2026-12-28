// Package mcp implements a zero-dependency stdio Model Context Protocol (MCP)
// server exposing ctx-builder's query, index, explain, and status operations as
// structured tools for agentic coding harnesses.
//
// Separating protocol framing and tool schemas from internal/cli keeps the MCP
// transport reusable and unit-testable over in-memory io.Reader/io.Writer pipes
// without pulling Cobra or filesystem flags into the protocol layer.
package mcp

import "context"

// QueryParams carries decoded arguments for the ctx_query and ctx_explain MCP tools.
type QueryParams struct {
	Repo        string   `json:"repo"`
	Repos       []string `json:"repos"`
	Workspace   string   `json:"workspace"`
	Query       string   `json:"query"`
	Budget      int      `json:"budget"`
	Format      string   `json:"format"`
	Depth       int      `json:"depth"`
	// Compact emits only the symbol map, dependency edges, and Tier 2 signatures
	// (no full implementations or file skeletons) for fast inline orientation.
	Compact bool `json:"compact"`
	// AutoIndex uses a pointer so callers can distinguish an omitted field
	// (fall back to config.yml defaults) from an explicit false override.
	AutoIndex   *bool  `json:"auto_index"`
	Provider    string `json:"provider"`
	AllowRemote bool   `json:"allow_remote"`
}

// IndexParams carries decoded arguments for the ctx_index MCP tool.
type IndexParams struct {
	Repo        string   `json:"repo"`
	Repos       []string `json:"repos"`
	Workspace   string   `json:"workspace"`
	Full        bool     `json:"full"`
	Provider    string   `json:"provider"`
	AllowRemote bool     `json:"allow_remote"`
}

// StatusParams carries decoded arguments for the ctx_status MCP tool.
type StatusParams struct {
	Repo        string   `json:"repo"`
	Repos       []string `json:"repos"`
	Workspace   string   `json:"workspace"`
	Provider    string   `json:"provider"`
	AllowRemote bool     `json:"allow_remote"`
}

// Backend executes ctx-builder operations invoked by MCP tool calls.
type Backend interface {
	Query(ctx context.Context, params QueryParams) (string, error)
	Index(ctx context.Context, params IndexParams) (string, error)
	Explain(ctx context.Context, params QueryParams) (string, error)
	Status(ctx context.Context, params StatusParams) (string, error)
}

// ToolDefinition describes a single MCP tool entry returned by tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolDefinitions returns the static catalog of MCP tools exposed by ctx-builder.
func ToolDefinitions() []ToolDefinition {
	repoProp := map[string]any{
		"type":        "string",
		"description": "Path to the target repository, git worktree, or multi-repo umbrella directory (defaults to the server's configured --repo).",
	}
	reposProp := map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"description": "Optional list of repository paths to query or index together as a federated multi-repo workspace.",
	}
	workspaceProp := map[string]any{
		"type":        "string",
		"description": "Optional named multi-repo workspace configured under workspaces in config.yml.",
	}
	providerProp := map[string]any{
		"type":        "string",
		"description": "Optional named embedding provider from embedding-providers.yml.",
	}
	allowRemoteProp := map[string]any{
		"type":        "boolean",
		"description": "Explicitly permit a non-local embedding provider for this call.",
	}
	queryProp := map[string]any{
		"type":        "string",
		"description": "Raw natural-language work item, question, ticket, or stack trace (preserved verbatim).",
	}
	budgetProp := map[string]any{
		"type":        "integer",
		"description": "Maximum token budget for the packed context bundle (defaults to 4000 over MCP for inline-friendly output; pass 8000-12000 for larger bundles).",
	}
	compactProp := map[string]any{
		"type":        "boolean",
		"description": "Return a compact bundle containing only the symbol map, dependency edges, and signatures + doc comments (omits full bodies and file skeletons).",
	}
	depthProp := map[string]any{
		"type":        "integer",
		"description": "AST dependency graph expansion hop depth (defaults to config.yml).",
	}
	autoIndexProp := map[string]any{
		"type":        "boolean",
		"description": "Incrementally refresh stale files before querying (defaults to config.yml).",
	}

	return []ToolDefinition{
		{
			Name:        "ctx_query",
			Description: "Build a token-budgeted, dependency-aware codebase context bundle from a natural-language work item, question, or stack trace using hybrid vector + BM25 search and AST graph expansion.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":        queryProp,
					"repo":         repoProp,
					"repos":        reposProp,
					"workspace":    workspaceProp,
					"budget":       budgetProp,
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{"xml", "md", "json"},
						"description": "Output format for the packed bundle (defaults to config.yml).",
					},
					"depth":        depthProp,
					"compact":      compactProp,
					"auto_index":   autoIndexProp,
					"provider":     providerProp,
					"allow_remote": allowRemoteProp,
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "ctx_index",
			Description: "Incrementally parse ASTs and embed changed symbols for a repository worktree or multi-repo workspace into ctx-builder's external SQLite index.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":      repoProp,
					"repos":     reposProp,
					"workspace": workspaceProp,
					"full": map[string]any{
						"type":        "boolean",
						"description": "Rebuild the repository index from scratch instead of incrementally.",
					},
					"provider":     providerProp,
					"allow_remote": allowRemoteProp,
				},
			},
		},
		{
			Name:        "ctx_explain",
			Description: "Inspect hybrid retrieval scores, RRF ranks, AST graph hops, and token budget cutoffs for a query without building a full prompt.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":        queryProp,
					"repo":         repoProp,
					"repos":        reposProp,
					"workspace":    workspaceProp,
					"budget":       budgetProp,
					"depth":        depthProp,
					"compact":      compactProp,
					"auto_index":   autoIndexProp,
					"provider":     providerProp,
					"allow_remote": allowRemoteProp,
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "ctx_status",
			Description: "Show resolved repository paths, external SQLite index stats, staleness count, and active embedding provider.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         repoProp,
					"repos":        reposProp,
					"workspace":    workspaceProp,
					"provider":     providerProp,
					"allow_remote": allowRemoteProp,
				},
			},
		},
	}
}
