package teamapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Shared tables (shared-tables-v1, inventory §6 misc): the admin
// list/delete over the agent-written shared SQLite database. The
// Bun host keeps it at `<sharedRoot>/Data/agent-data.db`
// (src/backend/agent-data/agent-tables.ts: the AgentTables store,
// file `Data/agent-data.db` under the shared root — `~/OpenBot/
// Shared` on the desktop host) with an `openbot_metadata` ownership
// table. Agents create tables there through the agent SQL tool
// (execute/query with schema-change claiming); this surface is only
// the admin read/delete the settings UI drives (route-shared-tables
// .ts: requireAdmin, capability-gated, delete errors answer 409).
//
// Producer reality in THIS host: there is no agent SQL tool /
// AgentTables writer in the Go host yet (nothing creates tables in
// agent-data.db), so on a fresh Go host the database is empty and
// always will be until that producer lands. What is real here is
// the exact Bun file seam: OpenAgentDataTables provisions and reads
// the same file with the same metadata table, list answers the same
// `{name, ownerAgentId, rowCount}` rows (hidden tables excluded,
// owners from metadata, counts null when unreadable), and delete
// drops by case-insensitive name with the Bun not-found message. A
// Bun-written agent-data.db (shared root carried over) lists and
// deletes correctly today; a Go-written one appears the day the SQL
// tool producer lands, with no change needed here. The capability
// is announced with the routes (route + producer + test), like
// workflow-folders-v1: the list button answers truthfully ([] on a
// fresh host) instead of failing.
//
// Coordinator line: construct the store once at startup with the
// daemon's shared root — the Go host has no sharedRoot concept yet,
// so the daemon passes its equivalent (the Bun layout is
// `<openbotRoot>/Shared`, i.e. `~/OpenBot/Shared` on desktop; on
// this host the natural root is under the daemon's OpenBot root) —
// and call router.WithSharedTables(SharedTablesDeps{Tables: store}).
// Closing it on shutdown is the daemon's (Close).

// SharedTablesCapability is the shared-tables-v1 capability name.
const SharedTablesCapability = "shared-tables-v1"

// Shared table routes (shared-tables-v1.ts).
const (
	SharedTablesListRoute   = "/v1/admin/shared-tables/list"
	SharedTablesDeleteRoute = "/v1/admin/shared-tables/delete"
)

// sharedTableNameLimit is INPUT_LIMITS.sharedTableName: the delete
// input's name bound (isDeleteSharedTableInput), in UTF-16 units.
const sharedTableNameLimit = 64

// sharedTablesMetadataTable is AGENT_DATABASE_METADATA_TABLE.
const sharedTablesMetadataTable = "openbot_metadata"

// SharedTable is one list row (ipc-shared-tables.ts SharedTable; the
// wire codec's table fields). OwnerAgentID and RowCount are null
// when unknown/unreadable, as in Bun.
type SharedTable struct {
	Name         string  `json:"name"`
	OwnerAgentID *string `json:"ownerAgentId"`
	RowCount     *int64  `json:"rowCount"`
}

// SharedTableStore is the producer seam the routes need.
type SharedTableStore interface {
	ListSharedTables(ctx context.Context) ([]SharedTable, error)
	DeleteSharedTable(ctx context.Context, name string) error
}

// SharedTablesDeps is the attach surface for WithSharedTables.
type SharedTablesDeps struct {
	Tables SharedTableStore
}

