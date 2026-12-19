package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/romeldev/mssql-mcp/internal/config"
	"github.com/romeldev/mssql-mcp/internal/mssql"
	"github.com/romeldev/mssql-mcp/internal/tools"
)

type stubBackend struct {
	executeResult *mssql.QueryResult
	executeErr    error
	healthResult  *mssql.HealthInfo
	healthErr     error
}

func (s *stubBackend) ListTables(ctx context.Context, connID, schema, filter string, limit int) ([]mssql.TableInfo, error) {
	return nil, nil
}

func (s *stubBackend) DescribeTable(ctx context.Context, connID, schema, table string) (*mssql.TableDescription, error) {
	return nil, nil
}

func (s *stubBackend) SearchObjects(ctx context.Context, connID, query string, kinds []string, limit int) ([]mssql.ObjectMatch, error) {
	return nil, nil
}

func (s *stubBackend) GetObjectDefinition(ctx context.Context, connID, schema, name string) (*mssql.ObjectDefinition, error) {
	return nil, nil
}

func (s *stubBackend) ExecuteSQL(ctx context.Context, connID, query string, params []any, maxRows int) (*mssql.QueryResult, error) {
	return s.executeResult, s.executeErr
}

func (s *stubBackend) HealthCheck(ctx context.Context, connID string) (*mssql.HealthInfo, error) {
	return s.healthResult, s.healthErr
}

func (s *stubBackend) Close() error { return nil }

func testServer(backend *stubBackend) *Server {
	cfg := &config.Config{
		Connections: []config.Connection{{
			ID: "main", Host: "db.example.com", Database: "app", User: "reader", Password: "secret-password",
		}},
		Limits: config.Limits{MaxRows: 500, QueryTimeoutSeconds: 5, MaxResultBytes: 65536},
		Write:  config.WriteConfig{Enabled: false},
	}
	return New(tools.NewService(cfg, backend), "test-version", io.Discard)
}

func decodeLines(t *testing.T, output string) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	out := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("output line %d is not valid JSON: %v; line=%q", i+1, err, line)
		}
		if msg["jsonrpc"] != "2.0" {
			t.Errorf("line %d jsonrpc = %v", i+1, msg["jsonrpc"])
		}
		out = append(out, msg)
	}
	return out
}

