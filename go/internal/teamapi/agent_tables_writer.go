package teamapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// AgentTables SQL writer (Bun src/backend/agent-data/agent-tables.ts +
// src/backend/agent/data-tools.ts): the producer the sync lane noted
// missing — until now nothing in the Go host created tables in
// agent-data.db, so the shared-tables admin list (sync_tables_shared.go)
// always answered []. This file is that writer, as methods on the same
// *AgentDataTables the admin surface uses: one instance, one SQLite
// connection (store.DB single-conn), one mutex. The admin list/delete
// and the agent writer therefore see each other's writes with no second
// connection and no cross-instance locking gap, exactly like Bun's one
// AgentTables over <sharedRoot>/Data/agent-data.db.
//
// Statement policy mirrors Bun exactly, in its two layers:
//   - agent-database-rules.ts: checkAgentSql / schemaChange /
//     checkAgentParameters, ported below check-for-check including the
//     scanner state machine (trailing statements, trigger bodies,
//     unterminated literals, ? placeholder counting). Limits are in
//     UTF-16 code units (JS .length), counted with utf16Len.
//   - agent-database-host.ts: the SQLite authorizer (metadata table
//     write-locked outside provisioning, drop/alter/trigger on another
//     agent's table denied, ATTACH/DETACH/PRAGMA/functions denied),
//     installed here per statement on the pooled single connection via
//     the modernc driver authorizer. Internal provisioning writes
//     (metadata claim/forget, delete_table's drop) run authorizer-free
//     under AgentDataTables.mu, like Bun's provision:true requests.
//
// Result caps mirror AGENT_DATABASE_LIMITS (agent-database-protocol.ts):
// 500 rows, 256000 UTF-16 units of JSON, cells truncated at 2000 UTF-16
// units + "…", blobs as {blobBytes:n}, big integers beyond the safe
// range as strings. Each statement runs under a 5s context deadline
// (Bun's statementDeadlineMs supervisor stop, with its two messages).
// Per-operation pragmas mirror the Bun host's openDatabase: refuse a
// newer user_version, stamp 1 on writes, trusted_schema OFF,
// max_page_count 65536 (the 256MB ceiling). The connection's
// busy_timeout stays store.BusyTimeoutMs (5000, set by
// OpenAgentDataTables) where the Bun host uses 2000 — the sync lane's
// seam owns that knob; the 5s statement deadline above is the cap the
// agent sees either way.
//
// Ownership (Bun #changeSchema/#claimNewTables/#tablesNotOwnedBy):
// every agent reads and writes rows in every table; only the creating
// agent may drop/alter a table or put a trigger on it (unowned tables
// are unprotected, as in Bun — protected = tables whose metadata owner
// is a different, non-empty agent id). CREATE claims the new table(s)
// for the executing agent in openbot_metadata; drops forget theirs.
// The 64-table cap (INPUT_LIMITS.sharedTables) gates CREATE (including
// CREATE INDEX/VIEW, first-word "create" like Bun).
//
// Coordinator wiring (no new teamapi capability is announced here —
// this is the agent-facing tool surface, not an HTTP route):
// construct ONE store at startup and share it between the admin
// routes and the MCP bridge tools, e.g. in the daemon:
//
//	tables, err := teamapi.OpenAgentDataTables(sharedRoot)
//	router.WithSharedTables(teamapi.SharedTablesDeps{Tables: tables})
//	tools := append(svc.Messaging.MessagingMCPTools(),
//	    tables.AgentTablesMCPTools(resolveAgentID)...)
//	d.mcpBridge = mcp.New("openbot", cfg.Version, tools, d.logf)
//	// shutdown next to the bridge close: _ = tables.Close()
//
// resolveAgentID must return the calling agent's id: the MCP bridge
// (internal/mcp Tool.Call) carries no agent identity today and the
// daemon builds one shared bridge, so the coordinator must thread the
// per-turn agent id into the call context (or build per-agent tools)
// before registering execute_data/delete_table — the adapter refuses
// those two honestly when the resolver yields "" rather than claiming
// ownership for nobody. sharedRoot is the daemon's equivalent of the
// Bun layout (<openbotRoot>/Shared); the sync lane left that choice
// to the coordinator.

// AgentDatabaseMode is the checkAgentSql mode (read = query_data,
// write = execute_data).
type AgentDatabaseMode string

const (
	AgentDatabaseRead  AgentDatabaseMode = "read"
	AgentDatabaseWrite AgentDatabaseMode = "write"
)

