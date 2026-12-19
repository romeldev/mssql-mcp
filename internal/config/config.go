// Package config loads and validates the mssql-mcp JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

const (
	DefaultPort                     = 1433
	DefaultConnectionTimeoutSeconds = 15
	DefaultMaxRows                  = 500
	HardMaxRows                     = 10000
	DefaultQueryTimeoutSeconds      = 15
	HardMaxQueryTimeoutSeconds      = 300
	DefaultMaxResultBytes           = 65536
)

var (
	connectionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	envPattern          = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// Config is the validated runtime configuration.
type Config struct {
	Connections []Connection `json:"connections"`
	Limits      Limits       `json:"limits"`
	Write       WriteConfig  `json:"write"`
}

// Connection describes one SQL Server target. DSN, when set, is mutually
// exclusive with Host/Port/Database/User/Password.
type Connection struct {
	ID                       string `json:"id"`
	Description              string `json:"description,omitempty"`
	Host                     string `json:"host,omitempty"`
	Port                     int    `json:"port,omitempty"`
	Database                 string `json:"database,omitempty"`
	User                     string `json:"user,omitempty"`
	Password                 string `json:"password,omitempty"`
	Encrypt                  bool   `json:"encrypt"`
	TrustServerCertificate   bool   `json:"trust_server_certificate"`
	ConnectionTimeoutSeconds int    `json:"connection_timeout_seconds"`
	DSN                      string `json:"dsn,omitempty"`
}

// SafeConnection is the non-sensitive connection view returned by tools.
type SafeConnection struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Database    string `json:"database"`
	Host        string `json:"host"`
}

// Safe returns a connection view that never exposes credentials or DSN.
func (c Connection) Safe() SafeConnection {
	return SafeConnection{
		ID:          c.ID,
		Description: c.Description,
		Database:    c.Database,
		Host:        c.Host,
	}
}

// Limits holds global query limits.
type Limits struct {
	MaxRows             int `json:"max_rows"`
	QueryTimeoutSeconds int `json:"query_timeout_seconds"`
	MaxResultBytes      int `json:"max_result_bytes"`
}

// WriteConfig controls which connections may run DML/EXEC statements.
type WriteConfig struct {
	Enabled     bool     `json:"enabled"`
	Connections []string `json:"connections"`
}

// WritesAllowed reports whether write statements are authorized for connID.
func (c *Config) WritesAllowed(connID string) bool {
	if c == nil || !c.Write.Enabled {
		return false
	}
	for _, id := range c.Write.Connections {
		if id == connID {
			return true
		}
	}
	return false
}

// ResolvePath applies the config path precedence:
// --config flag > MSSQL_MCP_CONFIG > $XDG_CONFIG_HOME/mssql-mcp/config.json >
// $HOME/.config/mssql-mcp/config.json.
func ResolvePath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if p := os.Getenv("MSSQL_MCP_CONFIG"); p != "" {
		return p, nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "mssql-mcp", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("cannot resolve config path: set --config, MSSQL_MCP_CONFIG, XDG_CONFIG_HOME, or HOME")
	}
	return filepath.Join(home, ".config", "mssql-mcp", "config.json"), nil
}

// Load reads, interpolates, and validates a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %s: %w", path, err)
	}
	return Parse(data, path, os.LookupEnv)
}

type rawConfig struct {
	Connections []rawConnection `json:"connections"`
	Limits      *rawLimits      `json:"limits"`
	Write       *rawWrite       `json:"write"`
}

type rawConnection struct {
	ID                       *string `json:"id"`
	Description              *string `json:"description"`
	Host                     *string `json:"host"`
	Port                     *int    `json:"port"`
	Database                 *string `json:"database"`
	User                     *string `json:"user"`
	Password                 *string `json:"password"`
	Encrypt                  *bool   `json:"encrypt"`
	TrustServerCertificate   *bool   `json:"trust_server_certificate"`
	ConnectionTimeoutSeconds *int    `json:"connection_timeout_seconds"`
	DSN                      *string `json:"dsn"`
}

type rawLimits struct {
	MaxRows             *int `json:"max_rows"`
	QueryTimeoutSeconds *int `json:"query_timeout_seconds"`
	MaxResultBytes      *int `json:"max_result_bytes"`
}

