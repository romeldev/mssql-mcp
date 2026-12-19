// Package mssql owns SQL Server connection pools and catalog queries.
package mssql

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "github.com/microsoft/go-mssqldb"

	"github.com/romeldev/mssql-mcp/internal/config"
)

// TableInfo is one entry from list_tables.
type TableInfo struct {
	Schema        string `json:"schema"`
	Name          string `json:"name"`
	EstimatedRows int64  `json:"estimated_rows"`
}

// ColumnInfo describes a table column.
type ColumnInfo struct {
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	Nullable  bool    `json:"nullable"`
	MaxLength int64   `json:"max_length"`
	Precision int64   `json:"precision"`
	Scale     int64   `json:"scale"`
	Identity  bool    `json:"identity"`
	Default   *string `json:"default"`
}

// KeyInfo describes a primary key or index.
type IndexInfo struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns"`
}

// ForeignKeyInfo describes a foreign key body.
type ForeignKeyInfo struct {
	Name              string   `json:"name"`
	Columns           []string `json:"columns"`
	ReferencedSchema  string   `json:"referenced_schema"`
	ReferencedTable   string   `json:"referenced_table"`
	ReferencedColumns []string `json:"referenced_columns"`
}

// TableDescription is returned by describe_table.
type TableDescription struct {
	Schema      string           `json:"schema"`
	Table       string           `json:"table"`
	Columns     []ColumnInfo     `json:"columns"`
	PrimaryKey  *IndexInfo       `json:"primary_key"`
	Indexes     []IndexInfo      `json:"indexes"`
	ForeignKeys []ForeignKeyInfo `json:"foreign_keys"`
}

// ObjectMatch is one search result from search_objects.
type ObjectMatch struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Type   string `json:"type,omitempty"`
	Parent string `json:"parent,omitempty"`
}

// Dependency is a direct SQL dependency of a module.
type Dependency struct {
	Schema string `json:"schema,omitempty"`
	Name   string `json:"name"`
	Type   string `json:"type,omitempty"`
}

// ObjectDefinition is returned by get_object_definition.
type ObjectDefinition struct {
	Schema       string       `json:"schema"`
	Name         string       `json:"name"`
	Kind         string       `json:"kind"`
	Type         string       `json:"type"`
	Definition   string       `json:"definition"`
	Dependencies []Dependency `json:"dependencies"`
}

// QueryResult is the structured output of execute_sql.
type QueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
}

// HealthInfo is returned by health_check.
type HealthInfo struct {
	OK        bool   `json:"ok"`
	Server    string `json:"server"`
	Database  string `json:"database"`
	Version   string `json:"version"`
	LatencyMS int64  `json:"latency_ms"`
}

// Store lazily opens one reusable *sql.DB per configured connection.
type Store struct {
	cfg     *config.Config
	mu      sync.Mutex
	pools   map[string]*sql.DB
	opener  func(dsn string) (*sql.DB, error)
	secrets []string
}

// NewStore creates a lazy connection store for cfg.
func NewStore(cfg *config.Config) *Store {
	return &Store{
		cfg:     cfg,
		pools:   make(map[string]*sql.DB),
		opener:  func(dsn string) (*sql.DB, error) { return sql.Open("sqlserver", dsn) },
		secrets: collectSecrets(cfg),
	}
}