// WithSharedTables attaches the two admin routes and announces
// shared-tables-v1. With no store it is a no-op (no routes, nothing
// announced). Call it once at startup. It returns the capability
// names it announced, for the daemon to log.
func (r *Router) WithSharedTables(deps SharedTablesDeps) []string {
	if deps.Tables == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == SharedTablesCapability {
			if def.Announced {
				return []string{SharedTablesCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: SharedTablesListRoute, Capability: SharedTablesCapability, Admin: true, Handler: listSharedTables(deps)},
		Route{Method: "POST", Pattern: SharedTablesDeleteRoute, Capability: SharedTablesCapability, Admin: true, Handler: deleteSharedTable(deps)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name: SharedTablesCapability,
		Routes: []RouteRef{
			{Method: "POST", Path: SharedTablesListRoute},
			{Method: "POST", Path: SharedTablesDeleteRoute},
		},
		Announced: true,
	})
	return []string{SharedTablesCapability}
}

func sharedTablesDepsErr(deps SharedTablesDeps) error {
	if deps.Tables == nil {
		return errUnsupported("shared tables are not served by this host")
	}
	return nil
}

// listSharedTables serves POST /v1/admin/shared-tables/list {} ->
// the bare table array (route-shared-tables.ts answers the array
// directly, not wrapped).
func listSharedTables(deps SharedTablesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := sharedTablesDepsErr(deps); err != nil {
			return Result{}, err
		}
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		tables, err := deps.Tables.ListSharedTables(ctx)
		if err != nil {
			return Result{}, err
		}
		if tables == nil {
			tables = []SharedTable{}
		}
		return Result{Status: http.StatusOK, Body: tables}, nil
	}
}

// deleteSharedTable serves POST /v1/admin/shared-tables/delete
// `{name}` -> {}. The name must satisfy isDeleteSharedTableInput
// (non-empty, at most 64 UTF-16 units); producer failures answer
// 409 with the producer's message, exactly like the Bun route's
// catch (including its not-found error).
func deleteSharedTable(deps SharedTablesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := sharedTablesDepsErr(deps); err != nil {
			return Result{}, err
		}
		raw, err := decodeAdminBody(req.Body, []string{"name"}, nil)
		if err != nil {
			return Result{}, err
		}
		var name string
		if err := json.Unmarshal(raw["name"], &name); err != nil || name == "" || utf16Len(name) > sharedTableNameLimit {
			return Result{}, errInvalid("Invalid table deletion request.")
		}
		if err := deps.Tables.DeleteSharedTable(ctx, name); err != nil {
			return Result{}, &Error{Code: "conflict", Message: err.Error(), Status: http.StatusConflict}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// AgentDataTables is the agent-data.db producer: the Bun
// AgentTables read/delete surface over the real file. One mutex
// serializes list+delete (the Bun schemaLock serializes writes;
// reads there are unlocked, but the single SQLite connection
// serializes either way — holding the mutex for both keeps the
// list's names/owners/counts reads one consistent snapshot).
type AgentDataTables struct {
	db   *store.DB
	mu   sync.Mutex
	path string
}

// OpenAgentDataTables opens (provisioning when needed, like the Bun
// #provision: Data dir 0700, metadata table, file 0600 best-effort)
// the agent-data.db under <sharedRoot>/Data/agent-data.db. The
// SQLite driver is the store package's (modernc.org/sqlite,
// registered by its blank import); the connection is single-conn
// with the host's busy timeout and foreign keys on, mirroring
// store.Open. Close releases it.
func OpenAgentDataTables(sharedRoot string) (*AgentDataTables, error) {
	dir := filepath.Join(sharedRoot, "Data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("shared tables: create data dir: %w", err)
	}
	path := filepath.Join(dir, "agent-data.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("shared tables: open %s: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("shared tables: ping %s: %w", path, err)
	}
	if _, err := sqlDB.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", store.BusyTimeoutMs)); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("shared tables: busy_timeout: %w", err)
	}
	if _, err := sqlDB.Exec("PRAGMA foreign_keys = ON"); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("shared tables: foreign_keys: %w", err)
	}
	db := &store.DB{SQL: sqlDB, Path: path}
	if _, err := db.Exec(context.Background(),
		`CREATE TABLE IF NOT EXISTS `+sharedTablesMetadataTable+` (table_name TEXT PRIMARY KEY, owner_agent_id TEXT NOT NULL, created_at TEXT NOT NULL)`); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("shared tables: provision metadata: %w", err)
	}
	// Bun chmods 0600 and ignores failure (the supervisor may own
	// the file); same here.
	_ = os.Chmod(path, 0o600)
	return &AgentDataTables{db: db, path: path}, nil
}

// Close releases the underlying connection.
func (t *AgentDataTables) Close() error {
	return t.db.Close()
}

// Path is the database file (the Bun Data/agent-data.db).
func (t *AgentDataTables) Path() string {
	return t.path
}

