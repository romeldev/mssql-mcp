// Package tools implements the MCP tools and their validation/limits.
package tools

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/romeldev/mssql-mcp/internal/config"
	"github.com/romeldev/mssql-mcp/internal/mssql"
	"github.com/romeldev/mssql-mcp/internal/sqlguard"
)

const (
	maxListTablesLimit    = 500
	maxSearchObjectsLimit = 200
	defaultListTables     = 200
	defaultSearchObjects  = 50
)

// Backend is the database-facing implementation used by the tools. Tests can
// inject a fake.
type Backend interface {
	ListTables(ctx context.Context, connID, schema, filter string, limit int) ([]mssql.TableInfo, error)
	DescribeTable(ctx context.Context, connID, schema, table string) (*mssql.TableDescription, error)
	SearchObjects(ctx context.Context, connID, query string, kinds []string, limit int) ([]mssql.ObjectMatch, error)
	GetObjectDefinition(ctx context.Context, connID, schema, name string) (*mssql.ObjectDefinition, error)
	ExecuteSQL(ctx context.Context, connID, query string, params []any, maxRows int) (*mssql.QueryResult, error)
	HealthCheck(ctx context.Context, connID string) (*mssql.HealthInfo, error)
	Close() error
}

// ProtocolError is reported as a JSON-RPC error rather than a tool result.
type ProtocolError struct {
	Code    int
	Message string
}

func (e *ProtocolError) Error() string { return e.Message }

// Result is the textual result of a tool call.
type Result struct {
	Text    string
	IsError bool
}

// ToolDef is the MCP tool descriptor.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Service exposes the configured tools over a Backend.
type Service struct {
	cfg     *config.Config
	backend Backend
	byID    map[string]config.Connection
}

// NewService builds a Service from validated configuration and a backend.
func NewService(cfg *config.Config, backend Backend) *Service {
	byID := make(map[string]config.Connection)
	if cfg != nil {
		for _, c := range cfg.Connections {
			byID[c.ID] = c
		}
	}
	return &Service{cfg: cfg, backend: backend, byID: byID}
}

// Close closes the underlying backend.
func (s *Service) Close() error {
	if s.backend == nil {
		return nil
	}
	return s.backend.Close()
}

// ListTools returns the MCP tool catalog in a stable order.
func (s *Service) ListTools() []ToolDef {
	return []ToolDef{
		{
			Name:        "list_connections",
			Description: "List configured SQL Server connections with their non-sensitive target metadata.",
			InputSchema: schemaObject(map[string]any{}, nil),
		},
		{
			Name:        "list_tables",
			Description: "List user tables for a connection, optionally filtered by schema or table-name substring.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
				"schema":     stringProperty("Optional schema name filter."),
				"filter":     stringProperty("Optional case-insensitive substring of the table name."),
				"limit":      integerProperty("Maximum rows to return (default 200, max 500).", 1, maxListTablesLimit),
			}, []string{"connection"}),
		},
		{
			Name:        "describe_table",
			Description: "Describe a table: columns, primary key, indexes, and foreign keys.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
				"table":      stringProperty("Table name."),
				"schema":     stringProperty("Schema name (default dbo)."),
			}, []string{"connection", "table"}),
		},
		{
			Name:        "search_objects",
			Description: "Search tables, columns, views, procedures, and functions by case-insensitive name substring.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
				"query":      stringProperty("Case-insensitive substring to search for."),
				"kinds": map[string]any{
					"type":        "array",
					"description": "Optional object kinds to include (default: all).",
					"items": map[string]any{
						"type": "string",
						"enum": []string{"table", "column", "view", "procedure", "function"},
					},
				},
				"limit": integerProperty("Maximum results (default 50, max 200).", 1, maxSearchObjectsLimit),
			}, []string{"connection", "query"}),
		},
		{
			Name:        "get_object_definition",
			Description: "Get the SQL definition and direct dependencies of a procedure, view, function, or trigger.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
				"name":       stringProperty("Object name."),
				"schema":     stringProperty("Schema name (default dbo)."),
			}, []string{"connection", "name"}),
		},
		{
			Name:        "execute_sql",
			Description: "Execute one SQL statement with bound parameters, subject to read-only/write guardrails and configured limits.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
				"sql":        stringProperty("Single SQL statement. Use parameters instead of string concatenation."),
				"params": map[string]any{
					"description": "Optional positional array (@p1..@pN) or object with valid parameter names (@name).",
					"oneOf": []any{
						map[string]any{"type": "array", "items": map[string]any{}},
						map[string]any{"type": "object"},
					},
				},
				"max_rows": integerProperty("Maximum rows to return; cannot exceed the configured max_rows.", 1, 0),
			}, []string{"connection", "sql"}),
		},
		{
			Name:        "health_check",
			Description: "Connect and return server name, database, version, and latency.",
			InputSchema: schemaObject(map[string]any{
				"connection": stringProperty("Connection id from list_connections."),
			}, []string{"connection"}),
		},
	}
}