func collectSecrets(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	set := make(map[string]struct{})
	add := func(s string) {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	for _, c := range cfg.Connections {
		add(c.Password)
		add(c.User)
		add(c.DSN)
		if c.Password != "" {
			add(url.QueryEscape(c.Password))
			add(url.PathEscape(c.Password))
		}
		if c.DSN != "" {
			if u, err := url.Parse(c.DSN); err == nil && u.User != nil {
				add(u.User.Username())
				if p, ok := u.User.Password(); ok {
					add(p)
					add(url.QueryEscape(p))
					add(url.PathEscape(p))
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func (s *Store) redact(message string) string {
	for _, secret := range s.secrets {
		message = strings.ReplaceAll(message, secret, "[redacted]")
	}
	return message
}

func (s *Store) wrapError(action, connID string, err error) error {
	if err == nil {
		return nil
	}
	msg := s.redact(err.Error())
	if connID == "" {
		return fmt.Errorf("%s: %s", action, msg)
	}
	return fmt.Errorf("%s for connection %q: %s", action, connID, msg)
}

func (s *Store) connection(connID string) (config.Connection, error) {
	if s.cfg == nil {
		return config.Connection{}, fmt.Errorf("unknown connection %q", connID)
	}
	for _, c := range s.cfg.Connections {
		if c.ID == connID {
			return c, nil
		}
	}
	return config.Connection{}, fmt.Errorf("unknown connection %q", connID)
}

func (s *Store) getDB(connID string) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if db, ok := s.pools[connID]; ok {
		return db, nil
	}
	conn, err := s.connection(connID)
	if err != nil {
		return nil, err
	}
	dsn, err := BuildDSN(conn)
	if err != nil {
		return nil, s.wrapError("build connection", connID, err)
	}
	db, err := s.opener(dsn)
	if err != nil {
		return nil, s.wrapError("open connection", connID, err)
	}
	s.pools[connID] = db
	return db, nil
}

// BuildDSN constructs a sqlserver:// DSN for a field-based connection, or
// returns its configured DSN unchanged. The returned value is secret.
func BuildDSN(conn config.Connection) (string, error) {
	if conn.DSN != "" {
		return conn.DSN, nil
	}
	if conn.Host == "" || conn.Database == "" {
		return "", errors.New("connection requires host and database")
	}
	u := &url.URL{Scheme: "sqlserver"}
	if conn.User != "" || conn.Password != "" {
		u.User = url.UserPassword(conn.User, conn.Password)
	}
	host := conn.Host
	if conn.Port > 0 {
		host = net.JoinHostPort(conn.Host, strconv.Itoa(conn.Port))
	}
	u.Host = host
	q := u.Query()
	q.Set("database", conn.Database)
	q.Set("encrypt", strconv.FormatBool(conn.Encrypt))
	q.Set("TrustServerCertificate", strconv.FormatBool(conn.TrustServerCertificate))
	q.Set("connection timeout", strconv.Itoa(conn.ConnectionTimeoutSeconds))
	q.Set("app name", "mssql-mcp")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Close closes all opened pools.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for id, db := range s.pools {
		if err := db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close connection %q: %s", id, s.redact(err.Error())))
		}
	}
	s.pools = make(map[string]*sql.DB)
	return errors.Join(errs...)
}

// ListTables lists user tables with a cheap estimated row count.
func (s *Store) ListTables(ctx context.Context, connID, schema, filter string, limit int) ([]TableInfo, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}
	const query = `
SELECT TOP (@limit) s.name AS schema_name, t.name AS table_name,
       COALESCE(SUM(CASE WHEN p.index_id IN (0, 1) THEN p.rows ELSE 0 END), 0) AS estimated_rows
FROM sys.tables AS t
JOIN sys.schemas AS s ON s.schema_id = t.schema_id
LEFT JOIN sys.partitions AS p ON p.object_id = t.object_id
WHERE t.is_ms_shipped = 0
  AND (@schema = '' OR s.name = @schema)
  AND (@filter = '' OR CHARINDEX(LOWER(@filter), LOWER(t.name)) > 0)
GROUP BY s.name, t.name
ORDER BY s.name, t.name`
	rows, err := db.QueryContext(ctx, query,
		sql.Named("limit", limit),
		sql.Named("schema", schema),
		sql.Named("filter", filter),
	)
	if err != nil {
		return nil, s.wrapError("list tables", connID, err)
	}
	defer rows.Close()
	out := make([]TableInfo, 0)
	for rows.Next() {
		var item TableInfo
		if err := rows.Scan(&item.Schema, &item.Name, &item.EstimatedRows); err != nil {
			return nil, s.wrapError("list tables", connID, err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapError("list tables", connID, err)
	}
	return out, nil
}

// DescribeTable returns columns, primary key, indexes, and foreign keys.
func (s *Store) DescribeTable(ctx context.Context, connID, schema, table string) (*TableDescription, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}

	const objectQuery = `
SELECT o.object_id
FROM sys.objects AS o
JOIN sys.schemas AS s ON s.schema_id = o.schema_id
WHERE s.name = @schema AND o.name = @table AND o.type = 'U' AND o.is_ms_shipped = 0`
	var objectID int64
	if err := db.QueryRowContext(ctx, objectQuery, sql.Named("schema", schema), sql.Named("table", table)).Scan(&objectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("table %s.%s was not found for connection %q", schema, table, connID)
		}
		return nil, s.wrapError("describe table", connID, err)
	}

	desc := &TableDescription{
		Schema:      schema,
		Table:       table,
		Columns:     make([]ColumnInfo, 0),
		Indexes:     make([]IndexInfo, 0),
		ForeignKeys: make([]ForeignKeyInfo, 0),
	}

	const columnsQuery = `
SELECT c.name, tp.name AS type_name, c.is_nullable, c.max_length, c.precision, c.scale, c.is_identity,
       dc.definition AS default_definition
FROM sys.columns AS c
JOIN sys.types AS tp ON tp.user_type_id = c.user_type_id
LEFT JOIN sys.default_constraints AS dc
  ON dc.parent_object_id = c.object_id AND dc.parent_column_id = c.column_id
WHERE c.object_id = @object_id
ORDER BY c.column_id`
	colRows, err := db.QueryContext(ctx, columnsQuery, sql.Named("object_id", objectID))
	if err != nil {
		return nil, s.wrapError("describe table", connID, err)
	}
	for colRows.Next() {
		var col ColumnInfo
		var def sql.NullString
		if err := colRows.Scan(&col.Name, &col.Type, &col.Nullable, &col.MaxLength, &col.Precision, &col.Scale, &col.Identity, &def); err != nil {
			colRows.Close()
			return nil, s.wrapError("describe table", connID, err)
		}
		if def.Valid {
			v := def.String
			col.Default = &v
		}
		desc.Columns = append(desc.Columns, col)
	}
	if err := colRows.Err(); err != nil {
		colRows.Close()
		return nil, s.wrapError("describe table", connID, err)
	}
	colRows.Close()

	const pkQuery = `
SELECT i.name, c.name
FROM sys.indexes AS i
JOIN sys.index_columns AS ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns AS c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.object_id = @object_id AND i.is_primary_key = 1 AND ic.key_ordinal > 0
ORDER BY ic.key_ordinal`
	pkRows, err := db.QueryContext(ctx, pkQuery, sql.Named("object_id", objectID))
	if err != nil {
		return nil, s.wrapError("describe table", connID, err)
	}
	var pk *IndexInfo
	for pkRows.Next() {
		var name, column string
		if err := pkRows.Scan(&name, &column); err != nil {
			pkRows.Close()
			return nil, s.wrapError("describe table", connID, err)
		}
		if pk == nil {
			pk = &IndexInfo{Name: name, Unique: true, Columns: make([]string, 0)}
		}
		pk.Columns = append(pk.Columns, column)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return nil, s.wrapError("describe table", connID, err)
	}
	pkRows.Close()
	desc.PrimaryKey = pk

	const indexesQuery = `
SELECT i.name, i.is_unique, c.name
FROM sys.indexes AS i
JOIN sys.index_columns AS ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns AS c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.object_id = @object_id AND i.index_id > 0 AND i.name IS NOT NULL
  AND ic.key_ordinal > 0 AND ic.is_included_column = 0
ORDER BY i.name, ic.key_ordinal`
	idxRows, err := db.QueryContext(ctx, indexesQuery, sql.Named("object_id", objectID))
	if err != nil {
		return nil, s.wrapError("describe table", connID, err)
	}
	indexPos := make(map[string]int)
	for idxRows.Next() {
		var name, column string
		var unique bool
		if err := idxRows.Scan(&name, &unique, &column); err != nil {
			idxRows.Close()
			return nil, s.wrapError("describe table", connID, err)
		}
		pos, ok := indexPos[name]
		if !ok {
			pos = len(desc.Indexes)
			indexPos[name] = pos
			desc.Indexes = append(desc.Indexes, IndexInfo{Name: name, Unique: unique, Columns: make([]string, 0)})
		}
		desc.Indexes[pos].Columns = append(desc.Indexes[pos].Columns, column)
	}
	if err := idxRows.Err(); err != nil {
		idxRows.Close()
		return nil, s.wrapError("describe table", connID, err)
	}
	idxRows.Close()

	const fkQuery = `
SELECT fk.name, pc.name AS local_column, rs.name AS ref_schema, rt.name AS ref_table, rc.name AS ref_column
FROM sys.foreign_keys AS fk
JOIN sys.foreign_key_columns AS fkc ON fkc.constraint_object_id = fk.object_id
JOIN sys.columns AS pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
JOIN sys.tables AS rt ON rt.object_id = fkc.referenced_object_id
JOIN sys.schemas AS rs ON rs.schema_id = rt.schema_id
JOIN sys.columns AS rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
WHERE fk.parent_object_id = @object_id
ORDER BY fk.name, fkc.constraint_column_id`
	fkRows, err := db.QueryContext(ctx, fkQuery, sql.Named("object_id", objectID))
	if err != nil {
		return nil, s.wrapError("describe table", connID, err)
	}
	fkPos := make(map[string]int)
	for fkRows.Next() {
		var name, localCol, refSchema, refTable, refCol string
		if err := fkRows.Scan(&name, &localCol, &refSchema, &refTable, &refCol); err != nil {
			fkRows.Close()
			return nil, s.wrapError("describe table", connID, err)
		}
		pos, ok := fkPos[name]
		if !ok {
			pos = len(desc.ForeignKeys)
			fkPos[name] = pos
			desc.ForeignKeys = append(desc.ForeignKeys, ForeignKeyInfo{
				Name:              name,
				Columns:           make([]string, 0),
				ReferencedSchema:  refSchema,
				ReferencedTable:   refTable,
				ReferencedColumns: make([]string, 0),
			})
		}
		desc.ForeignKeys[pos].Columns = append(desc.ForeignKeys[pos].Columns, localCol)
		desc.ForeignKeys[pos].ReferencedColumns = append(desc.ForeignKeys[pos].ReferencedColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return nil, s.wrapError("describe table", connID, err)
	}
	fkRows.Close()

	return desc, nil
}

// SearchObjects searches object and column names by case-insensitive substring.
func (s *Store) SearchObjects(ctx context.Context, connID, query string, kinds []string, limit int) ([]ObjectMatch, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}
	kindSet := map[string]bool{}
	if len(kinds) == 0 {
		for _, k := range []string{"table", "column", "view", "procedure", "function"} {
			kindSet[k] = true
		}
	} else {
		for _, k := range kinds {
			switch k {
			case "table", "column", "view", "procedure", "function":
				kindSet[k] = true
			default:
				return nil, fmt.Errorf("unknown object kind %q", k)
			}
		}
	}
	boolInt := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}

	const sqlQuery = `
SELECT TOP (@limit) m.schema_name, m.object_name, m.kind, m.type_code, m.parent_name
FROM (
	SELECT
		CONVERT(nvarchar(128), s.name) COLLATE DATABASE_DEFAULT AS schema_name,
		CONVERT(nvarchar(128), o.name) COLLATE DATABASE_DEFAULT AS object_name,
		CONVERT(nvarchar(20),
			CASE o.type
				WHEN 'U' THEN N'table'
				WHEN 'V' THEN N'view'
				WHEN 'P' THEN N'procedure'
				ELSE N'function'
			END
		) COLLATE DATABASE_DEFAULT AS kind,
		CONVERT(nvarchar(128), o.type) COLLATE DATABASE_DEFAULT AS type_code,
		CAST(NULL AS nvarchar(128)) COLLATE DATABASE_DEFAULT AS parent_name
	FROM sys.objects AS o
	JOIN sys.schemas AS s ON s.schema_id = o.schema_id
	WHERE o.is_ms_shipped = 0
	  AND (
		(@k_table = 1 AND o.type = 'U') OR
		(@k_view = 1 AND o.type = 'V') OR
		(@k_procedure = 1 AND o.type IN ('P', 'PC')) OR
		(@k_function = 1 AND o.type IN ('FN', 'IF', 'TF', 'FS', 'FT'))
	  )
	  AND CHARINDEX(
		LOWER(CONVERT(nvarchar(4000), @query)) COLLATE DATABASE_DEFAULT,
		LOWER(CONVERT(nvarchar(128), o.name)) COLLATE DATABASE_DEFAULT
	  ) > 0
	UNION ALL
	SELECT
		CONVERT(nvarchar(128), s.name) COLLATE DATABASE_DEFAULT AS schema_name,
		CONVERT(nvarchar(128), c.name) COLLATE DATABASE_DEFAULT AS object_name,
		CONVERT(nvarchar(20), N'column') COLLATE DATABASE_DEFAULT AS kind,
		CONVERT(nvarchar(128), tp.name) COLLATE DATABASE_DEFAULT AS type_code,
		CONVERT(nvarchar(128), o.name) COLLATE DATABASE_DEFAULT AS parent_name
	FROM sys.columns AS c
	JOIN sys.objects AS o ON o.object_id = c.object_id
	JOIN sys.schemas AS s ON s.schema_id = o.schema_id
	JOIN sys.types AS tp ON tp.user_type_id = c.user_type_id
	WHERE @k_column = 1
	  AND o.is_ms_shipped = 0
	  AND o.type IN ('U', 'V')
	  AND CHARINDEX(
		LOWER(CONVERT(nvarchar(4000), @query)) COLLATE DATABASE_DEFAULT,
		LOWER(CONVERT(nvarchar(128), c.name)) COLLATE DATABASE_DEFAULT
	  ) > 0
) AS m
ORDER BY m.kind, m.schema_name, m.object_name, m.parent_name`
	rows, err := db.QueryContext(ctx, sqlQuery,
		sql.Named("limit", limit),
		sql.Named("k_table", boolInt(kindSet["table"])),
		sql.Named("k_view", boolInt(kindSet["view"])),
		sql.Named("k_procedure", boolInt(kindSet["procedure"])),
		sql.Named("k_function", boolInt(kindSet["function"])),
		sql.Named("k_column", boolInt(kindSet["column"])),
		sql.Named("query", query),
	)
	if err != nil {
		return nil, s.wrapError("search objects", connID, err)
	}
	defer rows.Close()
	out := make([]ObjectMatch, 0)
	for rows.Next() {
		var item ObjectMatch
		var parent sql.NullString
		var typeCode sql.NullString
		if err := rows.Scan(&item.Schema, &item.Name, &item.Kind, &typeCode, &parent); err != nil {
			return nil, s.wrapError("search objects", connID, err)
		}
		if typeCode.Valid {
			item.Type = typeCode.String
		}
		if parent.Valid {
			item.Parent = parent.String
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapError("search objects", connID, err)
	}
	return out, nil
}

// GetObjectDefinition returns the module definition and direct dependencies.
func (s *Store) GetObjectDefinition(ctx context.Context, connID, schema, name string) (*ObjectDefinition, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}
	const objectQuery = `
SELECT o.object_id, o.type, m.definition
FROM sys.objects AS o
JOIN sys.schemas AS s ON s.schema_id = o.schema_id
JOIN sys.sql_modules AS m ON m.object_id = o.object_id
WHERE s.name = @schema AND o.name = @name AND o.is_ms_shipped = 0
  AND o.type IN ('P', 'PC', 'V', 'FN', 'IF', 'TF', 'FS', 'FT', 'TR')`
	var objectID int64
	var typeCode, definition string
	if err := db.QueryRowContext(ctx, objectQuery,
		sql.Named("schema", schema),
		sql.Named("name", name),
	).Scan(&objectID, &typeCode, &definition); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("object %s.%s was not found or has no SQL definition for connection %q", schema, name, connID)
		}
		return nil, s.wrapError("get object definition", connID, err)
	}

	kind := "object"
	trimmedType := strings.TrimSpace(typeCode)
	switch trimmedType {
	case "P", "PC":
		kind = "procedure"
	case "V":
		kind = "view"
	case "FN", "IF", "TF", "FS", "FT":
		kind = "function"
	case "TR":
		kind = "trigger"
	}

	const depsQuery = `
SELECT DISTINCT
	COALESCE(rs.name, d.referenced_schema_name),
	COALESCE(ro.name, d.referenced_entity_name),
	COALESCE(ro.type, '')
FROM sys.sql_expression_dependencies AS d
LEFT JOIN sys.objects AS ro ON ro.object_id = d.referenced_id
LEFT JOIN sys.schemas AS rs ON rs.schema_id = ro.schema_id
WHERE d.referencing_id = @object_id
  AND d.referenced_entity_name IS NOT NULL
ORDER BY 1, 2`
	depRows, err := db.QueryContext(ctx, depsQuery, sql.Named("object_id", objectID))
	if err != nil {
		return nil, s.wrapError("get object definition", connID, err)
	}
	defer depRows.Close()
	deps := make([]Dependency, 0)
	for depRows.Next() {
		var schemaName, objName, depType sql.NullString
		if err := depRows.Scan(&schemaName, &objName, &depType); err != nil {
			return nil, s.wrapError("get object definition", connID, err)
		}
		dep := Dependency{Name: objName.String, Type: depType.String}
		if schemaName.Valid {
			dep.Schema = schemaName.String
		}
		deps = append(deps, dep)
	}
	if err := depRows.Err(); err != nil {
		return nil, s.wrapError("get object definition", connID, err)
	}

	return &ObjectDefinition{
		Schema:       schema,
		Name:         name,
		Kind:         kind,
		Type:         trimmedType,
		Definition:   definition,
		Dependencies: deps,
	}, nil
}

