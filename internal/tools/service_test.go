package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/romeldev/mssql-mcp/internal/config"
	"github.com/romeldev/mssql-mcp/internal/mssql"
)

type fakeBackend struct {
	calls int

	lastConn   string
	lastSchema string
	lastFilter string
	lastTable  string
	lastQuery  string
	lastName   string
	lastKinds  []string
	lastLimit  int
	lastSQL    string
	lastParams []any
	lastMax    int

	listTablesResult    []mssql.TableInfo
	listTablesErr       error
	describeResult      *mssql.TableDescription
	describeErr         error
	searchResult        []mssql.ObjectMatch
	searchErr           error
	definitionResult    *mssql.ObjectDefinition
	definitionErr       error
	executeResult       *mssql.QueryResult
	executeErr          error
	healthResult        *mssql.HealthInfo
	healthErr           error
	closeCalled         bool
	healthDeadlineError bool
}

func (f *fakeBackend) ListTables(ctx context.Context, connID, schema, filter string, limit int) ([]mssql.TableInfo, error) {
	f.calls++
	f.lastConn, f.lastSchema, f.lastFilter, f.lastLimit = connID, schema, filter, limit
	return f.listTablesResult, f.listTablesErr
}

func (f *fakeBackend) DescribeTable(ctx context.Context, connID, schema, table string) (*mssql.TableDescription, error) {
	f.calls++
	f.lastConn, f.lastSchema, f.lastTable = connID, schema, table
	return f.describeResult, f.describeErr
}

func (f *fakeBackend) SearchObjects(ctx context.Context, connID, query string, kinds []string, limit int) ([]mssql.ObjectMatch, error) {
	f.calls++
	f.lastConn, f.lastQuery, f.lastKinds, f.lastLimit = connID, query, kinds, limit
	return f.searchResult, f.searchErr
}

func (f *fakeBackend) GetObjectDefinition(ctx context.Context, connID, schema, name string) (*mssql.ObjectDefinition, error) {
	f.calls++
	f.lastConn, f.lastSchema, f.lastName = connID, schema, name
	return f.definitionResult, f.definitionErr
}

func (f *fakeBackend) ExecuteSQL(ctx context.Context, connID, query string, params []any, maxRows int) (*mssql.QueryResult, error) {
	f.calls++
	f.lastConn, f.lastSQL, f.lastParams, f.lastMax = connID, query, params, maxRows
	if f.healthDeadlineError {
		return nil, context.DeadlineExceeded
	}
	return f.executeResult, f.executeErr
}

func (f *fakeBackend) HealthCheck(ctx context.Context, connID string) (*mssql.HealthInfo, error) {
	f.calls++
	f.lastConn = connID
	if f.healthDeadlineError {
		return nil, context.DeadlineExceeded
	}
	return f.healthResult, f.healthErr
}

func (f *fakeBackend) Close() error {
	f.closeCalled = true
	return nil
}

func testConfig(maxRows, maxResultBytes int, writeEnabled bool, writeConns []string) *config.Config {
	return &config.Config{
		Connections: []config.Connection{
			{
				ID: "main", Description: "Main database", Host: "db.example.com", Database: "app",
				User: "reader", Password: "secret-password",
			},
			{
				ID: "other", Host: "db2.example.com", Database: "app2", User: "reader2", Password: "secret2",
			},
		},
		Limits: config.Limits{MaxRows: maxRows, QueryTimeoutSeconds: 5, MaxResultBytes: maxResultBytes},
		Write:  config.WriteConfig{Enabled: writeEnabled, Connections: writeConns},
	}
}

func call(t *testing.T, svc *Service, name, rawArgs string) (Result, *ProtocolError) {
	t.Helper()
	return svc.Call(context.Background(), name, json.RawMessage(rawArgs))
}

func decodeMap(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not valid JSON: %v; text=%q", err, text)
	}
	return out
}