func TestProtocolFlow(t *testing.T) {
	backend := &stubBackend{
		executeResult: &mssql.QueryResult{Columns: []string{"id"}, Rows: [][]any{{int64(42)}}},
		healthErr:     errors.New("backend unavailable"),
	}
	server := testServer(backend)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"abc","method":"tools/call","params":{"name":"list_connections","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"execute_sql","arguments":{"connection":"main","sql":"SELECT 42 AS id"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"health_check","arguments":{"connection":"main"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"unknown/method"}`,
		`{not valid json`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"list_tables","arguments":{"connection":"main","bogus":true}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"ping"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	responses := decodeLines(t, out.String())
	if len(responses) != 11 {
		t.Fatalf("responses = %d, want 11\n%s", len(responses), out.String())
	}

	// 1: initialize
	initResult := responses[0]["result"].(map[string]any)
	if initResult["protocolVersion"] != "2025-03-26" {
		t.Errorf("protocolVersion = %v", initResult["protocolVersion"])
	}
	caps := initResult["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Errorf("missing tools capability: %v", caps)
	}
	info := initResult["serverInfo"].(map[string]any)
	if info["name"] != "mssql-mcp" || info["version"] != "test-version" {
		t.Errorf("serverInfo = %v", info)
	}

	// 2: ping
	if result, ok := responses[1]["result"].(map[string]any); !ok || len(result) != 0 {
		t.Errorf("ping result = %v", responses[1]["result"])
	}

	// 3: tools/list
	toolList := responses[2]["result"].(map[string]any)["tools"].([]any)
	if len(toolList) != 7 {
		t.Errorf("tools len = %d, want 7", len(toolList))
	}

	// 4: list_connections preserves string id and hides secrets
	if responses[3]["id"] != "abc" {
		t.Errorf("string id not preserved: %v", responses[3]["id"])
	}
	listResult := responses[3]["result"].(map[string]any)
	if listResult["isError"] != false {
		t.Errorf("list_connections isError = %v", listResult["isError"])
	}
	content := listResult["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" {
		t.Errorf("content type = %v", content["type"])
	}
	text := content["text"].(string)
	if !strings.Contains(text, `"connections"`) {
		t.Errorf("unexpected list_connections text: %s", text)
	}
	if strings.Contains(text, "secret-password") || strings.Contains(text, "reader") {
		t.Errorf("list_connections leaked credentials: %s", text)
	}

	// 5: execute_sql result
	execResult := responses[4]["result"].(map[string]any)
	if execResult["isError"] != false {
		t.Errorf("execute isError = %v", execResult["isError"])
	}
	execText := execResult["content"].([]any)[0].(map[string]any)["text"].(string)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(execText), &parsed); err != nil {
		t.Fatalf("execute text invalid JSON: %v", err)
	}
	if parsed["row_count"].(float64) != 1 || parsed["truncated"] != false {
		t.Errorf("unexpected execute payload: %s", execText)
	}

	// 6: failed tool call is an MCP result with isError=true
	healthResult := responses[5]["result"].(map[string]any)
	if healthResult["isError"] != true {
		t.Errorf("health isError = %v", healthResult["isError"])
	}

	// 7: unknown method
	errObj := responses[6]["error"].(map[string]any)
	if errObj["code"].(float64) != -32601 {
		t.Errorf("unknown method code = %v", errObj["code"])
	}

	// 8: parse error with null id, server stays alive
	if responses[7]["id"] != nil {
		t.Errorf("parse error id = %v, want null", responses[7]["id"])
	}
	if responses[7]["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Errorf("parse error code = %v", responses[7]["error"])
	}

	// 9: unknown tool is a protocol error
	if responses[8]["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Errorf("unknown tool error = %v", responses[8])
	}

	// 10: invalid params is a protocol error
	if responses[9]["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Errorf("invalid params error = %v", responses[9])
	}

	// 11: server still responds after errors
	if responses[10]["id"].(float64) != 9 {
		t.Errorf("final ping id = %v", responses[10]["id"])
	}
}

func TestInitializeProtocolVersionNegotiation(t *testing.T) {
	cases := []struct {
		requested string
		want      string
	}{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"2025-11-25", "2025-11-25"},
		{"1999-01-01", "2025-06-18"},
		{"", "2025-06-18"},
	}
	for _, tc := range cases {
		t.Run(tc.requested, func(t *testing.T) {
			server := testServer(&stubBackend{})
			input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + tc.requested + `"}}` + "\n"
			var out bytes.Buffer
			if err := server.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
				t.Fatalf("Serve() error = %v", err)
			}
			responses := decodeLines(t, out.String())
			if len(responses) != 1 {
				t.Fatalf("responses = %d, want 1", len(responses))
			}
			got := responses[0]["result"].(map[string]any)["protocolVersion"]
			if got != tc.want {
				t.Errorf("protocolVersion = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestInvalidJSONLinesDoNotTerminateServer(t *testing.T) {
	server := testServer(&stubBackend{})
	input := "\n{bad}\n[]\n{\"jsonrpc\":\"1.0\",\"id\":1,\"method\":\"ping\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n"
	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	responses := decodeLines(t, out.String())
	if len(responses) != 4 {
		t.Fatalf("responses = %d, want 4\n%s", len(responses), out.String())
	}
	wantCodes := []float64{-32700, -32600, -32600}
	for i, want := range wantCodes {
		got := responses[i]["error"].(map[string]any)["code"].(float64)
		if got != want {
			t.Errorf("response %d code = %v, want %v", i, got, want)
		}
	}
	if responses[3]["id"].(float64) != 2 {
		t.Errorf("final response id = %v", responses[3]["id"])
	}
}

type blockingReader struct {
	started chan struct{}
	block   chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	<-r.block
	return 0, io.EOF
}

func TestServeStopsOnContextCancel(t *testing.T) {
	server := testServer(&stubBackend{})
	reader := &blockingReader{started: make(chan struct{}), block: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(ctx, reader, io.Discard)
	}()
	<-reader.started
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not stop after context cancellation")
	}
	close(reader.block)
}

func TestEmptyInputReturnsCleanly(t *testing.T) {
	server := testServer(&stubBackend{})
	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(""), &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("stdout not empty on EOF: %q", out.String())
	}
}
