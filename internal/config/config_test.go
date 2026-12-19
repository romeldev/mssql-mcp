package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envLookup(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
}

func TestParseDefaults(t *testing.T) {
	data := []byte(`{
		"connections": [
			{"id": "main", "host": "db.example.com", "database": "app"}
		]
	}`)
	cfg, err := Parse(data, "test.json", envLookup(nil))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if len(cfg.Connections) != 1 {
		t.Fatalf("connections len = %d, want 1", len(cfg.Connections))
	}
	c := cfg.Connections[0]
	if c.Port != 1433 || !c.Encrypt || c.TrustServerCertificate || c.ConnectionTimeoutSeconds != 15 {
		t.Fatalf("unexpected connection defaults: %+v", c)
	}
	if cfg.Limits.MaxRows != 500 || cfg.Limits.QueryTimeoutSeconds != 15 || cfg.Limits.MaxResultBytes != 65536 {
		t.Fatalf("unexpected limit defaults: %+v", cfg.Limits)
	}
	if cfg.Write.Enabled || len(cfg.Write.Connections) != 0 {
		t.Fatalf("unexpected write defaults: %+v", cfg.Write)
	}
}

func TestParseInterpolation(t *testing.T) {
	data := []byte(`{
		"connections": [
			{
				"id": "${CONN_ID}",
				"description": "DB ${DB_NAME}",
				"host": "${HOST}",
				"port": 1433,
				"database": "${DB_NAME}",
				"user": "${USER_NAME}",
				"password": "${PASSWORD}",
				"encrypt": false,
				"trust_server_certificate": true,
				"connection_timeout_seconds": 30
			}
		],
		"write": {"enabled": true, "connections": ["${CONN_ID}"]}
	}`)
	cfg, err := Parse(data, "test.json", envLookup(map[string]string{
		"CONN_ID":   "prod",
		"DB_NAME":   "appdb",
		"HOST":      "db.internal",
		"USER_NAME": "reader",
		"PASSWORD":  "s3cret",
	}))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	c := cfg.Connections[0]
	if c.ID != "prod" || c.Description != "DB appdb" || c.Host != "db.internal" || c.Database != "appdb" || c.User != "reader" || c.Password != "s3cret" {
		t.Fatalf("interpolation failed: %+v", c)
	}
	if c.Encrypt || !c.TrustServerCertificate || c.ConnectionTimeoutSeconds != 30 {
		t.Fatalf("explicit options not applied: %+v", c)
	}
	if !cfg.Write.Enabled || len(cfg.Write.Connections) != 1 || cfg.Write.Connections[0] != "prod" {
		t.Fatalf("write interpolation failed: %+v", cfg.Write)
	}
}

func TestParseInterpolationDSN(t *testing.T) {
	data := []byte(`{
		"connections": [
			{"id": "dsnconn", "dsn": "${SQL_DSN}"}
		]
	}`)
	cfg, err := Parse(data, "test.json", envLookup(map[string]string{
		"SQL_DSN": "sqlserver://reader:topsecret@db.example.com:1444?database=appdb&encrypt=true",
	}))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	c := cfg.Connections[0]
	if c.DSN != "sqlserver://reader:topsecret@db.example.com:1444?database=appdb&encrypt=true" {
		t.Fatalf("dsn not interpolated: %q", c.DSN)
	}
	if c.Host != "db.example.com" || c.Database != "appdb" || c.Port != 1444 {
		t.Fatalf("dsn metadata not derived safely: %+v", c.Safe())
	}
	safe := c.Safe()
	if strings.Contains(safe.Host+safe.Database+safe.ID, "topsecret") {
		t.Fatalf("safe view leaked secret: %+v", safe)
	}
}