func TestListToolsCatalog(t *testing.T) {
	svc := NewService(testConfig(500, 65536, false, nil), &fakeBackend{})
	defs := svc.ListTools()
	want := []string{"list_connections", "list_tables", "describe_table", "search_objects", "get_object_definition", "execute_sql", "health_check"}
	if len(defs) != len(want) {
		t.Fatalf("tools len = %d, want %d", len(defs), len(want))
	}
	for i, name := range want {
		if defs[i].Name != name {
			t.Errorf("tool[%d] = %q, want %q", i, defs[i].Name, name)
		}
		if defs[i].Description == "" || defs[i].InputSchema == nil {
			t.Errorf("tool %s missing description/schema", name)
		}
	}
}

func TestListConnectionsHidesSecrets(t *testing.T) {
	cfg := testConfig(500, 65536, false, nil)
	cfg.Connections = append(cfg.Connections, config.Connection{
		ID: "dsnconn", Host: "dsn.example.com", Database: "dsndb",
		DSN: "sqlserver://dsnuser:dsn-secret@dsn.example.com?database=dsndb",
	})
	backend := &fakeBackend{}
	svc := NewService(cfg, backend)
	res, perr := call(t, svc, "list_connections", `{}`)
	if perr != nil {
		t.Fatalf("protocol error: %v", perr)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Text)
	}
	for _, secret := range []string{"secret-password", "secret2", "reader", "dsn-secret", "dsnuser", "sqlserver://"} {
		if strings.Contains(res.Text, secret) {
			t.Errorf("list_connections leaked %q: %s", secret, res.Text)
		}
	}
	if backend.calls != 0 {
		t.Errorf("list_connections must not hit the backend")
	}
	data := decodeMap(t, res.Text)
	conns, ok := data["connections"].([]any)
	if !ok || len(conns) != 3 {
		t.Fatalf("unexpected connections payload: %s", res.Text)
	}
	first := conns[0].(map[string]any)
	if first["id"] != "main" || first["database"] != "app" || first["host"] != "db.example.com" || first["description"] != "Main database" {
		t.Errorf("unexpected connection fields: %v", first)
	}
	if _, exists := first["password"]; exists {
		t.Errorf("password field present in safe view: %v", first)
	}
}

