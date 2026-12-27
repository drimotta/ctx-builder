package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/mcp"
)

type stubBackend struct {
	gotQuery   mcp.QueryParams
	gotIndex   mcp.IndexParams
	gotExplain mcp.QueryParams
	gotStatus  mcp.StatusParams

	queryResp   string
	queryErr    error
	indexResp   string
	indexErr    error
	explainResp string
	explainErr  error
	statusResp  string
	statusErr   error
}

func (s *stubBackend) Query(_ context.Context, p mcp.QueryParams) (string, error) {
	s.gotQuery = p
	return s.queryResp, s.queryErr
}

func (s *stubBackend) Index(_ context.Context, p mcp.IndexParams) (string, error) {
	s.gotIndex = p
	return s.indexResp, s.indexErr
}

func (s *stubBackend) Explain(_ context.Context, p mcp.QueryParams) (string, error) {
	s.gotExplain = p
	return s.explainResp, s.explainErr
}

func (s *stubBackend) Status(_ context.Context, p mcp.StatusParams) (string, error) {
	s.gotStatus = p
	return s.statusResp, s.statusErr
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func runSession(t *testing.T, backend mcp.Backend, lines ...string) []rpcResponse {
	t.Helper()
	input := strings.Join(lines, "\n") + "\n"
	var out bytes.Buffer
	srv := mcp.NewServer(backend, "0.1.0")
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve returned unexpected error: %v", err)
	}

	rawLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if strings.TrimSpace(out.String()) == "" {
		return nil
	}
	resps := make([]rpcResponse, 0, len(rawLines))
	for _, line := range rawLines {
		var r rpcResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("invalid JSON-RPC response line %q: %v", line, err)
		}
		resps = append(resps, r)
	}
	return resps
}

func TestServerHandshakeAndToolsList(t *testing.T) {
	resps := runSession(t, &stubBackend{},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
	)

	// Notification must not produce a response: expect 3 responses total.
	if len(resps) != 3 {
		t.Fatalf("expected 3 responses, got %d: %+v", len(resps), resps)
	}

	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(resps[0].Result, &initRes); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if initRes.ProtocolVersion != "2025-03-26" {
		t.Errorf("protocolVersion = %q, want 2025-03-26", initRes.ProtocolVersion)
	}
	if initRes.ServerInfo.Name != "ctx-builder" || initRes.ServerInfo.Version != "0.1.0" {
		t.Errorf("unexpected serverInfo: %+v", initRes.ServerInfo)
	}
	if initRes.Capabilities.Tools == nil {
		t.Errorf("expected tools capability to be declared")
	}
	for _, want := range []string{"ctx_query", "ctx_status", "ctx_index", "ctx_explain"} {
		if !strings.Contains(initRes.Instructions, want) {
			t.Errorf("initialize instructions missing %q: %q", want, initRes.Instructions)
		}
	}

	if resps[1].Error != nil || string(resps[1].Result) != "{}" {
		t.Errorf("expected empty ping result, got result=%s err=%+v", resps[1].Result, resps[1].Error)
	}

	var listRes struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resps[2].Result, &listRes); err != nil {
		t.Fatalf("unmarshal tools/list result: %v", err)
	}
	wantNames := map[string]bool{
		"ctx_query":   false,
		"ctx_index":   false,
		"ctx_explain": false,
		"ctx_status":  false,
	}
	for _, tool := range listRes.Tools {
		if _, ok := wantNames[tool.Name]; ok {
			wantNames[tool.Name] = true
		}
		if tool.Description == "" {
			t.Errorf("tool %q missing description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("tool %q inputSchema.type = %v, want object", tool.Name, tool.InputSchema["type"])
		}
	}
	for name, seen := range wantNames {
		if !seen {
			t.Errorf("tools/list missing expected tool %q", name)
		}
	}
}