type rawWrite struct {
	Enabled     *bool    `json:"enabled"`
	Connections []string `json:"connections"`
}

// Parse decodes, interpolates, and validates configuration bytes. lookup is
// used for ${VAR} interpolation; it must not return secret values in errors.
func Parse(data []byte, filename string, lookup func(string) (string, bool)) (*Config, error) {
	if filename == "" {
		filename = "config.json"
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}

	var raw rawConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("config file %s: %w", filename, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("config file %s: unexpected trailing JSON data", filename)
		}
		return nil, fmt.Errorf("config file %s: invalid trailing data: %w", filename, err)
	}

	if err := interpolateValue(reflect.ValueOf(&raw).Elem(), "", lookup); err != nil {
		return nil, fmt.Errorf("config file %s: %w", filename, err)
	}

	cfg := &Config{
		Limits: Limits{
			MaxRows:             DefaultMaxRows,
			QueryTimeoutSeconds: DefaultQueryTimeoutSeconds,
			MaxResultBytes:      DefaultMaxResultBytes,
		},
		Write: WriteConfig{
			Enabled:     false,
			Connections: []string{},
		},
	}

	if len(raw.Connections) == 0 {
		return nil, configError(filename, "connections", "at least one connection is required")
	}

	seen := make(map[string]int, len(raw.Connections))
	for i, rc := range raw.Connections {
		path := fmt.Sprintf("connections[%d]", i)
		conn, err := buildConnection(rc, filename, path)
		if err != nil {
			return nil, err
		}
		if prev, ok := seen[conn.ID]; ok {
			return nil, configError(filename, path+".id", fmt.Sprintf("duplicate connection id %q (already used by connections[%d])", conn.ID, prev))
		}
		seen[conn.ID] = i
		cfg.Connections = append(cfg.Connections, conn)
	}

	if raw.Limits != nil {
		if raw.Limits.MaxRows != nil {
			if *raw.Limits.MaxRows <= 0 {
				return nil, configError(filename, "limits.max_rows", "must be greater than 0")
			}
			cfg.Limits.MaxRows = min(*raw.Limits.MaxRows, HardMaxRows)
		}
		if raw.Limits.QueryTimeoutSeconds != nil {
			if *raw.Limits.QueryTimeoutSeconds <= 0 {
				return nil, configError(filename, "limits.query_timeout_seconds", "must be greater than 0")
			}
			cfg.Limits.QueryTimeoutSeconds = min(*raw.Limits.QueryTimeoutSeconds, HardMaxQueryTimeoutSeconds)
		}
		if raw.Limits.MaxResultBytes != nil {
			if *raw.Limits.MaxResultBytes <= 0 {
				return nil, configError(filename, "limits.max_result_bytes", "must be greater than 0")
			}
			cfg.Limits.MaxResultBytes = *raw.Limits.MaxResultBytes
		}
	}

	if raw.Write != nil {
		if raw.Write.Enabled != nil {
			cfg.Write.Enabled = *raw.Write.Enabled
		}
		if raw.Write.Connections != nil {
			cfg.Write.Connections = append([]string{}, raw.Write.Connections...)
		}
	}
	for i, id := range cfg.Write.Connections {
		if id == "" || !connectionIDPattern.MatchString(id) {
			return nil, configError(filename, fmt.Sprintf("write.connections[%d]", i), "must be a valid connection id")
		}
		if _, ok := seen[id]; !ok {
			return nil, configError(filename, fmt.Sprintf("write.connections[%d]", i), fmt.Sprintf("references unknown connection id %q", id))
		}
	}

	return cfg, nil
}