func TestListTablesLimitsAndFilters(t *testing.T) {
	backend := &fakeBackend{listTablesResult: []mssql.TableInfo{{Schema: "dbo", Name: "Users", EstimatedRows: 12}}}
	svc := NewService(testConfig(500, 65536, false, nil), backend)

	res, perr := call(t, svc, "list_tables", `{"connection":"main","schema":"sales","filter":"ord"}`)
	if perr != nil || res.IsError {
		t.Fatalf("list_tables failed: perr=%v res=%+v", perr, res)
	}
	if backend.lastLimit != 200 || backend.lastSchema != "sales" || backend.lastFilter != "ord" {
		t.Errorf("unexpected backend args: limit=%d schema=%q filter=%q", backend.lastLimit, backend.lastSchema, backend.lastFilter)
	}
	data := decodeMap(t, res.Text)
	tables := data["tables"].([]any)
	if len(tables) != 1 || tables[0].(map[string]any)["name"] != "Users" {
		t.Errorf("unexpected tables payload: %s", res.Text)
	}

	_, perr = call(t, svc, "list_tables", `{"connection":"main","limit":9999}`)
	if perr != nil {
		t.Fatalf("unexpected protocol error: %v", perr)
	}
	if backend.lastLimit != 500 {
		t.Errorf("limit not clamped: %d", backend.lastLimit)
	}
	_, perr = call(t, svc, "list_tables", `{"connection":"main","limit":0}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("limit 0 error = %v, want -32602", perr)
	}
	_, perr = call(t, svc, "list_tables", `{"connection":"main","unknown":1}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("unknown field error = %v, want -32602", perr)
	}
	_, perr = call(t, svc, "list_tables", `{"schema":"dbo"}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("missing connection error = %v, want -32602", perr)
	}
}

func TestDescribeTableDefaultsAndOutput(t *testing.T) {
	def := "0"
	backend := &fakeBackend{describeResult: &mssql.TableDescription{
		Schema: "dbo", Table: "Users",
		Columns:    []mssql.ColumnInfo{{Name: "id", Type: "int", Nullable: false, MaxLength: 4, Precision: 10, Scale: 0, Identity: true, Default: &def}},
		PrimaryKey: &mssql.IndexInfo{Name: "PK_Users", Unique: true, Columns: []string{"id"}},
		Indexes:    []mssql.IndexInfo{{Name: "PK_Users", Unique: true, Columns: []string{"id"}}},
		ForeignKeys: []mssql.ForeignKeyInfo{{
			Name: "FK_Users_Roles", Columns: []string{"role_id"}, ReferencedSchema: "dbo",
			ReferencedTable: "Roles", ReferencedColumns: []string{"id"},
		}},
	}}
	svc := NewService(testConfig(500, 65536, false, nil), backend)
	res, perr := call(t, svc, "describe_table", `{"connection":"main","table":"Users"}`)
	if perr != nil || res.IsError {
		t.Fatalf("describe_table failed: perr=%v res=%+v", perr, res)
	}
	if backend.lastSchema != "dbo" || backend.lastTable != "Users" {
		t.Errorf("schema default not applied: %q %q", backend.lastSchema, backend.lastTable)
	}
	data := decodeMap(t, res.Text)
	if data["table"] != "Users" || data["primary_key"] == nil || len(data["columns"].([]any)) != 1 || len(data["foreign_keys"].([]any)) != 1 {
		t.Errorf("unexpected description payload: %s", res.Text)
	}
	_, perr = call(t, svc, "describe_table", `{"connection":"main"}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("missing table error = %v", perr)
	}
}