// sharedTableNames lists visible tables (Bun HIDDEN_TABLES: no
// sqlite~_% internals, no metadata table), ordered by name.
func (t *AgentDataTables) sharedTableNames(ctx context.Context) ([]string, error) {
	rows, err := t.db.Query(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite~_%' ESCAPE '~' AND name <> '`+sharedTablesMetadataTable+`' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if name, ok := row["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// sharedTableOwners reads table_name -> owner_agent_id. Like Bun
// #owners, any failure (or a missing metadata row) yields no owner;
// only non-empty string owners count.
func (t *AgentDataTables) sharedTableOwners(ctx context.Context) map[string]string {
	owners := map[string]string{}
	rows, err := t.db.Query(ctx,
		`SELECT table_name, owner_agent_id FROM `+sharedTablesMetadataTable)
	if err != nil {
		return owners
	}
	for _, row := range rows {
		name, nameOK := row["table_name"].(string)
		owner, ownerOK := row["owner_agent_id"].(string)
		if nameOK && ownerOK && owner != "" {
			owners[name] = owner
		}
	}
	return owners
}

// sharedTableCounts reads per-table COUNT(*) in one UNION ALL (Bun
// #rowCounts). The identifiers come from sqlite_master (never from
// the request) and are double-quote escaped; the name labels ride
// as parameters. Any failure yields an empty map (all counts null),
// like Bun.
func (t *AgentDataTables) sharedTableCounts(ctx context.Context, names []string) map[string]int64 {
	counts := map[string]int64{}
	if len(names) == 0 {
		return counts
	}
	parts := make([]string, 0, len(names))
	args := make([]any, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf(`SELECT ? AS name, COUNT(*) AS row_count FROM "%s"`, sharedQuoteIdent(name)))
		args = append(args, name)
	}
	rows, err := t.db.Query(ctx, strings.Join(parts, " UNION ALL "), args...)
	if err != nil {
		return counts
	}
	for _, row := range rows {
		name, nameOK := row["name"].(string)
		count, countOK := row["row_count"].(int64)
		if nameOK && countOK {
			counts[name] = count
		}
	}
	return counts
}

// ListSharedTables mirrors AgentTables.listShared: every visible
// table with its metadata owner (or null) and row count (or null).
func (t *AgentDataTables) ListSharedTables(ctx context.Context) ([]SharedTable, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	names, err := t.sharedTableNames(ctx)
	if err != nil {
		return nil, err
	}
	owners := t.sharedTableOwners(ctx)
	counts := t.sharedTableCounts(ctx, names)
	tables := make([]SharedTable, 0, len(names))
	for _, name := range names {
		table := SharedTable{Name: name}
		if owner, ok := owners[name]; ok {
			table.OwnerAgentID = &owner
		}
		if count, ok := counts[name]; ok {
			table.RowCount = &count
		}
		tables = append(tables, table)
	}
	return tables, nil
}

// DeleteSharedTable mirrors removeAsUser: find the table
// case-insensitively (trimmed, like Bun #find), drop it, then forget
// metadata rows for tables that no longer exist. A missing table is
// the Bun error (the route answers it as 409).
func (t *AgentDataTables) DeleteSharedTable(ctx context.Context, name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	names, err := t.sharedTableNames(ctx)
	if err != nil {
		return err
	}
	wanted := strings.ToLower(strings.TrimSpace(name))
	stored := ""
	for _, candidate := range names {
		if strings.ToLower(candidate) == wanted {
			stored = candidate
			break
		}
	}
	if stored == "" {
		return fmt.Errorf("There is no table called %s.", name)
	}
	if _, err := t.db.Exec(ctx, fmt.Sprintf(`DROP TABLE "%s"`, sharedQuoteIdent(stored))); err != nil {
		return err
	}
	if _, err := t.db.Exec(ctx,
		`DELETE FROM `+sharedTablesMetadataTable+` WHERE table_name NOT IN (SELECT name FROM sqlite_master WHERE type = 'table')`); err != nil {
		return err
	}
	return nil
}

func sharedQuoteIdent(name string) string {
	return strings.ReplaceAll(name, `"`, `""`)
}