func TestParseMissingOrEmptyEnv(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		varWant string
	}{
		{name: "missing", env: map[string]string{}, varWant: "MSSQL_PASSWORD"},
		{name: "empty", env: map[string]string{"MSSQL_PASSWORD": ""}, varWant: "MSSQL_PASSWORD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(`{
				"connections": [
					{"id": "main", "host": "db", "database": "app", "password": "${MSSQL_PASSWORD}"}
				]
			}`)
			_, err := Parse(data, "test.json", envLookup(tc.env))
			if err == nil {
				t.Fatal("Parse() succeeded, want error")
			}
			if !strings.Contains(err.Error(), tc.varWant) {
				t.Fatalf("error %q does not name variable %s", err, tc.varWant)
			}
			if !strings.Contains(err.Error(), "test.json") {
				t.Fatalf("error %q does not include filename", err)
			}
		})
	}
}

func TestParseDSNMutuallyExclusive(t *testing.T) {
	data := []byte(`{
		"connections": [
			{
				"id": "main",
				"dsn": "sqlserver://user:dsnpass123@host:1433?database=app",
				"host": "host"
			}
		]
	}`)
	_, err := Parse(data, "test.json", envLookup(nil))
	if err == nil {
		t.Fatal("Parse() succeeded, want mutually exclusive error")
	}
	if !strings.Contains(err.Error(), "dsn") || !strings.Contains(err.Error(), "connections[0]") {
		t.Fatalf("unclear error: %v", err)
	}
	if strings.Contains(err.Error(), "dsnpass123") {
		t.Fatalf("error leaked dsn secret: %v", err)
	}
}

func TestParseInvalidDSN(t *testing.T) {
	data := []byte(`{"connections":[{"id":"main","dsn":"mysql://user:secretpw@host/db"}]}`)
	_, err := Parse(data, "test.json", envLookup(nil))
	if err == nil {
		t.Fatal("Parse() succeeded, want error")
	}
	if strings.Contains(err.Error(), "secretpw") {
		t.Fatalf("error leaked dsn secret: %v", err)
	}
}

func TestParseDuplicateAndInvalidIDs(t *testing.T) {
	dup := []byte(`{"connections":[
		{"id":"main","host":"a","database":"d"},
		{"id":"main","host":"b","database":"d"}
	]}`)
	_, err := Parse(dup, "test.json", envLookup(nil))
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate id error = %v", err)
	}

	bad := []byte(`{"connections":[{"id":"bad id!","host":"a","database":"d"}]}`)
	_, err = Parse(bad, "test.json", envLookup(nil))
	if err == nil || !strings.Contains(err.Error(), "connections[0].id") {
		t.Fatalf("invalid id error = %v", err)
	}
}

func TestParseUnknownField(t *testing.T) {
	data := []byte(`{
		"connections": [
			{"id": "main", "host": "db", "database": "app", "pasword": "oops"}
		]
	}`)
	_, err := Parse(data, "/tmp/my-config.json", envLookup(nil))
	if err == nil {
		t.Fatal("Parse() succeeded, want unknown field error")
	}
	if !strings.Contains(err.Error(), "pasword") || !strings.Contains(err.Error(), "/tmp/my-config.json") {
		t.Fatalf("error should include file and field: %v", err)
	}
}

func TestParseLimitsAndWriteValidation(t *testing.T) {
	data := []byte(`{
		"connections": [{"id":"main","host":"db","database":"app"}],
		"limits": {"max_rows": 99999, "query_timeout_seconds": 999, "max_result_bytes": 1024},
		"write": {"enabled": true, "connections": ["main"]}
	}`)
	cfg, err := Parse(data, "test.json", envLookup(nil))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.Limits.MaxRows != HardMaxRows || cfg.Limits.QueryTimeoutSeconds != HardMaxQueryTimeoutSeconds || cfg.Limits.MaxResultBytes != 1024 {
		t.Fatalf("limits not clamped: %+v", cfg.Limits)
	}
	if !cfg.WritesAllowed("main") || cfg.WritesAllowed("other") {
		t.Fatal("WritesAllowed mismatch")
	}

	badWrite := []byte(`{
		"connections": [{"id":"main","host":"db","database":"app"}],
		"write": {"enabled": true, "connections": ["missing"]}
	}`)
	_, err = Parse(badWrite, "test.json", envLookup(nil))
	if err == nil || !strings.Contains(err.Error(), "write.connections[0]") {
		t.Fatalf("unknown write connection error = %v", err)
	}

	noConnections := []byte(`{"connections": []}`)
	_, err = Parse(noConnections, "test.json", envLookup(nil))
	if err == nil || !strings.Contains(err.Error(), "at least one connection") {
		t.Fatalf("empty connections error = %v", err)
	}
}

func TestParseRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"missing host", `{"connections":[{"id":"main","database":"app"}]}`, "connections[0].host"},
		{"missing database", `{"connections":[{"id":"main","host":"db"}]}`, "connections[0].database"},
		{"bad port", `{"connections":[{"id":"main","host":"db","database":"app","port":70000}]}`, "connections[0].port"},
		{"bad timeout", `{"connections":[{"id":"main","host":"db","database":"app","connection_timeout_seconds":0}]}`, "connection_timeout_seconds"},
		{"bad max rows", `{"connections":[{"id":"main","host":"db","database":"app"}],"limits":{"max_rows":0}}`, "limits.max_rows"},
		{"trailing data", `{"connections":[{"id":"main","host":"db","database":"app"}]} {}`, "trailing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.json), "test.json", envLookup(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestResolvePathPrecedence(t *testing.T) {
	t.Setenv("MSSQL_MCP_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/tmp/test-home")

	got, err := ResolvePath("")
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}
	if got != filepath.Join("/tmp/test-home", ".config", "mssql-mcp", "config.json") {
		t.Fatalf("default path = %q", got)
	}

	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdg")
	got, err = ResolvePath("")
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}
	if got != filepath.Join("/tmp/xdg", "mssql-mcp", "config.json") {
		t.Fatalf("xdg path = %q", got)
	}

	t.Setenv("MSSQL_MCP_CONFIG", "/tmp/env-config.json")
	got, err = ResolvePath("")
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}
	if got != "/tmp/env-config.json" {
		t.Fatalf("env path = %q", got)
	}

	got, err = ResolvePath("/tmp/flag-config.json")
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}
	if got != "/tmp/flag-config.json" {
		t.Fatalf("flag path = %q", got)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{"connections":[{"id":"main","host":"db","database":"app"}]}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.Connections) != 1 || cfg.Connections[0].ID != "main" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}