func TestSearchObjectsAndDefinition(t *testing.T) {
	backend := &fakeBackend{
		searchResult: []mssql.ObjectMatch{{Schema: "dbo", Name: "Users", Kind: "table", Type: "U"}},
		definitionResult: &mssql.ObjectDefinition{
			Schema: "dbo", Name: "GetUsers", Kind: "procedure", Type: "P",
			Definition:   "CREATE PROCEDURE dbo.GetUsers AS SELECT 1",
			Dependencies: []mssql.Dependency{{Schema: "dbo", Name: "Users", Type: "U"}},
		},
	}
	svc := NewService(testConfig(500, 65536, false, nil), backend)

	res, perr := call(t, svc, "search_objects", `{"connection":"main","query":"user","kinds":["table","column"],"limit":999}`)
	if perr != nil || res.IsError {
		t.Fatalf("search_objects failed: perr=%v res=%+v", perr, res)
	}
	if backend.lastLimit != 200 || backend.lastQuery != "user" || len(backend.lastKinds) != 2 {
		t.Errorf("unexpected search args: %+v", backend)
	}
	if !strings.Contains(res.Text, `"objects"`) {
		t.Errorf("unexpected search output: %s", res.Text)
	}
	_, perr = call(t, svc, "search_objects", `{"connection":"main","query":"x","kinds":["trigger"]}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("invalid kind error = %v", perr)
	}

	res, perr = call(t, svc, "get_object_definition", `{"connection":"main","name":"GetUsers"}`)
	if perr != nil || res.IsError {
		t.Fatalf("get_object_definition failed: perr=%v res=%+v", perr, res)
	}
	if backend.lastSchema != "dbo" || backend.lastName != "GetUsers" {
		t.Errorf("definition args mismatch: %q %q", backend.lastSchema, backend.lastName)
	}
	if !strings.Contains(res.Text, `"definition"`) || !strings.Contains(res.Text, `"dependencies"`) {
		t.Errorf("unexpected definition output: %s", res.Text)
	}
}

func TestExecuteSQLReadOnlyGuardrailsAndParams(t *testing.T) {
	backend := &fakeBackend{executeResult: &mssql.QueryResult{
		Columns: []string{"id", "name"},
		Rows:    [][]any{{int64(1), "a"}, {int64(2), "b"}},
	}}
	svc := NewService(testConfig(10, 65536, false, nil), backend)

	res, perr := call(t, svc, "execute_sql", `{
		"connection":"main",
		"sql":"SELECT id, name FROM dbo.Users WHERE id > @p1 AND name <> @p2 AND active = @p3 AND note IS NULL AND x = @p4",
		"params":[1,"bob",true,null],
		"max_rows":3
	}`)
	if perr != nil || res.IsError {
		t.Fatalf("SELECT failed: perr=%v res=%+v", perr, res)
	}
	if backend.calls != 1 || backend.lastMax != 3 {
		t.Errorf("unexpected backend call: calls=%d max=%d", backend.calls, backend.lastMax)
	}
	if len(backend.lastParams) != 4 {
		t.Fatalf("params len = %d, want 4", len(backend.lastParams))
	}
	wantNames := []string{"p1", "p2", "p3", "p4"}
	wantValues := []any{int64(1), "bob", true, nil}
	for i, p := range backend.lastParams {
		named, ok := p.(sql.NamedArg)
		if !ok {
			t.Fatalf("param %d type %T, want sql.NamedArg", i, p)
		}
		if named.Name != wantNames[i] || named.Value != wantValues[i] {
			t.Errorf("param %d = %+v, want name=%s value=%v", i, named, wantNames[i], wantValues[i])
		}
	}
	data := decodeMap(t, res.Text)
	if int(data["row_count"].(float64)) != 2 || data["truncated"].(bool) || len(data["columns"].([]any)) != 2 {
		t.Errorf("unexpected query output: %s", res.Text)
	}

	// max_rows cannot exceed configured limit.
	_, perr = call(t, svc, "execute_sql", `{"connection":"main","sql":"SELECT 1","max_rows":100}`)
	if perr != nil {
		t.Fatalf("unexpected protocol error: %v", perr)
	}
	if backend.lastMax != 10 {
		t.Errorf("max_rows not capped at configured max: %d", backend.lastMax)
	}

	// Named params are validated and bound deterministically.
	_, perr = call(t, svc, "execute_sql", `{"connection":"main","sql":"SELECT @z, @a","params":{"z":2,"a":"one"}}`)
	if perr != nil {
		t.Fatalf("named params failed: %v", perr)
	}
	if len(backend.lastParams) != 2 {
		t.Fatalf("named params len = %d", len(backend.lastParams))
	}
	first := backend.lastParams[0].(sql.NamedArg)
	second := backend.lastParams[1].(sql.NamedArg)
	if first.Name != "a" || first.Value != "one" || second.Name != "z" || second.Value != int64(2) {
		t.Errorf("named params = %+v", backend.lastParams)
	}
}

func TestExecuteSQLRejectsInvalidParamsAndReadOnlyWrites(t *testing.T) {
	backend := &fakeBackend{}
	svc := NewService(testConfig(500, 65536, false, nil), backend)

	cases := []struct {
		name      string
		args      string
		wantError bool
	}{
		{"missing sql", `{"connection":"main"}`, true},
		{"empty sql", `{"connection":"main","sql":"  "}`, true},
		{"invalid param name", `{"connection":"main","sql":"SELECT @x","params":{"bad-name":1}}`, true},
		{"nested param", `{"connection":"main","sql":"SELECT @p1","params":[[1]]}`, true},
		{"bad params type", `{"connection":"main","sql":"SELECT @p1","params":"x"}`, true},
		{"max_rows zero", `{"connection":"main","sql":"SELECT 1","max_rows":0}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := call(t, svc, "execute_sql", tc.args)
			if tc.wantError && (perr == nil || perr.Code != -32602) {
				t.Errorf("error = %v, want protocol error -32602", perr)
			}
		})
	}

	for _, sql := range []string{
		`INSERT INTO dbo.t VALUES (1)`,
		`UPDATE dbo.t SET a=1`,
		`DELETE FROM dbo.t`,
		`EXEC dbo.proc`,
		`CREATE TABLE dbo.t (id int)`,
		`SELECT * INTO dbo.t2 FROM dbo.t`,
		`SELECT 1; SELECT 2`,
	} {
		args, _ := json.Marshal(map[string]any{"connection": "main", "sql": sql})
		res, perr := call(t, svc, "execute_sql", string(args))
		if perr != nil {
			t.Fatalf("unexpected protocol error for %q: %v", sql, perr)
		}
		if !res.IsError {
			t.Errorf("SQL %q was not rejected: %+v", sql, res)
		}
	}
	if backend.calls != 0 {
		t.Errorf("read-only rejected statements reached backend %d times", backend.calls)
	}
}