// AGENT_DATABASE_LIMITS (agent-database-protocol.ts). The Byte-named
// caps count UTF-16 code units, not bytes: Bun compares JS .length.
const (
	AgentDatabaseMaxSQLLength            = 20_000
	AgentDatabaseMaxParameters           = 100
	AgentDatabaseMaxParameterBytes       = 1_000_000
	AgentDatabaseMaxRows                 = 500
	AgentDatabaseMaxResultBytes          = 256_000
	AgentDatabaseMaxCellChars            = 2_000
	AgentDatabaseMaxPageCount            = 65_536
	AgentDatabaseStatementDeadlineMs     = 5_000
	AgentDatabaseMaxTables               = 64 // INPUT_LIMITS.sharedTables
	AgentDatabaseSharedTableNameMaxUTF16 = 64 // INPUT_LIMITS.sharedTableName
)

const agentDatabaseStatementDeadline = AgentDatabaseStatementDeadlineMs * time.Millisecond

// errAgentTablesUnavailable is Bun's tool-layer message when no
// AgentTables exists (data-tools.ts handleDataTool).
var errAgentTablesUnavailable = errors.New("Shared data is unavailable.")

// AgentTableSummary is one list_tables row (agent-tables.ts
// AgentTableSummary): the admin SharedTable fields plus the CREATE
// statement ("" when sqlite_master has none).
type AgentTableSummary struct {
	Name         string  `json:"name"`
	OwnerAgentID *string `json:"ownerAgentId"`
	RowCount     *int64  `json:"rowCount"`
	SQL          string  `json:"sql"`
}

// AgentDatabaseQueryResult is query_data's answer (AgentTables.query).
// Rows are cell arrays (AgentDatabaseValue): nil, int64/float64,
// string, or map[string]any{"blobBytes": n} for blobs. Note is set only
// by the MCP adapter (Bun readResult's truncated note).
type AgentDatabaseQueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
	Note      string   `json:"note,omitempty"`
}

// AgentDatabaseWriteResult is execute_data's answer (AgentTables.
// execute). LastInsertRowid is nil when the rowid is outside the safe
// integer range (Bun's bigint guard).
type AgentDatabaseWriteResult struct {
	Changes         int64  `json:"changes"`
	LastInsertRowid *int64 `json:"lastInsertRowid"`
}

func (t *AgentDataTables) agentTablesReady() bool {
	return t != nil && t.db != nil && t.db.SQL != nil
}