func buildConnection(rc rawConnection, filename, path string) (Connection, error) {
	if rc.ID == nil || *rc.ID == "" {
		return Connection{}, configError(filename, path+".id", "is required")
	}
	id := *rc.ID
	if !connectionIDPattern.MatchString(id) {
		return Connection{}, configError(filename, path+".id", "must match ^[a-zA-Z0-9_-]+$")
	}

	conn := Connection{
		ID:                       id,
		Description:              derefString(rc.Description),
		Port:                     DefaultPort,
		Encrypt:                  true,
		TrustServerCertificate:   false,
		ConnectionTimeoutSeconds: DefaultConnectionTimeoutSeconds,
	}

	hasParts := rc.Host != nil || rc.Port != nil || rc.Database != nil || rc.User != nil || rc.Password != nil
	if rc.DSN != nil {
		if hasParts {
			return Connection{}, configError(filename, path, "dsn cannot be combined with host, port, database, user, or password")
		}
		dsn := *rc.DSN
		if strings.TrimSpace(dsn) == "" {
			return Connection{}, configError(filename, path+".dsn", "must not be empty")
		}
		u, err := url.Parse(dsn)
		if err != nil || !strings.EqualFold(u.Scheme, "sqlserver") || u.Host == "" {
			return Connection{}, configError(filename, path+".dsn", "must be a valid sqlserver:// URL")
		}
		conn.DSN = dsn
		conn.Host = u.Hostname()
		conn.Database = u.Query().Get("database")
		if p := u.Port(); p != "" {
			if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 && parsed <= 65535 {
				conn.Port = parsed
			}
		}
	} else {
		if rc.Host == nil || strings.TrimSpace(*rc.Host) == "" {
			return Connection{}, configError(filename, path+".host", "is required when dsn is not set")
		}
		if rc.Database == nil || strings.TrimSpace(*rc.Database) == "" {
			return Connection{}, configError(filename, path+".database", "is required when dsn is not set")
		}
		conn.Host = *rc.Host
		conn.Database = *rc.Database
		conn.User = derefString(rc.User)
		conn.Password = derefString(rc.Password)
		if rc.Port != nil {
			if *rc.Port <= 0 || *rc.Port > 65535 {
				return Connection{}, configError(filename, path+".port", "must be between 1 and 65535")
			}
			conn.Port = *rc.Port
		}
	}

	if rc.Encrypt != nil {
		conn.Encrypt = *rc.Encrypt
	}
	if rc.TrustServerCertificate != nil {
		conn.TrustServerCertificate = *rc.TrustServerCertificate
	}
	if rc.ConnectionTimeoutSeconds != nil {
		if *rc.ConnectionTimeoutSeconds <= 0 {
			return Connection{}, configError(filename, path+".connection_timeout_seconds", "must be greater than 0")
		}
		conn.ConnectionTimeoutSeconds = *rc.ConnectionTimeoutSeconds
	}

	return conn, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func configError(filename, field, message string) error {
	if field == "" {
		return fmt.Errorf("config file %s: %s", filename, message)
	}
	return fmt.Errorf("config file %s: field %s: %s", filename, field, message)
}

func interpolateValue(v reflect.Value, path string, lookup func(string) (string, bool)) error {
	if !v.IsValid() {
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return interpolateValue(v.Elem(), path, lookup)
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}
		if s, ok := v.Interface().(string); ok {
			replaced, err := interpolateString(s, path, lookup)
			if err != nil {
				return err
			}
			if v.CanSet() {
				v.Set(reflect.ValueOf(replaced))
			}
			return nil
		}
		return interpolateValue(v.Elem(), path, lookup)
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			name := field.Name
			if tag := field.Tag.Get("json"); tag != "" {
				if tag == "-" {
					continue
				}
				if before, _, _ := strings.Cut(tag, ","); before != "" {
					name = before
				}
			}
			child := name
			if path != "" {
				child = path + "." + name
			}
			if err := interpolateValue(v.Field(i), child, lookup); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			child := fmt.Sprintf("%s[%d]", path, i)
			if err := interpolateValue(v.Index(i), child, lookup); err != nil {
				return err
			}
		}
		return nil
	case reflect.String:
		if !v.CanSet() {
			return nil
		}
		replaced, err := interpolateString(v.String(), path, lookup)
		if err != nil {
			return err
		}
		v.SetString(replaced)
		return nil
	default:
		return nil
	}
}

func interpolateString(s, path string, lookup func(string) (string, bool)) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var firstErr error
	replaced := envPattern.ReplaceAllStringFunc(s, func(match string) string {
		if firstErr != nil {
			return match
		}
		sub := envPattern.FindStringSubmatch(match)
		if len(sub) != 2 {
			return match
		}
		name := sub[1]
		val, ok := lookup(name)
		if !ok || val == "" {
			field := path
			if field == "" {
				field = "value"
			}
			firstErr = fmt.Errorf("field %s: environment variable %s is not set or empty", field, name)
			return match
		}
		return val
	})
	if firstErr != nil {
		return "", firstErr
	}
	return replaced, nil
}