func TestExecuteSQLWriteModeAuthorization(t *testing.T) {
	backend := &fakeBackend{executeResult: &mssql.QueryResult{Columns: []string{}, Rows: [][]any{}}}
	svc := NewService(testConfig(500, 65536, true, []string{"main"}), backend)

	for _, sql := range []string{
		`INSERT INTO dbo.t (a) VALUES (@p1)`,
		`UPDATE dbo.t SET a = 1`,
		`DELETE FROM dbo.t`,
		`MERGE INTO dbo.t USING dbo.s ON 1=1 WHEN MATCHED THEN DELETE;`,
		`EXEC dbo.proc`,
		`EXECUTE dbo.proc`,
	} {
		args, _ := json.Marshal(map[string]any{"connection": "main", "sql": sql})
		res, perr := call(t, svc, "execute_sql", string(args))
		if perr != nil || res.IsError {
			t.Errorf("write SQL %q failed: perr=%v res=%+v", sql, perr, res)
		}
	}
	if backend.calls != 6 {
		t.Errorf("backend calls = %d, want 6", backend.calls)
	}

	// DDL stays blocked even in write mode.
	for _, sql := range []string{`CREATE TABLE dbo.x (id int)`, `DROP TABLE dbo.x`, `TRUNCATE TABLE dbo.x`, `ALTER TABLE dbo.x ADD y int`} {
		args, _ := json.Marshal(map[string]any{"connection": "main", "sql": sql})
		res, perr := call(t, svc, "execute_sql", string(args))
		if perr != nil || !res.IsError {
			t.Errorf("DDL %q not blocked: perr=%v res=%+v", sql, perr, res)
		}
	}
	// A non-authorized connection remains read-only.
	res, perr := call(t, svc, "execute_sql", `{"connection":"other","sql":"INSERT INTO dbo.t VALUES (1)"}`)
	if perr != nil || !res.IsError {
		t.Errorf("unauthorized connection write not blocked: perr=%v res=%+v", perr, res)
	}
	if backend.calls != 6 {
		t.Errorf("blocked statements reached backend: calls=%d", backend.calls)
	}
}

