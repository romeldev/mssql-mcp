# mssql-mcp

A small, dependency-light Model Context Protocol (MCP) server written in Go that exposes read-only (and optionally guarded write) access to Microsoft SQL Server databases over **stdio**. It is generic and project-agnostic: all database targets, limits, and write permissions come from a JSON configuration file.

## Features

- MCP JSON-RPC 2.0 over newline-delimited stdio (one JSON object per line).
- Lazy, reused `*sql.DB` pool per configured connection.
- Strict JSON configuration with `${VAR}` environment interpolation and clear validation errors.
- Built-in SQL guardrails for `execute_sql` (single statement, read-only by default, optional per-connection write mode).
- Bound parameters only; values are never concatenated into SQL by the server.
- Secrets (passwords, DSNs, users) are never returned by tools or printed in errors/logs.
- Single static-style binary; no Node.js/npx or external MCP framework.

## Requirements

- Go 1.27 or newer (build time).
- Microsoft SQL Server accessible from the machine running the server.

## Build

```sh
go build -o bin/mssql-mcp ./cmd/mssql-mcp
```

With a version injected into the binary:

```sh
go build -ldflags "-X main.version=1.0.0" -o bin/mssql-mcp ./cmd/mssql-mcp
```

Or use the Makefile:

```sh
make build VERSION=1.0.0
make test
make vet
make fmt
make clean
```

## Configuration

Configuration path resolution order:

1. `--config <path>` flag
2. `MSSQL_MCP_CONFIG` environment variable
3. `${XDG_CONFIG_HOME:-$HOME/.config}/mssql-mcp/config.json`

A sample is provided in [`config.example.json`](config.example.json):

```json
{
  "connections": [
    {
      "id": "primary",
      "description": "Primary SQL Server database",
      "host": "${MSSQL_HOST}",
      "port": 1433,
      "database": "${MSSQL_DATABASE}",
      "user": "${MSSQL_USER}",
      "password": "${MSSQL_PASSWORD}",
      "encrypt": true,
      "trust_server_certificate": false,
      "connection_timeout_seconds": 15
    }
  ],
  "limits": {
    "max_rows": 500,
    "query_timeout_seconds": 15,
    "max_result_bytes": 65536
  },
  "write": {
    "enabled": false,
    "connections": []
  }
}
```

### Connection options

Each connection needs a unique `id` matching `^[a-zA-Z0-9_-]+$`. At least one connection is required.

Field-based connection:

| Field | Default | Notes |
| --- | --- | --- |
| `id` | required | Unique; `^[a-zA-Z0-9_-]+$` |
| `description` | optional | Free text |
| `host` | required | SQL Server host |
| `port` | `1433` | `1..65535` |
| `database` | required | Database name |
| `user` | optional | SQL user |
| `password` | optional | Password |
| `encrypt` | `true` | Encrypt connection |
| `trust_server_certificate` | `false` | Trust server certificate |
| `connection_timeout_seconds` | `15` | Connection timeout |

Alternatively, provide a raw SQL Server URL with `dsn`:

```json
{
  "connections": [
    {
      "id": "reporting",
      "description": "Reporting connection",
      "dsn": "${MSSQL_DSN}"
    }
  ]
}
```

`dsn` (a `sqlserver://...` URL) is **mutually exclusive** with `host`, `port`, `database`, `user`, and `password`; mixing them is a validation error. For `dsn` connections, `host` and `database` shown by `list_connections` are derived safely from the URL without credentials.

### Environment interpolation

Every string value in the config (including `dsn`, `host`, `database`, `user`, `password`, `description`, and ids/references) supports `${VAR}` placeholders resolved from the process environment. If a referenced variable is unset **or empty**, configuration loading fails with an error naming the variable and field. Variable values are never echoed in errors.

### Configuration validation

- Strict JSON decoding rejects unknown fields (catches typos) and reports the config file and field.
- Duplicate or invalid connection ids are rejected.
- `write.connections` entries must reference existing connection ids.
- Limits defaults: `max_rows` 500 (hard cap 10000), `query_timeout_seconds` 15 (hard cap 300), `max_result_bytes` 65536. Values above the hard caps are clamped down to the cap.

## CLI

```text
mssql-mcp [--config path] [--version]
```

- `--config <path>`: config file path.
- `--version`: print the build version (overridable with `go build -ldflags "-X main.version=..."`).
- `--help`: show usage.

The process serves MCP over stdin/stdout. stdout is reserved for JSON-RPC protocol messages; logs and errors go to stderr. EOF on stdin, `SIGINT`, and `SIGTERM` trigger a clean shutdown and close all connection pools.