func schemaObject(properties map[string]any, required []string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func stringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func integerProperty(description string, minimum, maximum int) map[string]any {
	prop := map[string]any{"type": "integer", "description": description, "minimum": minimum}
	if maximum > 0 {
		prop["maximum"] = maximum
	}
	return prop
}

// Call dispatches one tools/call request. Invalid protocol-level arguments
// return a ProtocolError; tool execution failures return Result{IsError:true}.
func (s *Service) Call(ctx context.Context, name string, rawArgs json.RawMessage) (Result, *ProtocolError) {
	switch name {
	case "list_connections":
		var args struct{}
		if perr := decodeArgs(rawArgs, &args); perr != nil {
			return Result{}, perr
		}
		return s.callListConnections()
	case "list_tables":
		return s.callListTables(ctx, rawArgs)
	case "describe_table":
		return s.callDescribeTable(ctx, rawArgs)
	case "search_objects":
		return s.callSearchObjects(ctx, rawArgs)
	case "get_object_definition":
		return s.callGetObjectDefinition(ctx, rawArgs)
	case "execute_sql":
		return s.callExecuteSQL(ctx, rawArgs)
	case "health_check":
		return s.callHealthCheck(ctx, rawArgs)
	default:
		return Result{}, &ProtocolError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", name)}
	}
}

func (s *Service) callListConnections() (Result, *ProtocolError) {
	connections := make([]config.SafeConnection, 0, len(s.byID))
	if s.cfg != nil {
		for _, c := range s.cfg.Connections {
			connections = append(connections, c.Safe())
		}
	}
	text, err := marshalCompact(map[string]any{"connections": connections})
	if err != nil {
		return Result{Text: "failed to encode connection list", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) callListTables(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string `json:"connection"`
		Schema     string `json:"schema"`
		Filter     string `json:"filter"`
		Limit      *int   `json:"limit"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	limit := defaultListTables
	if args.Limit != nil {
		if *args.Limit < 1 {
			return Result{}, invalidArgument("limit must be >= 1")
		}
		limit = *args.Limit
	}
	if limit > maxListTablesLimit {
		limit = maxListTablesLimit
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	tables, err := s.backend.ListTables(tctx, args.Connection, args.Schema, args.Filter, limit)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if tables == nil {
		tables = []mssql.TableInfo{}
	}
	text, err := marshalCompact(map[string]any{"tables": tables})
	if err != nil {
		return Result{Text: "failed to encode table list", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) callDescribeTable(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string `json:"connection"`
		Table      string `json:"table"`
		Schema     string `json:"schema"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	if strings.TrimSpace(args.Table) == "" {
		return Result{}, invalidArgument("table is required")
	}
	if args.Schema == "" {
		args.Schema = "dbo"
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	desc, err := s.backend.DescribeTable(tctx, args.Connection, args.Schema, args.Table)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if desc == nil {
		return Result{Text: "table description unavailable", IsError: true}, nil
	}
	if desc.Columns == nil {
		desc.Columns = []mssql.ColumnInfo{}
	}
	if desc.Indexes == nil {
		desc.Indexes = []mssql.IndexInfo{}
	}
	if desc.ForeignKeys == nil {
		desc.ForeignKeys = []mssql.ForeignKeyInfo{}
	}
	text, err := marshalCompact(desc)
	if err != nil {
		return Result{Text: "failed to encode table description", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) callSearchObjects(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string   `json:"connection"`
		Query      string   `json:"query"`
		Kinds      []string `json:"kinds"`
		Limit      *int     `json:"limit"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	if strings.TrimSpace(args.Query) == "" {
		return Result{}, invalidArgument("query is required")
	}
	for _, kind := range args.Kinds {
		if !validKind(kind) {
			return Result{}, invalidArgument(fmt.Sprintf("unknown kind %q", kind))
		}
	}
	limit := defaultSearchObjects
	if args.Limit != nil {
		if *args.Limit < 1 {
			return Result{}, invalidArgument("limit must be >= 1")
		}
		limit = *args.Limit
	}
	if limit > maxSearchObjectsLimit {
		limit = maxSearchObjectsLimit
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	objects, err := s.backend.SearchObjects(tctx, args.Connection, args.Query, args.Kinds, limit)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if objects == nil {
		objects = []mssql.ObjectMatch{}
	}
	text, err := marshalCompact(map[string]any{"objects": objects})
	if err != nil {
		return Result{Text: "failed to encode search results", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func validKind(kind string) bool {
	switch kind {
	case "table", "column", "view", "procedure", "function":
		return true
	default:
		return false
	}
}

func (s *Service) callGetObjectDefinition(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string `json:"connection"`
		Name       string `json:"name"`
		Schema     string `json:"schema"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	if strings.TrimSpace(args.Name) == "" {
		return Result{}, invalidArgument("name is required")
	}
	if args.Schema == "" {
		args.Schema = "dbo"
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	def, err := s.backend.GetObjectDefinition(tctx, args.Connection, args.Schema, args.Name)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if def == nil {
		return Result{Text: "object definition unavailable", IsError: true}, nil
	}
	if def.Dependencies == nil {
		def.Dependencies = []mssql.Dependency{}
	}
	text, err := marshalCompact(def)
	if err != nil {
		return Result{Text: "failed to encode object definition", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) callExecuteSQL(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string          `json:"connection"`
		SQL        string          `json:"sql"`
		Params     json.RawMessage `json:"params"`
		MaxRows    *int            `json:"max_rows"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	if strings.TrimSpace(args.SQL) == "" {
		return Result{}, invalidArgument("sql is required")
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	params, perr := parseParams(args.Params)
	if perr != nil {
		return Result{}, perr
	}
	maxRows := s.cfg.Limits.MaxRows
	if args.MaxRows != nil {
		if *args.MaxRows < 1 {
			return Result{}, invalidArgument("max_rows must be >= 1")
		}
		if *args.MaxRows < maxRows {
			maxRows = *args.MaxRows
		}
	}

	allowWrite := s.cfg.WritesAllowed(args.Connection)
	if err := sqlguard.Validate(args.SQL, allowWrite); err != nil {
		return Result{Text: err.Error(), IsError: true}, nil
	}

	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	result, err := s.backend.ExecuteSQL(tctx, args.Connection, args.SQL, params, maxRows)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if result == nil {
		result = &mssql.QueryResult{}
	}
	if result.Columns == nil {
		result.Columns = []string{}
	}
	if result.Rows == nil {
		result.Rows = [][]any{}
	}
	result.RowCount = len(result.Rows)

	text, err := fitResult(result, s.cfg.Limits.MaxResultBytes)
	if err != nil {
		return Result{Text: err.Error(), IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) callHealthCheck(ctx context.Context, rawArgs json.RawMessage) (Result, *ProtocolError) {
	var args struct {
		Connection string `json:"connection"`
	}
	if perr := decodeArgs(rawArgs, &args); perr != nil {
		return Result{}, perr
	}
	if strings.TrimSpace(args.Connection) == "" {
		return Result{}, invalidArgument("connection is required")
	}
	if _, perr := s.connection(args.Connection); perr != nil {
		return Result{}, perr
	}
	tctx, cancel := s.queryContext(ctx)
	defer cancel()
	health, err := s.backend.HealthCheck(tctx, args.Connection)
	if err != nil {
		return s.toolError(tctx, err), nil
	}
	if health == nil {
		health = &mssql.HealthInfo{OK: true}
	}
	text, err := marshalCompact(health)
	if err != nil {
		return Result{Text: "failed to encode health check", IsError: true}, nil
	}
	return Result{Text: text}, nil
}

func (s *Service) connection(connID string) (config.Connection, *ProtocolError) {
	if _, ok := s.byID[connID]; !ok {
		return config.Connection{}, &ProtocolError{Code: -32602, Message: fmt.Sprintf("unknown connection %q", connID)}
	}
	return s.byID[connID], nil
}

func (s *Service) queryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	seconds := config.DefaultQueryTimeoutSeconds
	if s.cfg != nil && s.cfg.Limits.QueryTimeoutSeconds > 0 {
		seconds = s.cfg.Limits.QueryTimeoutSeconds
	}
	return context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
}

func (s *Service) toolError(ctx context.Context, err error) Result {
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		seconds := config.DefaultQueryTimeoutSeconds
		if s.cfg != nil && s.cfg.Limits.QueryTimeoutSeconds > 0 {
			seconds = s.cfg.Limits.QueryTimeoutSeconds
		}
		return Result{Text: fmt.Sprintf("query timed out after %d seconds", seconds), IsError: true}
	}
	return Result{Text: err.Error(), IsError: true}
}

func invalidArgument(message string) *ProtocolError {
	return &ProtocolError{Code: -32602, Message: "invalid arguments: " + message}
}

func decodeArgs(raw json.RawMessage, dst any) *ProtocolError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidArgument("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidArgument(err.Error())
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return invalidArgument("unexpected trailing data in arguments")
	}
	return nil
}

func parseParams(raw json.RawMessage) ([]any, *ProtocolError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '[':
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var values []any
		if err := dec.Decode(&values); err != nil {
			return nil, invalidArgument("params must be a JSON array or object")
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return nil, invalidArgument("invalid trailing data in params")
		}
		params := make([]any, 0, len(values))
		for i, value := range values {
			converted, err := normalizeParamValue(value)
			if err != nil {
				return nil, invalidArgument(fmt.Sprintf("params[%d]: %s", i, err.Error()))
			}
			params = append(params, sql.Named(fmt.Sprintf("p%d", i+1), converted))
		}
		return params, nil
	case '{':
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var values map[string]any
		if err := dec.Decode(&values); err != nil {
			return nil, invalidArgument("params must be a JSON array or object")
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return nil, invalidArgument("invalid trailing data in params")
		}
		keys := make([]string, 0, len(values))
		for key := range values {
			if !validParamName(key) {
				return nil, invalidArgument(fmt.Sprintf("invalid parameter name %q", key))
			}
			keys = append(keys, key)
		}
		sort.Strings(keys)
		params := make([]any, 0, len(keys))
		for _, key := range keys {
			converted, err := normalizeParamValue(values[key])
			if err != nil {
				return nil, invalidArgument(fmt.Sprintf("params.%s: %s", key, err.Error()))
			}
			params = append(params, sql.Named(key, converted))
		}
		return params, nil
	default:
		return nil, invalidArgument("params must be a JSON array or object")
	}
}

func validParamName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

func normalizeParamValue(value any) (any, error) {
	switch v := value.(type) {
	case nil, bool, string:
		return v, nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, nil
		}
		if f, err := v.Float64(); err == nil {
			return f, nil
		}
		return nil, fmt.Errorf("invalid number")
	default:
		return nil, fmt.Errorf("parameter values must be scalar")
	}
}

func marshalCompact(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func fitResult(result *mssql.QueryResult, maxBytes int) (string, error) {
	base := *result
	base.RowCount = len(result.Rows)
	full, err := marshalCompact(&base)
	if err != nil {
		return "", fmt.Errorf("failed to encode query result")
	}
	if len(full) <= maxBytes {
		return full, nil
	}
	if len(result.Rows) == 0 {
		return "", fmt.Errorf("result exceeds max_result_bytes limit of %d bytes", maxBytes)
	}
	lo, hi := 1, len(result.Rows)
	best := -1
	bestJSON := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := base
		candidate.Rows = result.Rows[:mid]
		candidate.RowCount = mid
		candidate.Truncated = true
		encoded, err := marshalCompact(&candidate)
		if err != nil {
			return "", fmt.Errorf("failed to encode query result")
		}
		if len(encoded) <= maxBytes {
			best = mid
			bestJSON = encoded
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 1 {
		return "", fmt.Errorf("result exceeds max_result_bytes limit of %d bytes even with a single row", maxBytes)
	}
	return bestJSON, nil
}
