package mssql

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/romeldev/mssql-mcp/internal/config"
)

func TestBuildDSNFromFields(t *testing.T) {
	conn := config.Connection{
		ID:                       "main",
		Host:                     "db.example.com",
		Port:                     1433,
		Database:                 "app db",
		User:                     "reader",
		Password:                 "p@ss word",
		Encrypt:                  true,
		TrustServerCertificate:   true,
		ConnectionTimeoutSeconds: 15,
	}
	dsn, err := BuildDSN(conn)
	if err != nil {
		t.Fatalf("BuildDSN() error = %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn error = %v", err)
	}
	if u.Scheme != "sqlserver" || u.Host != "db.example.com:1433" {
		t.Errorf("unexpected dsn target: scheme=%q host=%q", u.Scheme, u.Host)
	}
	q := u.Query()
	if q.Get("database") != "app db" || q.Get("encrypt") != "true" || q.Get("TrustServerCertificate") != "true" || q.Get("connection timeout") != "15" {
		t.Errorf("unexpected dsn query: %v", q)
	}
	if user := u.User.Username(); user != "reader" {
		t.Errorf("user = %q", user)
	}
	if pass, _ := u.User.Password(); pass != "p@ss word" {
		t.Errorf("password not encoded/decoded correctly")
	}
}

func TestBuildDSNReturnsRawDSN(t *testing.T) {
	raw := "sqlserver://u:p@host:1433?database=db&encrypt=true"
	dsn, err := BuildDSN(config.Connection{ID: "x", DSN: raw})
	if err != nil {
		t.Fatalf("BuildDSN() error = %v", err)
	}
	if dsn != raw {
		t.Errorf("raw dsn changed: %q", dsn)
	}
}

func TestRedaction(t *testing.T) {
	cfg := &config.Config{Connections: []config.Connection{
		{ID: "main", Host: "h", Database: "d", User: "alice", Password: "p@ss word"},
		{ID: "dsn", DSN: "sqlserver://bob:dsn-secret@h:1433?database=d"},
	}}
	store := NewStore(cfg)
	err := store.wrapError("health check", "main", &testError{msg: "login failed for alice password p@ss word dsn sqlserver://bob:dsn-secret@h:1433?database=d"})
	text := err.Error()
	for _, secret := range []string{"alice", "p@ss word", "p%40ss", "dsn-secret", "sqlserver://bob"} {
		if strings.Contains(text, secret) {
			t.Errorf("redacted error still contains %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "health check") || !strings.Contains(text, "main") {
		t.Errorf("error lost useful context: %s", text)
	}
}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

func TestIntegrationHealthCheck(t *testing.T) {
	path := os.Getenv("MSSQL_MCP_TEST_CONFIG")
	if path == "" {
		t.Skip("MSSQL_MCP_TEST_CONFIG is not set")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load(%q) error = %v", path, err)
	}
	store := NewStore(cfg)
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	connID := cfg.Connections[0].ID
	health, err := store.HealthCheck(ctx, connID)
	if err != nil {
		t.Fatalf("HealthCheck() error = %v", err)
	}
	if !health.OK || health.Server == "" || health.Database == "" {
		t.Fatalf("unexpected health: %+v", health)
	}
	result, err := store.ExecuteSQL(ctx, connID, "SELECT 1 AS value", nil, 10)
	if err != nil {
		t.Fatalf("ExecuteSQL() error = %v", err)
	}
	if len(result.Rows) != 1 || result.RowCount != 1 {
		t.Fatalf("unexpected SELECT 1 result: %+v", result)
	}
}