## MCP tools

| Tool | Parameters | Description |
| --- | --- | --- |
| `list_connections` | none | Lists configured connections with `id`, `description`, `database`, `host` (never user, password, or DSN). Does not connect. |
| `list_tables` | `connection` (required), `schema?`, `filter?`, `limit?` (default 200, max 500) | Lists user tables from `sys.tables` with schema, name, and estimated row count. `filter` is a case-insensitive substring of the table name. |
| `describe_table` | `connection` (required), `table` (required), `schema?` (default `dbo`) | Returns compact JSON with columns (`name`, `type`, `nullable`, `max_length`, `precision`, `scale`, `identity`, `default`), primary key, indexes, and foreign keys (`name`, columns, referenced schema/table/columns). |
| `search_objects` | `connection` (required), `query` (required), `kinds?` (`table`, `column`, `view`, `procedure`, `function`), `limit?` (default 50, max 200) | Case-insensitive substring search over user objects and columns, excluding `is_ms_shipped=1`. |
| `get_object_definition` | `connection` (required), `name` (required), `schema?` (default `dbo`) | Returns SQL definition from `sys.sql_modules` for stored procedures, views, functions, or triggers, plus direct dependencies. |
| `execute_sql` | `connection` (required), `sql` (required), `params?`, `max_rows?` | Executes one statement with optional bound parameters. |
| `health_check` | `connection` (required) | Connects and returns `ok`, `server`, `database`, `version`, and `latency_ms`. |

### `execute_sql` parameters and result

`params` can be:

- A positional JSON array: values are bound as `@p1`, `@p2`, ... in order.
- A JSON object with valid parameter names (`^[A-Za-z_][A-Za-z0-9_]*$`): each value is bound as `@name`.

Parameter values must be scalar (string, number, boolean, or null). Values are always passed as bound parameters, never concatenated into SQL.

Success result JSON:

```json
{
  "columns": ["id", "name"],
  "rows": [[1, "Alice"], [2, "Bob"]],
  "row_count": 2,
  "truncated": false
}
```

- `max_rows`: optional; the request can lower the configured `limits.max_rows` but cannot exceed it.
- `truncated` is `true` when rows were cut by the row limit or by `max_result_bytes`.
- **`max_result_bytes` behavior:** the server serializes the result and, if it exceeds the limit, drops trailing rows until it fits, sets `truncated: true`, and adjusts `row_count` to the returned rows. If even one row cannot fit (or the empty result metadata exceeds the limit), the tool returns an error (`isError: true`) explaining the `max_result_bytes` limit.

## SQL guardrails

Guardrails are enforced inside the mssql-mcp binary, independent of the MCP client. The SQL lexer understands T-SQL string literals (`'...'` with `''` escapes), quoted identifiers (`"..."`), bracketed identifiers (`[...]` with `]]` escapes), and line/block comments (`--`, nested `/* ... */`), so semicolons and keywords inside them do not count.

- **Single statement:** only one statement is allowed. A semicolon `;` is permitted only at the end, after ignoring whitespace/comments. A second statement is rejected.
- **Read-only mode** (default; also used when `write.enabled` is `true` but the connection is not listed in `write.connections`):
  - Only statements beginning with `SELECT` or `WITH` (a CTE that terminates in a top-level `SELECT`) are allowed.
  - `SELECT ... INTO` is rejected.
  - All other statements are rejected: `INSERT`, `UPDATE`, `DELETE`, `MERGE`, `EXEC`/`EXECUTE`, `CREATE`, `ALTER`, `DROP`, `TRUNCATE`, `GRANT`, `REVOKE`, `DENY`, `BACKUP`, `RESTORE`, `DBCC`, `USE`, `SET`, `DECLARE`, `BEGIN`, `COMMIT`, `ROLLBACK`, and other non-allowlisted statements.
- **Write mode** (`write.enabled: true` **and** the connection id is listed in `write.connections`):
  - Allows `SELECT`/`WITH` and DML (`INSERT`, `UPDATE`, `DELETE`, `MERGE`) plus `EXEC`/`EXECUTE`.
  - DDL and administrative statements (`CREATE`, `ALTER`, `DROP`, `TRUNCATE`, `GRANT`, `REVOKE`, `DENY`, `BACKUP`, `RESTORE`, `DBCC`, `USE`, `SET`, `DECLARE`, `BEGIN`, `COMMIT`, `ROLLBACK`, etc.) are **always blocked**, even in write mode.
  - `SELECT ... INTO` is also blocked.