// ListAgentTables mirrors AgentTables.list: every visible table with
// owner, row count and CREATE statement.
func (t *AgentDataTables) ListAgentTables(ctx context.Context) ([]AgentTableSummary, error) {
	if !t.agentTablesReady() {
		return nil, errAgentTablesUnavailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureAgentTables(ctx); err != nil {
		return nil, err
	}
	return t.listAgentTablesLocked(ctx)
}

// QueryAgentData mirrors AgentTables.query (the query_data tool core):
// one read statement, capped rows/cells/bytes.
func (t *AgentDataTables) QueryAgentData(ctx context.Context, statement string, params []any) (AgentDatabaseQueryResult, error) {
	if !t.agentTablesReady() {
		return AgentDatabaseQueryResult{}, errAgentTablesUnavailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureAgentTables(ctx); err != nil {
		return AgentDatabaseQueryResult{}, err
	}
	if err := CheckAgentSQL(statement, AgentDatabaseRead); err != nil {
		return AgentDatabaseQueryResult{}, err
	}
	checked, err := CheckAgentParameters(params, statement)
	if err != nil {
		return AgentDatabaseQueryResult{}, err
	}
	return t.agentQueryLocked(ctx, statement, checked)
}

// ExecuteAgentData mirrors AgentTables.execute (the execute_data tool
// core): one write statement; a schema change (first word CREATE/DROP/
// ALTER) runs the Bun #changeSchema path — 64-table cap on CREATE,
// other agents' tables protected through the authorizer, then metadata
// forget + claim for agentID.
func (t *AgentDataTables) ExecuteAgentData(ctx context.Context, agentID, statement string, params []any) (AgentDatabaseWriteResult, error) {
	if !t.agentTablesReady() {
		return AgentDatabaseWriteResult{}, errAgentTablesUnavailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureAgentTables(ctx); err != nil {
		return AgentDatabaseWriteResult{}, err
	}
	if err := CheckAgentSQL(statement, AgentDatabaseWrite); err != nil {
		return AgentDatabaseWriteResult{}, err
	}
	checked, err := CheckAgentParameters(params, statement)
	if err != nil {
		return AgentDatabaseWriteResult{}, err
	}
	change := AgentSchemaChange(statement)
	if change == "" {
		return t.agentExecLocked(ctx, statement, checked, nil)
	}
	existing, err := t.sharedTableNames(ctx)
	if err != nil {
		return AgentDatabaseWriteResult{}, t.mapAgentDatabaseError(err, ctx, true)
	}
	if existing == nil {
		existing = []string{}
	}
	if change == "create" && len(existing) >= AgentDatabaseMaxTables {
		return AgentDatabaseWriteResult{}, fmt.Errorf("There are already %d tables. Add columns or rows to a table that exists, or remove one you created.", AgentDatabaseMaxTables)
	}
	protected := agentTablesNotOwnedBy(t.sharedTableOwners(ctx), agentID)
	result, err := t.agentExecLocked(ctx, statement, checked, protected)
	if err != nil {
		return AgentDatabaseWriteResult{}, err
	}
	// Bun's forget/claim are fire-and-forget Checks (Effect.asVoid):
	// a failed provisioning statement does not fail the write that
	// already landed. Mirror that here.
	_ = t.forgetRemovedAgentTables(ctx)
	_ = t.claimNewAgentTables(ctx, agentID, existing)
	return result, nil
}

// RemoveAgentTable mirrors AgentTables.remove (the delete_table tool
// core): find the table case-insensitively (trimmed), refuse another
// agent's table with Bun's message, drop it and forget its metadata.
// The returned name is the stored table name.
func (t *AgentDataTables) RemoveAgentTable(ctx context.Context, agentID, name string) (string, error) {
	if !t.agentTablesReady() {
		return "", errAgentTablesUnavailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureAgentTables(ctx); err != nil {
		return "", err
	}
	entries, err := t.listAgentTablesLocked(ctx)
	if err != nil {
		return "", err
	}
	wanted := strings.ToLower(strings.TrimSpace(name))
	var found *AgentTableSummary
	for i := range entries {
		if strings.ToLower(entries[i].Name) == wanted {
			found = &entries[i]
			break
		}
	}
	if found == nil {
		return "", fmt.Errorf("There is no table called %s.", name)
	}
	if found.OwnerAgentID != nil && *found.OwnerAgentID != agentID {
		return "", fmt.Errorf("%s was created by another agent. Ask that agent to remove it, or the user can remove it in agent settings.", found.Name)
	}
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	if _, err := t.db.Exec(stmtCtx, fmt.Sprintf(`DROP TABLE "%s"`, sharedQuoteIdent(found.Name))); err != nil {
		return "", t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	_ = t.forgetRemovedAgentTables(ctx)
	return found.Name, nil
}

// ensureAgentTables mirrors the Bun host's per-connection setup
// (checkSchemaVersion + trusted_schema OFF + max_page_count) and the
// #provision write that precedes every AgentTables call: a newer
// user_version refuses everything, an older one is stamped to 1.
// Caller holds t.mu and no authorizer is installed.
func (t *AgentDataTables) ensureAgentTables(ctx context.Context) error {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	version, err := t.db.UserVersion(stmtCtx)
	if err != nil {
		return t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	if version > store.SchemaVersion {
		return fmt.Errorf("A newer version of OpenBot made the shared tables file (schema %d; this version reads %d). Nothing was read or changed. Install the newer version of OpenBot to use the shared tables.", version, store.SchemaVersion)
	}
	if version < store.SchemaVersion {
		if _, err := t.db.Exec(stmtCtx, fmt.Sprintf("PRAGMA user_version = %d", store.SchemaVersion)); err != nil {
			return t.mapAgentDatabaseError(err, stmtCtx, true)
		}
	}
	if _, err := t.db.Exec(stmtCtx, "PRAGMA trusted_schema = OFF"); err != nil {
		return t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	if _, err := t.db.Exec(stmtCtx, fmt.Sprintf("PRAGMA max_page_count = %d", AgentDatabaseMaxPageCount)); err != nil {
		return t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	return nil
}

// listAgentTablesLocked is AgentTables.list without the lock/ensure:
// the caller holds t.mu. Schema read failures are errors (Bun returns
// the Check); owner/count failures degrade to nulls (sharedTableOwners
// / sharedTableCounts already swallow theirs, like Bun).
func (t *AgentDataTables) listAgentTablesLocked(ctx context.Context) ([]AgentTableSummary, error) {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	rows, err := t.db.Query(stmtCtx,
		`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite~_%' ESCAPE '~' AND name <> '`+sharedTablesMetadataTable+`' ORDER BY name`)
	if err != nil {
		return nil, t.mapAgentDatabaseError(err, stmtCtx, false)
	}
	owners := t.sharedTableOwners(stmtCtx)
	names := make([]string, 0, len(rows))
	sqlByName := make(map[string]string, len(rows))
	for _, row := range rows {
		name, ok := row["name"].(string)
		if !ok {
			continue
		}
		names = append(names, name)
		if text, ok := row["sql"].(string); ok {
			sqlByName[name] = text
		}
	}
	counts := t.sharedTableCounts(stmtCtx, names)
	entries := make([]AgentTableSummary, 0, len(names))
	for _, name := range names {
		entry := AgentTableSummary{Name: name, SQL: sqlByName[name]}
		if owner, ok := owners[name]; ok {
			ownerCopy := owner
			entry.OwnerAgentID = &ownerCopy
		}
		if count, ok := counts[name]; ok {
			countCopy := count
			entry.RowCount = &countCopy
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// forgetRemovedAgentTables deletes metadata rows for tables that no
// longer exist (Bun #forgetRemovedTables, a provision write).
func (t *AgentDataTables) forgetRemovedAgentTables(ctx context.Context) error {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	_, err := t.db.Exec(stmtCtx,
		`DELETE FROM `+sharedTablesMetadataTable+` WHERE table_name NOT IN (SELECT name FROM sqlite_master WHERE type = 'table')`)
	if err != nil {
		return t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	return nil
}

// claimNewAgentTables claims every visible table that was not in
// existing for agentID (Bun #claimNewTables): INSERT OR IGNORE from
// sqlite_master, created_at as an ISO timestamp, existing as JSON.
func (t *AgentDataTables) claimNewAgentTables(ctx context.Context, agentID string, existing []string) error {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	if existing == nil {
		existing = []string{}
	}
	raw, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	createdAt := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	_, err = t.db.Exec(stmtCtx,
		`INSERT OR IGNORE INTO `+sharedTablesMetadataTable+` (table_name, owner_agent_id, created_at) SELECT name, ?, ? FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite~_%' ESCAPE '~' AND name <> '`+sharedTablesMetadataTable+`' AND name NOT IN (SELECT value FROM json_each(?))`,
		agentID, createdAt, string(raw))
	if err != nil {
		return t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	return nil
}

// agentTablesNotOwnedBy is Bun #tablesNotOwnedBy: metadata tables whose
// owner is a different agent (unowned tables are not protected).
func agentTablesNotOwnedBy(owners map[string]string, agentID string) []string {
	protected := make([]string, 0, len(owners))
	for table, owner := range owners {
		if owner != agentID {
			protected = append(protected, table)
		}
	}
	return protected
}

// agentExecLocked runs one write statement under the authorizer.
// Caller holds t.mu; policy and parameters are already checked.
func (t *AgentDataTables) agentExecLocked(ctx context.Context, statement string, params []any, protected []string) (AgentDatabaseWriteResult, error) {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	var result AgentDatabaseWriteResult
	err := t.withAgentAuthorizer(stmtCtx, protected, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(stmtCtx, statement, params...)
		if err != nil {
			return err
		}
		if changes, err := res.RowsAffected(); err == nil {
			result.Changes = changes
		}
		if id, err := res.LastInsertId(); err == nil && agentSafeInteger(id) {
			idCopy := id
			result.LastInsertRowid = &idCopy
		}
		return nil
	})
	if err != nil {
		return AgentDatabaseWriteResult{}, t.mapAgentDatabaseError(err, stmtCtx, true)
	}
	return result, nil
}

// agentQueryLocked runs one read statement under the authorizer and
// applies the row/cell/byte caps while iterating (Bun readRows).
// Caller holds t.mu; policy and parameters are already checked.
func (t *AgentDataTables) agentQueryLocked(ctx context.Context, statement string, params []any) (AgentDatabaseQueryResult, error) {
	stmtCtx, cancel := context.WithTimeout(ctx, agentDatabaseStatementDeadline)
	defer cancel()
	result := AgentDatabaseQueryResult{
		Columns: []string{},
		Rows:    [][]any{},
	}
	err := t.withAgentAuthorizer(stmtCtx, nil, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(stmtCtx, statement, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		columns := make([]string, len(cols))
		for i, name := range cols {
			if name == "" {
				name = fmt.Sprintf("column%d", i+1)
			}
			columns[i] = name
		}
		result.Columns = columns
		units := 0
		for rows.Next() {
			if len(result.Rows) >= AgentDatabaseMaxRows || units >= AgentDatabaseMaxResultBytes {
				result.Truncated = true
				break
			}
			holders := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range holders {
				ptrs[i] = &holders[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			row := make([]any, len(holders))
			for i, value := range holders {
				row[i] = agentCellValue(value)
			}
			if raw, err := json.Marshal(row); err == nil {
				units += utf16Len(string(raw))
			}
			result.Rows = append(result.Rows, row)
		}
		return rows.Err()
	})
	if err != nil {
		return AgentDatabaseQueryResult{}, t.mapAgentDatabaseError(err, stmtCtx, false)
	}
	return result, nil
}

// withAgentAuthorizer installs the authorizer for one statement on a
// pooled connection (the single physical connection of this store),
// runs fn, then removes the authorizer and returns the connection.
// Caller holds t.mu, so no other statement can slip onto the
// connection while the policy is installed.
func (t *AgentDataTables) withAgentAuthorizer(ctx context.Context, protected []string, run func(conn *sql.Conn) error) error {
	conn, err := t.db.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	protectedSet := make(map[string]bool, len(protected))
	for _, name := range protected {
		protectedSet[strings.ToLower(name)] = true
	}
	if err := agentRegisterAuthorizer(conn, agentDatabaseAuthorizer(protectedSet)); err != nil {
		return err
	}
	defer func() { _ = agentRegisterAuthorizer(conn, nil) }()
	return run(conn)
}

func agentRegisterAuthorizer(conn *sql.Conn, fn sqlite.AuthorizerFn) error {
	return conn.Raw(func(driverConn any) error {
		registerer, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errors.New("driver connection does not implement AuthorizerRegisterer")
		}
		return registerer.RegisterAuthorizer(fn)
	})
}

// agentDatabaseAuthorizer is the Bun host's authorize() with
// provisioning false (agent provisioning writes never run under it
// here) and the statement's protected set. SQLite NULL arguments
// arrive as "" from the driver, so Bun's `second === null` PRAGMA
// check becomes second == "".
func agentDatabaseAuthorizer(protected map[string]bool) sqlite.AuthorizerFn {
	return func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
		switch action {
		case sqlite.AuthAttach, sqlite.AuthDetach:
			return sqlite.AuthorizerDeny
		case sqlite.AuthPragma:
			if arg2 == "" && arg1 != "" {
				switch strings.ToLower(arg1) {
				case "data_version", "page_size":
					return sqlite.AuthorizerOK
				}
			}
			return sqlite.AuthorizerDeny
		case sqlite.AuthCreateVTable:
			switch strings.ToLower(arg2) {
			case "fts5", "fts5vocab", "rtree", "rtreecheck":
				return sqlite.AuthorizerOK
			}
			return sqlite.AuthorizerDeny
		case sqlite.AuthFunction:
			switch strings.ToLower(arg2) {
			case "load_extension", "readfile", "writefile", "edit", "fts3_tokenizer":
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
			// Bun compares the metadata name case-sensitively here
			// (`first === METADATA_TABLE`); SQLite reports the stored
			// table name, so this is the stored-openbot_metadata case.
			if arg1 == sharedTablesMetadataTable {
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		case sqlite.AuthDropTable, sqlite.AuthDropVTable:
			return agentTableOwnedByAnother(arg1, protected)
		case sqlite.AuthAlterTable:
			return agentTableOwnedByAnother(arg2, protected)
		case sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger, sqlite.AuthDropTempTrigger:
			return agentTableOwnedByAnother(arg2, protected)
		case sqlite.AuthCreateTempTrigger:
			return sqlite.AuthorizerDeny
		default:
			return sqlite.AuthorizerOK
		}
	}
}

// agentTableOwnedByAnother is the host's tableOwnedByAnother with
// provisioning false: the metadata table and protected tables deny.
func agentTableOwnedByAnother(table string, protected map[string]bool) sqlite.AuthorizerReturnCode {
	if table == "" {
		return sqlite.AuthorizerOK
	}
	name := strings.ToLower(table)
	if name == sharedTablesMetadataTable || protected[name] {
		return sqlite.AuthorizerDeny
	}
	return sqlite.AuthorizerOK
}

// agentSafeInteger reports whether v fits the JS safe-integer range
// (Bun Number.isSafeInteger for bigint cells and rowids).
func agentSafeInteger(v int64) bool {
	return v >= -9_007_199_254_740_991 && v <= 9_007_199_254_740_991
}

// agentCellValue is the host's cellValue: null stays null, blobs
// become {blobBytes:n}, integers outside the safe range become
// strings, text truncates at maxCellChars UTF-16 units plus "…".
// The driver yields string for SQLITE_TEXT and []byte for
// SQLITE_BLOB, so []byte is exactly Bun's Uint8Array case.
func agentCellValue(value any) any {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []byte:
		return map[string]any{"blobBytes": len(v)}
	case string:
		return agentTruncateCell(v)
	case int64:
		if agentSafeInteger(v) {
			return v
		}
		return strconv.FormatInt(v, 10)
	case int:
		return agentCellValue(int64(v))
	case float64:
		return v
	case float32:
		return float64(v)
	case bool:
		return v
	case time.Time:
		return agentTruncateCell(v.Format(time.RFC3339Nano))
	default:
		return agentTruncateCell(fmt.Sprint(v))
	}
}

func agentTruncateCell(text string) string {
	if utf16Len(text) > AgentDatabaseMaxCellChars {
		return truncateUTF16(text, AgentDatabaseMaxCellChars) + "…"
	}
	return text
}

// mapAgentDatabaseError mirrors the host's toFailure messages for the
// failure kinds an agent can hit, and redacts the database path to its
// basename like redactFailure. The deadline messages are the Bun
// supervisor's stopped statements (read: nothing was written and none
// could be; write: it may have been saved).
func (t *AgentDataTables) mapAgentDatabaseError(err error, stmtCtx context.Context, write bool) error {
	if err == nil {
		return nil
	}
	if stmtCtx != nil && stmtCtx.Err() == context.DeadlineExceeded {
		if write {
			return errors.New("That statement ran longer than allowed and was stopped. It may have been saved before it stopped: read the rows it writes before you run it again. Narrow the query, add an index, or work in smaller batches.")
		}
		return errors.New("That statement ran longer than allowed and was stopped. Nothing it was writing was saved. Narrow the query, add an index, or work in smaller batches.")
	}
	message := err.Error()
	message = strings.TrimPrefix(message, "store: exec: ")
	message = strings.TrimPrefix(message, "store: query: ")
	message = strings.TrimPrefix(message, "store: user_version: ")
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "not authorized"):
		return errors.New("SQLite refused part of this statement. ATTACH, DETACH, PRAGMA, VACUUM, extensions, and TEMP triggers are not available, and a table another agent created cannot be dropped, altered, or given a trigger.")
	case strings.Contains(lower, "database is locked") || strings.Contains(lower, "database table is locked") || strings.Contains(lower, "busy"):
		return errors.New("The shared database was busy with another statement. Try the call again.")
	case strings.Contains(lower, "database or disk is full"):
		return errors.New("The shared database reached its 256 MB limit. Delete rows or tables that are no longer needed.")
	case write && (strings.Contains(lower, "readonly database") || strings.Contains(lower, "attempt to write a readonly")):
		return errors.New("Nothing was saved, because OpenBot does not have permission to change the shared tables file or its Data folder. The user account that runs OpenBot needs permission to change that folder and the files in it.")
	}
	if t != nil && t.path != "" {
		message = strings.ReplaceAll(message, t.path, filepath.Base(t.path))
	}
	return errors.New(message)
}

// --- statement rules (agent-database-rules.ts) ------------------------

var agentReadKeywords = map[string]bool{"select": true, "values": true, "explain": true}

var agentWriteKeywords = map[string]bool{
	"insert": true, "replace": true, "update": true, "delete": true,
	"create": true, "alter": true, "drop": true,
}

var agentWithTargets = map[string]bool{
	"select": true, "values": true, "insert": true,
	"replace": true, "update": true, "delete": true,
}

var agentStatementRefusals = map[string]string{
	"attach":    "ATTACH is not available. Every table is already in the one shared database.",
	"detach":    "DETACH is not available.",
	"vacuum":    "VACUUM is not available.",
	"pragma":    "PRAGMA is not available. Use list_tables to read the schema of a table.",
	"analyze":   "ANALYZE is not available.",
	"reindex":   "REINDEX is not available.",
	"begin":     "Each call runs one statement in its own transaction.",
	"commit":    "Each call runs one statement in its own transaction.",
	"end":       "Each call runs one statement in its own transaction.",
	"rollback":  "Each call runs one statement in its own transaction.",
	"savepoint": "Each call runs one statement in its own transaction.",
	"release":   "Each call runs one statement in its own transaction.",
}

// CheckAgentSQL is checkAgentSql: it classifies one statement for the
// read (query_data) or write (execute_data) lane by its effective
// first keyword, refusing trailing statements and the unavailable
// first words with Bun's exact messages.
func CheckAgentSQL(statement string, mode AgentDatabaseMode) error {
	if strings.TrimSpace(statement) == "" {
		return errors.New("Send a SQL statement.")
	}
	if utf16Len(statement) > AgentDatabaseMaxSQLLength {
		return fmt.Errorf("A statement may be at most %d characters.", AgentDatabaseMaxSQLLength)
	}
	scanned := scanAgentStatement(statement)
	if scanned.unterminated {
		return errors.New("This statement has an unterminated string, identifier, or comment.")
	}
	if scanned.hasTrailingStatement {
		return errors.New("Send one SQL statement per call. Everything after the first statement would be ignored.")
	}
	if len(scanned.words) == 0 {
		return errors.New("Send a SQL statement.")
	}
	first := scanned.words[0]
	if refusal, ok := agentStatementRefusals[first]; ok {
		return errors.New(refusal)
	}
	effective := first
	if first == "with" {
		effective = ""
		for _, word := range scanned.words[1:] {
			if agentWithTargets[word] {
				effective = word
				break
			}
		}
		if effective == "" {
			return errors.New("A WITH clause must end in SELECT, INSERT, UPDATE, or DELETE.")
		}
	}
	switch mode {
	case AgentDatabaseRead:
		if agentReadKeywords[effective] {
			return nil
		}
		if agentWriteKeywords[effective] {
			return fmt.Errorf("Use execute_data for %s. query_data only reads.", strings.ToUpper(effective))
		}
		return fmt.Errorf("%s is not available. query_data runs SELECT.", strings.ToUpper(effective))
	case AgentDatabaseWrite:
		if agentWriteKeywords[effective] {
			return nil
		}
		if agentReadKeywords[effective] {
			return errors.New("Use query_data to read rows. execute_data changes data.")
		}
		return fmt.Errorf("%s is not available.", strings.ToUpper(effective))
	default:
		return fmt.Errorf("unknown agent database mode %q", string(mode))
	}
}

// AgentSchemaChange is schemaChange: "create", "drop" or "alter" when
// the statement's first word is one ("" otherwise, including WITH…
// writes, which Bun also treats as plain writes).
func AgentSchemaChange(statement string) string {
	words := scanAgentStatement(statement).words
	if len(words) == 0 {
		return ""
	}
	switch words[0] {
	case "create", "drop", "alter":
		return words[0]
	}
	return ""
}

// CheckAgentParameters is checkAgentParameters: at most 100
// parameters, strings counted in UTF-16 units up to the shared cap,
// booleans becoming 1/0, the count matched against the statement's ?
// placeholders (numbered or named placeholders make the count
// unknowable and pass, as in Bun). A nil params slice is "no values".
func CheckAgentParameters(params []any, statement string) ([]any, error) {
	if len(params) > AgentDatabaseMaxParameters {
		return nil, fmt.Errorf("A statement may take at most %d parameters.", AgentDatabaseMaxParameters)
	}
	checked := make([]any, 0, len(params))
	units := 0
	for _, entry := range params {
		switch v := entry.(type) {
		case nil:
			checked = append(checked, nil)
		case bool:
			if v {
				checked = append(checked, int64(1))
			} else {
				checked = append(checked, int64(0))
			}
		case string:
			units += utf16Len(v)
			checked = append(checked, v)
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, errors.New("A number parameter must be finite.")
			}
			checked = append(checked, v)
		case float32:
			f := float64(v)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errors.New("A number parameter must be finite.")
			}
			checked = append(checked, f)
		case int:
			checked = append(checked, int64(v))
		case int64:
			checked = append(checked, v)
		case int32:
			checked = append(checked, int64(v))
		case uint64:
			if v > math.MaxInt64 {
				return nil, errors.New("A number parameter must be finite.")
			}
			checked = append(checked, int64(v))
		case uint:
			if uint64(v) > math.MaxInt64 {
				return nil, errors.New("A number parameter must be finite.")
			}
			checked = append(checked, int64(v))
		default:
			return nil, errors.New("Parameters must be text, numbers, booleans, or null.")
		}
	}
	if units > AgentDatabaseMaxParameterBytes {
		return nil, fmt.Errorf("The parameters together are too large. Write fewer rows per call.")
	}
	return matchAgentPlaceholders(statement, checked)
}

func matchAgentPlaceholders(statement string, params []any) ([]any, error) {
	scanned := scanAgentStatement(statement)
	var expected *int
	if !scanned.unterminated && !scanned.hasTrailingStatement {
		expected = scanned.placeholders
	}
	if expected == nil || *expected == len(params) {
		return params, nil
	}
	placeholders := fmt.Sprintf("%d ? placeholders", *expected)
	if *expected == 1 {
		placeholders = "1 ? placeholder"
	}
	values := fmt.Sprintf("%d values", len(params))
	if len(params) == 1 {
		values = "1 value"
	}
	return nil, fmt.Errorf("This statement has %s, but params has %s. Give one value for each ? in order.", placeholders, values)
}

// --- scanner (scanStatement) ------------------------------------------

const (
	agentScanSemi    = 0
	agentScanStart   = 1
	agentScanOther   = 2
	agentScanExplain = 3
	agentScanCreate  = 4
	agentScanTemp    = 5
	agentScanTrigger = 6
	agentScanEnd     = 7
)

var agentKeywordTokens = map[string]int{
	"explain":   agentScanExplain,
	"create":    agentScanCreate,
	"temp":      agentScanTemp,
	"temporary": agentScanTemp,
	"trigger":   agentScanTrigger,
	"end":       agentScanEnd,
}

// Rows are Bun's TRANSITIONS states: nothing yet, START (just ended a
// statement), in a plain statement, after EXPLAIN, after CREATE
// [TEMP], in a trigger, after `;` in a trigger, after `; END`.
var agentScanTransitions = [8][8]int{
	{1, 0, 2, 3, 4, 2, 2, 2},
	{1, 1, 2, 3, 4, 2, 2, 2},
	{1, 2, 2, 2, 2, 2, 2, 2},
	{1, 3, 3, 2, 4, 2, 2, 2},
	{1, 4, 2, 2, 2, 4, 5, 2},
	{6, 5, 5, 5, 5, 5, 5, 5},
	{6, 6, 5, 5, 5, 5, 5, 7},
	{1, 7, 5, 5, 5, 5, 5, 5},
}

type agentScannedStatement struct {
	words                []string
	hasTrailingStatement bool
	unterminated         bool
	placeholders         *int // nil when unknowable (numbered/named ?)
}

// scanAgentStatement ports scanStatement rune-for-rune (JS indexes
// UTF-16 units; astral runes are word characters in both, since their
// surrogates fall in the \u0080-\uffff class Bun scans for).
func scanAgentStatement(statement string) agentScannedStatement {
	runes := []rune(statement)
	words := []string{}
	depth := 0
	index := 0
	state := 0
	ended := false
	hasTrailingStatement := false
	placeholderCount := 0
	placeholdersUnknown := false

	see := func(token int) {
		if ended && token != agentScanSemi {
			hasTrailingStatement = true
		}
		state = agentScanTransitions[state][token]
		if state == agentScanStart {
			ended = true
		}
	}
	findFrom := func(from int, target rune) int {
		for i := from; i < len(runes); i++ {
			if runes[i] == target {
				return i
			}
		}
		return -1
	}

	for index < len(runes) {
		character := runes[index]

		if character == '?' {
			if !placeholdersUnknown {
				if index+1 < len(runes) && runes[index+1] >= '0' && runes[index+1] <= '9' {
					placeholdersUnknown = true
				} else {
					placeholderCount++
				}
			}
			see(agentScanOther)
			index++
			continue
		}
		if character == ':' || character == '@' || character == '$' {
			placeholdersUnknown = true
		}

		if character == '-' && index+1 < len(runes) && runes[index+1] == '-' {
			end := index
			for end < len(runes) && runes[end] != '\n' {
				end++
			}
			if end >= len(runes) {
				index = len(runes)
			} else {
				index = end + 1
			}
			continue
		}
		if character == '/' && index+1 < len(runes) && runes[index+1] == '*' {
			end := -1
			for i := index + 2; i+1 < len(runes); i++ {
				if runes[i] == '*' && runes[i+1] == '/' {
					end = i
					break
				}
			}
			if end == -1 {
				return agentScannedStatement{words: words, hasTrailingStatement: hasTrailingStatement, unterminated: true}
			}
			index = end + 2
			continue
		}
		if (character == 'x' || character == 'X') && index+1 < len(runes) && runes[index+1] == '\'' {
			end := findFrom(index+2, '\'')
			if end == -1 {
				return agentScannedStatement{words: words, hasTrailingStatement: hasTrailingStatement, unterminated: true}
			}
			see(agentScanOther)
			index = end + 1
			continue
		}
		if character == '\'' || character == '"' || character == '`' {
			quote := character
			index++
			for {
				end := findFrom(index, quote)
				if end == -1 {
					return agentScannedStatement{words: words, hasTrailingStatement: hasTrailingStatement, unterminated: true}
				}
				if end+1 < len(runes) && runes[end+1] == quote {
					index = end + 2
					continue
				}
				index = end + 1
				break
			}
			see(agentScanOther)
			continue
		}
		if character == '[' {
			end := findFrom(index+1, ']')
			if end == -1 {
				return agentScannedStatement{words: words, hasTrailingStatement: hasTrailingStatement, unterminated: true}
			}
			see(agentScanOther)
			index = end + 1
			continue
		}
		if character == '(' {
			see(agentScanOther)
			depth++
			index++
			continue
		}
		if character == ')' {
			see(agentScanOther)
			if depth > 0 {
				depth--
			}
			index++
			continue
		}
		if character == ';' {
			see(agentScanSemi)
			index++
			continue
		}
		if agentScanWordStart(character) {
			end := index
			for end < len(runes) && agentScanWordChar(runes[end]) {
				end++
			}
			word := strings.ToLower(string(runes[index:end]))
			token, known := agentKeywordTokens[word]
			if !known {
				token = agentScanOther
			}
			see(token)
			if depth == 0 {
				words = append(words, word)
			}
			index = end
			continue
		}
		if !agentScanSpace(character) {
			see(agentScanOther)
		}
		index++
	}

	scanned := agentScannedStatement{
		words:                words,
		hasTrailingStatement: hasTrailingStatement,
	}
	if !placeholdersUnknown {
		count := placeholderCount
		scanned.placeholders = &count
	}
	return scanned
}

func agentScanWordStart(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' || r >= 0x80
}

func agentScanWordChar(r rune) bool {
	return agentScanWordStart(r) || (r >= '0' && r <= '9') || r == '$'
}

func agentScanSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}