// ExecuteSQL runs one already-validated SQL statement with bound parameters.
func (s *Store) ExecuteSQL(ctx context.Context, connID, query string, params []any, maxRows int) (*QueryResult, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}
	args := make([]any, len(params))
	copy(args, params)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, s.wrapError("execute SQL", connID, err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, s.wrapError("execute SQL", connID, err)
	}
	if columns == nil {
		columns = []string{}
	}
	result := &QueryResult{
		Columns: columns,
		Rows:    make([][]any, 0),
	}
	for rows.Next() {
		if len(result.Rows) >= maxRows {
			result.Truncated = true
			break
		}
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, s.wrapError("execute SQL", connID, err)
		}
		row := make([]any, len(columns))
		for i, value := range values {
			row[i] = normalizeValue(value)
		}
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapError("execute SQL", connID, err)
	}
	result.RowCount = len(result.Rows)
	return result, nil
}

func normalizeValue(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(v) {
			return string(v)
		}
		return base64.StdEncoding.EncodeToString(v)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	default:
		return v
	}
}

// HealthCheck connects and returns server metadata and latency.
func (s *Store) HealthCheck(ctx context.Context, connID string) (*HealthInfo, error) {
	db, err := s.getDB(connID)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	const query = `SELECT @@SERVERNAME AS server, DB_NAME() AS [database], @@VERSION AS version`
	var server, database, version sql.NullString
	if err := db.QueryRowContext(ctx, query).Scan(&server, &database, &version); err != nil {
		return nil, s.wrapError("health check", connID, err)
	}
	latency := time.Since(start).Milliseconds()
	return &HealthInfo{
		OK:        true,
		Server:    server.String,
		Database:  database.String,
		Version:   version.String,
		LatencyMS: latency,
	}, nil
}