- Query timeouts use `limits.query_timeout_seconds` via context deadlines.
- Enable write mode narrowly and only for connections that truly need it. Note that allowed `EXEC` calls execute whatever the procedure does; grant the database user minimal permissions.

## Protocol details

- Transport: line-delimited JSON-RPC 2.0 over stdio (one JSON object per line).
- Supported methods: `initialize`, `notifications/initialized`, `ping`, `tools/list`, `tools/call`.
- Protocol versions: echoes the client's `protocolVersion` if it is one of `2024-11-05`, `2025-03-26`, `2025-06-18`, or `2025-11-25`; otherwise responds with `2025-06-18`.
- `capabilities`: `{"tools":{}}`; `serverInfo`: `{"name":"mssql-mcp","version":"<build version>"}`.
- Successful tool calls return `{"content":[{"type":"text","text":"<json>"}],"isError":false}`; tool execution failures return `isError: true` with a safe message.
- Protocol errors use standard JSON-RPC error objects: invalid JSON `-32700`, invalid request `-32600`, unknown method `-32601`, unknown tool/invalid tool parameters `-32602`. The server survives malformed input lines.

## Security and secrets

- Keep config files containing literal credentials out of version control. Prefer `${VAR}` placeholders supplied by the process environment or a secret manager.
- `list_connections` never returns user, password, or DSN.
- Tool errors, validation errors, and logs redact configured passwords, users, and DSNs. Missing environment variables are reported by variable **name**, never value.
- Configuration files should be readable only by the user running the server (for example `chmod 600`).
- Use least-privilege SQL accounts (read-only by default) and leave `write.enabled` `false` unless needed.

## Client registration examples

Build the binary first and use absolute paths. Provide environment variables in the MCP client configuration or inherit them from the launching environment.

### OpenCode (`opencode.json`, `mcp.servers`)

```json
{
  "mcp": {
    "servers": {
      "mssql-mcp": {
        "type": "local",
        "command": [
          "/absolute/path/to/bin/mssql-mcp",
          "--config",
          "/absolute/path/to/config.json"
        ],
        "enabled": true,
        "environment": {
          "MSSQL_HOST": "sql.example.com",
          "MSSQL_DATABASE": "AppDb",
          "MSSQL_USER": "mcp_reader",
          "MSSQL_PASSWORD": "use-a-secret-manager-or-env"
        }
      }
    }
  }
}
```

### Hermes (`~/.hermes/config.yaml`, `mcp_servers` with env)

```yaml
mcp_servers:
  mssql-mcp:
    command: /absolute/path/to/bin/mssql-mcp
    args:
      - --config
      - /absolute/path/to/config.json
    env:
      MSSQL_HOST: sql.example.com
      MSSQL_DATABASE: AppDb
      MSSQL_USER: mcp_reader
      MSSQL_PASSWORD: use-a-secret-manager-or-env
```

### Claude Code (`.mcp.json`)

```json
{
  "mcpServers": {
    "mssql-mcp": {
      "command": "/absolute/path/to/bin/mssql-mcp",
      "args": [
        "--config",
        "/absolute/path/to/config.json"
      ],
      "env": {
        "MSSQL_HOST": "sql.example.com",
        "MSSQL_DATABASE": "AppDb",
        "MSSQL_USER": "mcp_reader",
        "MSSQL_PASSWORD": "use-a-secret-manager-or-env"
      }
    }
  }
}
```

### Codex (`~/.codex/config.toml`)

```toml
[mcp_servers.mssql-mcp]
command = "/absolute/path/to/bin/mssql-mcp"
args = ["--config", "/absolute/path/to/config.json"]

[mcp_servers.mssql-mcp.env]
MSSQL_HOST = "sql.example.com"
MSSQL_DATABASE = "AppDb"
MSSQL_USER = "mcp_reader"
MSSQL_PASSWORD = "use-a-secret-manager-or-env"
```

## Testing

```sh
gofmt -l .
go build ./...
go vet ./...
go test ./...
```

Unit tests cover configuration validation/interpolation, SQL guardrails, MCP protocol handling, and tool behavior with a fake backend. No database is required for `go test ./...`.

An optional live integration test runs only when `MSSQL_MCP_TEST_CONFIG` points to a valid config file:

```sh
MSSQL_MCP_TEST_CONFIG=/absolute/path/to/config.json go test ./internal/mssql -run TestIntegrationHealthCheck -v
```

Without that variable the integration test is skipped.