func TestExecuteSQLResultSizeTruncationAndErrors(t *testing.T) {
	rows := make([][]any, 8)
	for i := range rows {
		rows[i] = []any{int64(i), "a-fairly-long-value-for-truncation"}
	}
	backend := &fakeBackend{executeResult: &mssql.QueryResult{Columns: []string{"id", "value"}, Rows: rows}}
	svc := NewService(testConfig(500, 180, false, nil), backend)

	res, perr := call(t, svc, "execute_sql", `{"connection":"main","sql":"SELECT id, value FROM dbo.t"}`)
	if perr != nil || res.IsError {
		t.Fatalf("execute failed: perr=%v res=%+v", perr, res)
	}
	data := decodeMap(t, res.Text)
	returnedRows := data["rows"].([]any)
	if !data["truncated"].(bool) || len(returnedRows) == 0 || len(returnedRows) >= len(rows) {
		t.Errorf("expected byte truncation, got %s", res.Text)
	}
	if int(data["row_count"].(float64)) != len(returnedRows) {
		t.Errorf("row_count %v != returned rows %d", data["row_count"], len(returnedRows))
	}
	if len(res.Text) > 180 {
		t.Errorf("serialized result %d bytes exceeds max_result_bytes 180", len(res.Text))
	}

	tiny := NewService(testConfig(500, 10, false, nil), &fakeBackend{executeResult: &mssql.QueryResult{Columns: []string{"x"}, Rows: [][]any{{1}}}})
	res, perr = call(t, tiny, "execute_sql", `{"connection":"main","sql":"SELECT 1 AS x"}`)
	if perr != nil || !res.IsError || !strings.Contains(res.Text, "max_result_bytes") {
		t.Errorf("expected max_result_bytes error, got perr=%v res=%+v", perr, res)
	}

	// Backend row truncation is preserved.
	truncBackend := &fakeBackend{executeResult: &mssql.QueryResult{Columns: []string{"x"}, Rows: [][]any{{1}, {2}}, Truncated: true}}
	truncSvc := NewService(testConfig(1, 65536, false, nil), truncBackend)
	res, perr = call(t, truncSvc, "execute_sql", `{"connection":"main","sql":"SELECT 1"}`)
	if perr != nil || res.IsError {
		t.Fatalf("truncated result failed: perr=%v res=%+v", perr, res)
	}
	if data := decodeMap(t, res.Text); !data["truncated"].(bool) {
		t.Errorf("truncated flag not preserved: %s", res.Text)
	}

	// Backend errors become tool errors (isError=true), not protocol errors.
	errBackend := &fakeBackend{executeErr: errors.New("database failure")}
	errSvc := NewService(testConfig(500, 65536, false, nil), errBackend)
	res, perr = call(t, errSvc, "execute_sql", `{"connection":"main","sql":"SELECT 1"}`)
	if perr != nil || !res.IsError || res.Text != "database failure" {
		t.Errorf("backend error result = perr:%v res:%+v", perr, res)
	}

	// Deadline errors report a clear timeout message.
	deadlineBackend := &fakeBackend{healthDeadlineError: true}
	deadlineSvc := NewService(testConfig(500, 65536, false, nil), deadlineBackend)
	res, perr = call(t, deadlineSvc, "health_check", `{"connection":"main"}`)
	if perr != nil || !res.IsError || !strings.Contains(res.Text, "timed out") {
		t.Errorf("timeout result = perr:%v res:%+v", perr, res)
	}
}

func TestHealthCheck(t *testing.T) {
	backend := &fakeBackend{healthResult: &mssql.HealthInfo{
		OK: true, Server: "SQL01", Database: "app", Version: "Microsoft SQL Server", LatencyMS: 12,
	}}
	svc := NewService(testConfig(500, 65536, false, nil), backend)
	res, perr := call(t, svc, "health_check", `{"connection":"main"}`)
	if perr != nil || res.IsError {
		t.Fatalf("health_check failed: perr=%v res=%+v", perr, res)
	}
	data := decodeMap(t, res.Text)
	if data["ok"] != true || data["server"] != "SQL01" || data["database"] != "app" || int(data["latency_ms"].(float64)) != 12 {
		t.Errorf("unexpected health payload: %s", res.Text)
	}
	_, perr = call(t, svc, "health_check", `{}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("missing connection error = %v", perr)
	}
	_, perr = call(t, svc, "unknown_tool", `{}`)
	if perr == nil || perr.Code != -32602 {
		t.Errorf("unknown tool error = %v", perr)
	}
	if err := svc.Close(); err != nil || !backend.closeCalled {
		t.Errorf("Close() err=%v closed=%v", err, backend.closeCalled)
	}
}