func TestServerToolCallsDispatchAndPreserveRawQuery(t *testing.T) {
	rawAlert := "  2026-12-27T12:00:00Z trace_id=019555aa-1234-7000-8000-abcdef123456 ERROR Song.RefreshMetadata  "
	backend := &stubBackend{
		queryResp:   "<context>bundle</context>",
		indexResp:   "indexed /repo: files_indexed=3",
		explainResp: "score=0.031",
		statusResp:  "repo: /repo (indexed)",
	}

	queryCall, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "ctx_query",
			"arguments": map[string]any{
				"repo":         "/repo",
				"query":        rawAlert,
				"budget":       6000,
				"format":       "xml",
				"depth":        2,
				"auto_index":   false,
				"provider":     "local-ollama",
				"allow_remote": false,
			},
		},
	})

	resps := runSession(t, backend,
		string(queryCall),
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"ctx_index","arguments":{"repo":"/repo","full":true}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"ctx_explain","arguments":{"repo":"/repo","query":"how does packing work"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"ctx_status","arguments":{"repo":"/repo"}}}`,
	)

	if len(resps) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(resps))
	}

	// Verify raw query is preserved verbatim (never stripped or trimmed).
	if backend.gotQuery.Query != rawAlert {
		t.Errorf("gotQuery.Query = %q, want %q", backend.gotQuery.Query, rawAlert)
	}
	if backend.gotQuery.Repo != "/repo" || backend.gotQuery.Budget != 6000 || backend.gotQuery.Format != "xml" || backend.gotQuery.Depth != 2 {
		t.Errorf("unexpected gotQuery params: %+v", backend.gotQuery)
	}
	if backend.gotQuery.AutoIndex == nil || *backend.gotQuery.AutoIndex != false {
		t.Errorf("expected AutoIndex=false pointer, got %v", backend.gotQuery.AutoIndex)
	}
	if !backend.gotIndex.Full || backend.gotIndex.Repo != "/repo" {
		t.Errorf("unexpected gotIndex params: %+v", backend.gotIndex)
	}
	if backend.gotExplain.Query != "how does packing work" || backend.gotExplain.Repo != "/repo" {
		t.Errorf("unexpected gotExplain params: %+v", backend.gotExplain)
	}
	if backend.gotStatus.Repo != "/repo" {
		t.Errorf("unexpected gotStatus params: %+v", backend.gotStatus)
	}

	var callRes struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resps[0].Result, &callRes); err != nil {
		t.Fatalf("unmarshal ctx_query call result: %v", err)
	}
	if callRes.IsError || len(callRes.Content) != 1 || callRes.Content[0].Text != "<context>bundle</context>" {
		t.Errorf("unexpected ctx_query result: %+v", callRes)
	}
}

func TestServerErrorsAndToolErrorPropagation(t *testing.T) {
	backend := &stubBackend{
		queryErr: errors.New("remote provider blocked"),
	}

	resps := runSession(t, backend,
		`not valid json`,
		`{"jsonrpc":"2.0","id":1,"method":"unknown/method"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ctx_query","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ctx_query","arguments":{"query":"find auth"}}}`,
	)

	if len(resps) != 5 {
		t.Fatalf("expected 5 responses, got %d", len(resps))
	}
	if resps[0].Error == nil || resps[0].Error.Code != -32700 {
		t.Errorf("expected parse error -32700, got %+v", resps[0].Error)
	}
	if resps[1].Error == nil || resps[1].Error.Code != -32601 {
		t.Errorf("expected method not found -32601, got %+v", resps[1].Error)
	}
	if resps[2].Error == nil || resps[2].Error.Code != -32602 {
		t.Errorf("expected invalid params -32602 for unknown tool, got %+v", resps[2].Error)
	}
	if resps[3].Error == nil || resps[3].Error.Code != -32602 {
		t.Errorf("expected invalid params -32602 for missing query, got %+v", resps[3].Error)
	}

	// Backend errors should surface as MCP CallToolResult{isError: true} rather than transport errors.
	if resps[4].Error != nil {
		t.Fatalf("expected tool error inside result, got JSON-RPC error %+v", resps[4].Error)
	}
	var toolRes struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resps[4].Result, &toolRes); err != nil {
		t.Fatalf("unmarshal tool error result: %v", err)
	}
	if !toolRes.IsError || len(toolRes.Content) != 1 || !strings.Contains(toolRes.Content[0].Text, "remote provider blocked") {
		t.Errorf("expected isError=true with backend message, got %+v", toolRes)
	}
}
