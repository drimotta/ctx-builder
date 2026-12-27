package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

const (
	defaultProtocolVersion = "2025-03-26"
	serverName             = "ctx-builder"

	// serverInstructions is returned in InitializeResult.instructions so MCP
	// clients that lazy-load tool schemas still surface concise usage guidance
	// (e.g. via instructions.md) before the agent falls back to shell grepping.
	serverInstructions = `Use ctx-builder before grepping or reading multiple files in a repository to assemble a token-budgeted, AST-aware context bundle.

- ctx_query: Primary tool. Pass repo (absolute path to the repo/worktree) and query (verbatim natural-language question, ticket, or stack trace—do not strip timestamps, UUIDs, or file paths). Defaults to a 4000-token inline-friendly budget over MCP; pass compact: true for a fast symbol map + signatures + edges without full bodies/skeletons, or budget: 8000-12000 for deeper code context. Optional: budget, compact, format (xml|md|json), depth, auto_index.
- ctx_status: Check whether a repo/worktree is already indexed, how many files are stale, and which embedding provider is active.
- ctx_index: Build or incrementally refresh a repo's external SQLite index (pass full: true to rebuild from scratch).
- ctx_explain: Inspect hybrid vector + BM25 RRF scores, AST graph hops, and token budget cutoffs for a query.`

	// maxMessageBytes caps a single JSON-RPC line at 10 MiB so large pasted
	// stack traces or tickets do not trip bufio.Scanner's default 64 KiB limit.
	maxMessageBytes = 10 * 1024 * 1024

	codeParseError     = -32700
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// Server handles line-delimited JSON-RPC 2.0 MCP requests over stdio streams.
type Server struct {
	backend Backend
	version string
}

// NewServer constructs an MCP Server backed by backend and reporting version in
// initialize serverInfo metadata.
func NewServer(backend Backend, version string) *Server {
	if strings.TrimSpace(version) == "" {
		version = "dev"
	}
	return &Server{
		backend: backend,
		version: version,
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Serve reads newline-delimited JSON-RPC messages from in and writes responses
// to out until in reaches EOF or ctx is canceled.
//
// Lifecycle methods (initialize, ping, tools/list) run synchronously to keep
// handshake ordering deterministic, while tools/call requests dispatch
// concurrently so fast calls like ctx_status never block behind a cold index.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), maxMessageBytes)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	var (
		writeMu  sync.Mutex
		writeErr error
		wg       sync.WaitGroup
	)
	writeResp := func(resp rpcResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if writeErr != nil {
			return writeErr
		}
		if err := enc.Encode(resp); err != nil {
			writeErr = fmt.Errorf("write mcp response: %w", err)
			return writeErr
		}
		return nil
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			wg.Wait()
			return err
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if err := writeResp(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: codeParseError, Message: fmt.Sprintf("invalid JSON: %v", err)},
			}); err != nil {
				wg.Wait()
				return err
			}
			continue
		}

		// JSON-RPC notifications omit "id" (or pass null) and must not elicit a reply
		// per the MCP stdio specification.
		if isNotification(req.ID) {
			continue
		}

		if req.Method == "tools/call" {
			wg.Add(1)
			go func(r rpcRequest) {
				defer wg.Done()
				_ = writeResp(s.handleToolCall(ctx, r))
			}(req)
			continue
		}

		resp := s.handleSyncRequest(req)
		if err := writeResp(resp); err != nil {
			wg.Wait()
			return err
		}
	}

	wg.Wait()
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read mcp input: %w", err)
	}
	writeMu.Lock()
	err := writeErr
	writeMu.Unlock()
	return err
}

func (s *Server) handleSyncRequest(req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return s.handleInitialize(req)
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": ToolDefinitions()},
		}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: codeMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) handleInitialize(req rpcRequest) rpcResponse {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &params)

	version := defaultProtocolVersion
	switch params.ProtocolVersion {
	case "2024-11-05", "2025-03-26", "2025-06-18":
		version = params.ProtocolVersion
	}

	return rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    serverName,
				"version": s.version,
			},
			"instructions": serverInstructions,
		},
	}
}

func (s *Server) handleToolCall(ctx context.Context, req rpcRequest) rpcResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: codeInvalidParams, Message: "tools/call requires a non-empty tool name"},
		}
	}

	// Empty or omitted arguments normalize to an empty JSON object so tools with
	// all-optional parameters (such as ctx_status or ctx_index) decode cleanly.
	rawArgs := params.Arguments
	if len(bytesTrimSpace(rawArgs)) == 0 {
		rawArgs = []byte("{}")
	}

	if s.backend == nil {
		return toolErrorResponse(req.ID, errors.New("mcp backend is not configured"))
	}

	switch params.Name {
	case "ctx_query":
		var p QueryParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return invalidParamsResponse(req.ID, fmt.Sprintf("decode ctx_query arguments: %v", err))
		}
		if strings.TrimSpace(p.Query) == "" {
			return invalidParamsResponse(req.ID, "ctx_query requires a non-empty query string")
		}
		out, err := s.backend.Query(ctx, p)
		return toolResultResponse(req.ID, out, err)

	case "ctx_index":
		var p IndexParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return invalidParamsResponse(req.ID, fmt.Sprintf("decode ctx_index arguments: %v", err))
		}
		out, err := s.backend.Index(ctx, p)
		return toolResultResponse(req.ID, out, err)

	case "ctx_explain":
		var p QueryParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return invalidParamsResponse(req.ID, fmt.Sprintf("decode ctx_explain arguments: %v", err))
		}
		if strings.TrimSpace(p.Query) == "" {
			return invalidParamsResponse(req.ID, "ctx_explain requires a non-empty query string")
		}
		out, err := s.backend.Explain(ctx, p)
		return toolResultResponse(req.ID, out, err)

	case "ctx_status":
		var p StatusParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return invalidParamsResponse(req.ID, fmt.Sprintf("decode ctx_status arguments: %v", err))
		}
		out, err := s.backend.Status(ctx, p)
		return toolResultResponse(req.ID, out, err)

	default:
		return invalidParamsResponse(req.ID, fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

func isNotification(id json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(id))
	return trimmed == "" || trimmed == "null"
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func invalidParamsResponse(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: codeInvalidParams, Message: msg},
	}
}

// toolResultResponse maps backend errors into MCP CallToolResult{isError: true}
// rather than JSON-RPC transport errors so coding agents receive actionable
// diagnostics (such as privacy-guard blocks or missing Ollama servers) inline.
func toolResultResponse(id json.RawMessage, out string, err error) rpcResponse {
	if err != nil {
		return toolErrorResponse(id, err)
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: callToolResult{
			Content: []textContent{{Type: "text", Text: out}},
		},
	}
}

func toolErrorResponse(id json.RawMessage, err error) rpcResponse {
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: callToolResult{
			Content: []textContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		},
	}
}
