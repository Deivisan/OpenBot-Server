package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// BusyTimeoutMs is the SQLite busy timeout, mirroring the Rust host's 5 s
// (the CLI used to get it via `-cmd ".timeout 5000"`). The Bun
// agent-database-host default is 2 s; the Rust value is the proven one on
// the device. The timeout is connection-local: it never changes the file.
const BusyTimeoutMs = 5000

// ErrNewerSchema is returned when the database was written by a newer
// OpenBot (user_version > SchemaVersion). It mirrors the Bun
// "newer-schema" HostFailure: refuse to read or change anything.
var ErrNewerSchema = errors.New("store: database schema is newer than this host supports")

// DB is a SQLite connection to the host's openbot.db.
type DB struct {
	SQL      *sql.DB
	Path     string
	ReadOnly bool
}

// Open opens (creating when needed) the database for userData, resolving the
// path with DBPath. The connection enables foreign-key constraints like the
// Bun host's DatabaseSync (enableForeignKeyConstraints: true) and a 5 s busy
// timeout. It never changes the file's journal mode or page size.
func Open(userData string) (*DB, error) { return open(userData, false) }

// OpenReadOnly opens an existing database read-only; it errors when the file
// does not exist yet (mirrors the Rust db_connection readonly rule).
func OpenReadOnly(userData string) (*DB, error) { return open(userData, true) }

func open(userData string, readOnly bool) (*DB, error) {
	path := DBPath(userData)
	if readOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("store: database %s: %w", path, err)
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("store: create database dir: %w", err)
	}
	name := path
	if readOnly {
		u := &url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
		name = u.String()
	}
	sqlDB, err := sql.Open("sqlite", name)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	// A single connection: serialized access like the Rust host's
	// Mutex<Connection>, and the connection-local pragmas below stick.
	sqlDB.SetMaxOpenConns(1)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}
	if _, err := sqlDB.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", BusyTimeoutMs)); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: busy_timeout: %w", err)
	}
	if _, err := sqlDB.Exec("PRAGMA foreign_keys = ON"); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: foreign_keys: %w", err)
	}
	return &DB{SQL: sqlDB, Path: path, ReadOnly: readOnly}, nil
}

// Close closes the connection.
func (d *DB) Close() error { return d.SQL.Close() }

// UserVersion returns PRAGMA user_version.
func (d *DB) UserVersion(ctx context.Context) (int, error) {
	var v int
	if err := d.SQL.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("store: user_version: %w", err)
	}
	return v, nil
}

// CheckSchemaVersion mirrors the Bun agent-database-host checkSchemaVersion:
// refuse when user_version > SchemaVersion; on a writable DB, stamp
// user_version = SchemaVersion when it is lower.
func (d *DB) CheckSchemaVersion(ctx context.Context) error {
	v, err := d.UserVersion(ctx)
	if err != nil {
		return err
	}
	if v > SchemaVersion {
		return fmt.Errorf("%w: database schema %d, this host reads %d", ErrNewerSchema, v, SchemaVersion)
	}
	if !d.ReadOnly && v < SchemaVersion {
		if _, err := d.SQL.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			return fmt.Errorf("store: stamp user_version: %w", err)
		}
	}
	return nil
}

// TableExists reports whether a table exists in the database.
func (d *DB) TableExists(ctx context.Context, name string) (bool, error) {
	var one int
	err := d.SQL.QueryRowContext(ctx,
		"SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: table exists %s: %w", name, err)
	}
	return true, nil
}

// Query runs a read query and returns rows as column-name maps. Values map
// to nil/int64/float64/string; BLOB values come back as base64 strings
// (JSON-safe), mirroring the Rust rusqlite_value_to_json shape used by the
// RPC layer.
func (d *DB) Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	rows, err := d.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("store: columns: %w", err)
	}
	types, _ := rows.ColumnTypes()
	out := make([]map[string]any, 0)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("store: scan: %w", err)
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				// Distinguish TEXT (some drivers return it as []byte) from
				// BLOB via the declared column type.
				typename := ""
				if i < len(types) {
					typename = strings.ToUpper(types[i].DatabaseTypeName())
				}
				if strings.Contains(typename, "BLOB") {
					row[c] = base64.StdEncoding.EncodeToString(b)
				} else {
					row[c] = string(b)
				}
			} else {
				row[c] = v
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: rows: %w", err)
	}
	return out, nil
}

// Exec runs a write statement.
func (d *DB) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := d.SQL.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: exec: %w", err)
	}
	return res, nil
}
