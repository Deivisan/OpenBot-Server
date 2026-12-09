package teamapi

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
)

func openAgentTablesWriter(t *testing.T) *AgentDataTables {
	t.Helper()
	tables, err := OpenAgentDataTables(t.TempDir())
	if err != nil {
		t.Fatalf("OpenAgentDataTables: %v", err)
	}
	t.Cleanup(func() { _ = tables.Close() })
	return tables
}

func mustExecuteAgentData(t *testing.T, tables *AgentDataTables, agentID, statement string, params []any) AgentDatabaseWriteResult {
	t.Helper()
	result, err := tables.ExecuteAgentData(context.Background(), agentID, statement, params)
	if err != nil {
		t.Fatalf("ExecuteAgentData(%q): %v", statement, err)
	}
	return result
}

func mustQueryAgentData(t *testing.T, tables *AgentDataTables, statement string, params []any) AgentDatabaseQueryResult {
	t.Helper()
	result, err := tables.QueryAgentData(context.Background(), statement, params)
	if err != nil {
		t.Fatalf("QueryAgentData(%q): %v", statement, err)
	}
	return result
}

func TestAgentTablesWriterRoundTrip(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)

	entries, err := tables.ListAgentTables(ctx)
	if err != nil || len(entries) != 0 {
		t.Fatalf("fresh list = %+v, %v; want empty", entries, err)
	}

	mustExecuteAgentData(t, tables, "agent-a",
		"CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)", nil)
	written := mustExecuteAgentData(t, tables, "agent-a",
		"INSERT INTO notes (body) VALUES (?), (?)", []any{"first", "second"})
	if written.Changes != 2 {
		t.Fatalf("insert changes = %d, want 2", written.Changes)
	}
	if written.LastInsertRowid == nil || *written.LastInsertRowid != 2 {
		t.Fatalf("insert lastInsertRowid = %v, want 2", written.LastInsertRowid)
	}

	// Rows are shared: agent-b may write rows into agent-a's table.
	mustExecuteAgentData(t, tables, "agent-b",
		"INSERT INTO notes (body) VALUES (?)", []any{"third"})

	result := mustQueryAgentData(t, tables,
		"SELECT id, body FROM notes WHERE body = ? ORDER BY id", []any{"second"})
	if len(result.Columns) != 2 || result.Columns[0] != "id" || result.Columns[1] != "body" {
		t.Fatalf("columns = %v, want [id body]", result.Columns)
	}
	if len(result.Rows) != 1 || len(result.Rows[0]) != 2 ||
		result.Rows[0][0] != int64(2) || result.Rows[0][1] != "second" {
		t.Fatalf("rows = %v, want [[2 second]]", result.Rows)
	}
	if result.Truncated {
		t.Fatal("single row must not be truncated")
	}

	// Boolean parameters become 1/0 (Bun checkAgentParameters).
	result = mustQueryAgentData(t, tables,
		"SELECT body FROM notes WHERE id = ?", []any{true})
	if len(result.Rows) != 1 || result.Rows[0][0] != "first" {
		t.Fatalf("bool param query = %v, want [[first]]", result.Rows)
	}

	// Ownership claimed for the creator; the sync lane's admin list
	// over the same instance sees the same rows.
	entries, err = tables.ListAgentTables(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("list = %+v, %v; want one table", entries, err)
	}
	notes := entries[0]
	if notes.Name != "notes" || notes.OwnerAgentID == nil || *notes.OwnerAgentID != "agent-a" ||
		notes.RowCount == nil || *notes.RowCount != 3 {
		t.Fatalf("notes entry = %+v, want agent-a/3 rows", notes)
	}
	if !strings.Contains(notes.SQL, "CREATE TABLE notes") {
		t.Fatalf("notes sql = %q, want the CREATE statement", notes.SQL)
	}
	shared, err := tables.ListSharedTables(ctx)
	if err != nil || len(shared) != 1 || shared[0].Name != "notes" ||
		shared[0].OwnerAgentID == nil || *shared[0].OwnerAgentID != "agent-a" ||
		shared[0].RowCount == nil || *shared[0].RowCount != 3 {
		t.Fatalf("shared list = %+v, %v; want the writer's table", shared, err)
	}

	// user_version stamped by the writer (Bun host stamps 1 on write).
	version, err := tables.db.UserVersion(ctx)
	if err != nil || version != 1 {
		t.Fatalf("user_version = %d, %v; want 1", version, err)
	}
}

func TestAgentTablesWriterDeniedStatements(t *testing.T) {
	tables := openAgentTablesWriter(t)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)", nil)

	cases := []struct {
		name string
		mode AgentDatabaseMode
		sql  string
		want string
	}{
		{"query insert", AgentDatabaseRead, "INSERT INTO notes (body) VALUES ('x')", "Use execute_data for INSERT. query_data only reads."},
		{"query create", AgentDatabaseRead, "CREATE TABLE x (id INTEGER)", "Use execute_data for CREATE. query_data only reads."},
		{"query with update", AgentDatabaseRead, "WITH upd AS (SELECT 1) UPDATE notes SET body = 'x'", "Use execute_data for UPDATE. query_data only reads."},
		{"query grant", AgentDatabaseRead, "GRANT SELECT ON notes TO someone", "GRANT is not available. query_data runs SELECT."},
		{"execute select", AgentDatabaseWrite, "SELECT * FROM notes", "Use query_data to read rows. execute_data changes data."},
		{"execute explain", AgentDatabaseWrite, "EXPLAIN SELECT * FROM notes", "Use query_data to read rows. execute_data changes data."},
		{"execute values", AgentDatabaseWrite, "VALUES (1)", "Use query_data to read rows. execute_data changes data."},
		{"execute grant", AgentDatabaseWrite, "GRANT SELECT ON notes TO someone", "GRANT is not available."},
		{"pragma", AgentDatabaseWrite, "PRAGMA user_version", "PRAGMA is not available. Use list_tables to read the schema of a table."},
		{"attach", AgentDatabaseWrite, "ATTACH DATABASE 'x.db' AS x", "ATTACH is not available. Every table is already in the one shared database."},
		{"detach", AgentDatabaseWrite, "DETACH x", "DETACH is not available."},
		{"vacuum", AgentDatabaseWrite, "VACUUM", "VACUUM is not available."},
		{"analyze", AgentDatabaseWrite, "ANALYZE", "ANALYZE is not available."},
		{"reindex", AgentDatabaseWrite, "REINDEX notes", "REINDEX is not available."},
		{"begin", AgentDatabaseWrite, "BEGIN IMMEDIATE", "Each call runs one statement in its own transaction."},
		{"commit", AgentDatabaseWrite, "COMMIT", "Each call runs one statement in its own transaction."},
		{"rollback", AgentDatabaseWrite, "ROLLBACK", "Each call runs one statement in its own transaction."},
		{"savepoint", AgentDatabaseWrite, "SAVEPOINT s1", "Each call runs one statement in its own transaction."},
		{"release", AgentDatabaseWrite, "RELEASE s1", "Each call runs one statement in its own transaction."},
		{"trailing", AgentDatabaseWrite, "UPDATE notes SET body = 'x'; SELECT 1", "Send one SQL statement per call. Everything after the first statement would be ignored."},
		{"empty", AgentDatabaseWrite, "   ", "Send a SQL statement."},
		{"unterminated string", AgentDatabaseWrite, "INSERT INTO notes (body) VALUES ('oops)", "This statement has an unterminated string, identifier, or comment."},
		{"unterminated comment", AgentDatabaseRead, "SELECT /* oops", "This statement has an unterminated string, identifier, or comment."},
		{"too long", AgentDatabaseWrite, strings.Repeat("a", AgentDatabaseMaxSQLLength+1), fmt.Sprintf("A statement may be at most %d characters.", AgentDatabaseMaxSQLLength)},
		{"with no target", AgentDatabaseWrite, "WITH x AS (SELECT 1) TABLE x", "A WITH clause must end in SELECT, INSERT, UPDATE, or DELETE."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.mode == AgentDatabaseRead {
				_, err = tables.QueryAgentData(context.Background(), tc.sql, nil)
			} else {
				_, err = tables.ExecuteAgentData(context.Background(), "agent-a", tc.sql, nil)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}

	// Parameter policy errors are Bun's exact texts too.
	_, err := tables.ExecuteAgentData(context.Background(), "agent-a",
		"INSERT INTO notes (body) VALUES (?, ?)", []any{"only one"})
	want := "This statement has 2 ? placeholders, but params has 1 value. Give one value for each ? in order."
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("placeholder mismatch err = %v, want %q", err, want)
	}
	_, err = tables.ExecuteAgentData(context.Background(), "agent-a",
		"INSERT INTO notes (body) VALUES (?)", []any{math.NaN()})
	if err == nil || !strings.Contains(err.Error(), "A number parameter must be finite.") {
		t.Fatalf("NaN err = %v, want finite message", err)
	}
}

func TestAgentTablesWriterCrossAgentIsolation(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)", nil)
	mustExecuteAgentData(t, tables, "agent-b", "CREATE TABLE b_notes (id INTEGER PRIMARY KEY, body TEXT)", nil)

	const refused = "SQLite refused part of this statement."
	denied := []struct{ name, sql string }{
		{"drop other's table", "DROP TABLE notes"},
		{"alter other's table", "ALTER TABLE notes ADD COLUMN extra TEXT"},
		{"trigger on other's table", "CREATE TRIGGER b_trg AFTER INSERT ON notes BEGIN SELECT 1; END"},
		{"insert into metadata", "INSERT INTO openbot_metadata (table_name, owner_agent_id, created_at) VALUES ('fake', 'agent-b', '2026-01-01T00:00:00.000Z')"},
		{"update metadata", "UPDATE openbot_metadata SET owner_agent_id = 'agent-b' WHERE table_name = 'notes'"},
		{"delete from metadata", "DELETE FROM openbot_metadata WHERE table_name = 'notes'"},
		{"drop metadata", "DROP TABLE openbot_metadata"},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tables.ExecuteAgentData(ctx, "agent-b", tc.sql, nil)
			if err == nil || !strings.Contains(err.Error(), refused) {
				t.Fatalf("err = %v, want containing %q", err, refused)
			}
		})
	}

	// Filesystem-reading functions are denied by the authorizer
	// (the driver may answer "no such function" instead of the
	// authorizer text — both refuse the statement).
	_, err := tables.QueryAgentData(ctx, "SELECT readfile('/etc/hostname')", nil)
	if err == nil || (!strings.Contains(err.Error(), refused) && !strings.Contains(err.Error(), "readfile")) {
		t.Fatalf("readfile err = %v, want a refusal", err)
	}

	// Rows stay shared; schema control does not.
	mustExecuteAgentData(t, tables, "agent-b", "INSERT INTO notes (body) VALUES ('from b')", nil)
	mustExecuteAgentData(t, tables, "agent-a", "ALTER TABLE notes ADD COLUMN extra TEXT", nil)

	// delete_table ownership follows Bun remove().
	if _, err := tables.RemoveAgentTable(ctx, "agent-b", "notes"); err == nil ||
		!strings.Contains(err.Error(), "notes was created by another agent. Ask that agent to remove it, or the user can remove it in agent settings.") {
		t.Fatalf("remove other's err = %v, want Bun ownership message", err)
	}
	deleted, err := tables.RemoveAgentTable(ctx, "agent-b", "B_NOTES")
	if err != nil || deleted != "b_notes" {
		t.Fatalf("remove own = %q, %v; want b_notes", deleted, err)
	}

	// Unowned tables are unprotected in Bun (protected = owned by a
	// different agent): agent-b may drop a table nobody claimed.
	if _, err := tables.db.Exec(ctx, "CREATE TABLE orphan (id INTEGER)"); err != nil {
		t.Fatalf("seed orphan: %v", err)
	}
	mustExecuteAgentData(t, tables, "agent-b", "DROP TABLE orphan", nil)

	// The owner can still drop its own table through execute_data.
	mustExecuteAgentData(t, tables, "agent-a", "DROP TABLE notes", nil)
	entries, err := tables.ListAgentTables(ctx)
	if err != nil || len(entries) != 0 {
		t.Fatalf("list after drops = %+v, %v; want empty", entries, err)
	}
	// Metadata forgot the dropped tables (admin seam agrees).
	shared, err := tables.ListSharedTables(ctx)
	if err != nil || len(shared) != 0 {
		t.Fatalf("shared list after drops = %+v, %v; want empty", shared, err)
	}
}

func TestAgentTablesWriterTableCap(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	for i := 0; i < AgentDatabaseMaxTables; i++ {
		if _, err := tables.db.Exec(ctx, fmt.Sprintf("CREATE TABLE cap_%02d (id INTEGER)", i)); err != nil {
			t.Fatalf("seed cap table %d: %v", i, err)
		}
	}
	_, err := tables.ExecuteAgentData(ctx, "agent-a", "CREATE TABLE one_more (id INTEGER)", nil)
	want := fmt.Sprintf("There are already %d tables. Add columns or rows to a table that exists, or remove one you created.", AgentDatabaseMaxTables)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("cap err = %v, want %q", err, want)
	}
}

func TestAgentTablesWriterCapsAndCells(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE nums (n INTEGER)", nil)
	if _, err := tables.db.Exec(ctx,
		"WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 501) INSERT INTO nums (n) SELECT n FROM seq"); err != nil {
		t.Fatalf("seed nums: %v", err)
	}
	result := mustQueryAgentData(t, tables, "SELECT n FROM nums ORDER BY n", nil)
	if len(result.Rows) != AgentDatabaseMaxRows || !result.Truncated {
		t.Fatalf("rows = %d truncated = %v, want %d/true", len(result.Rows), result.Truncated, AgentDatabaseMaxRows)
	}
	if result.Rows[0][0] != int64(1) || result.Rows[AgentDatabaseMaxRows-1][0] != int64(AgentDatabaseMaxRows) {
		t.Fatalf("first/last = %v/%v, want 1/%d", result.Rows[0][0], result.Rows[AgentDatabaseMaxRows-1][0], AgentDatabaseMaxRows)
	}

	// Cells truncate at 2000 UTF-16 units plus the ellipsis.
	long := strings.Repeat("a", AgentDatabaseMaxCellChars+5)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE texts (body TEXT)", nil)
	mustExecuteAgentData(t, tables, "agent-a", "INSERT INTO texts (body) VALUES (?)", []any{long})
	result = mustQueryAgentData(t, tables, "SELECT body FROM texts", nil)
	cell, _ := result.Rows[0][0].(string)
	if utf16Len(cell) != AgentDatabaseMaxCellChars+1 || !strings.HasSuffix(cell, "…") ||
		!strings.HasPrefix(cell, strings.Repeat("a", AgentDatabaseMaxCellChars)) {
		t.Fatalf("cell utf16 = %d suffix %q, want 2000 a's + ellipsis", utf16Len(cell), cell[max(0, len(cell)-3):])
	}

	// Blobs answer {blobBytes:n} like the Bun host.
	mustExecuteAgentData(t, tables, "agent-a", "INSERT INTO texts (body) VALUES (x'00FF10')", nil)
	result = mustQueryAgentData(t, tables, "SELECT body FROM texts ORDER BY rowid DESC LIMIT 1", nil)
	blob, ok := result.Rows[0][0].(map[string]any)
	if !ok || blob["blobBytes"] != 3 {
		t.Fatalf("blob cell = %#v, want {blobBytes:3}", result.Rows[0][0])
	}
}

func TestAgentTablesWriterNewerSchemaRefuses(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)", nil)
	if _, err := tables.db.Exec(ctx, "PRAGMA user_version = 2"); err != nil {
		t.Fatalf("stamp newer: %v", err)
	}
	const newer = "A newer version of OpenBot made the shared tables file (schema 2; this version reads 1). Nothing was read or changed. Install the newer version of OpenBot to use the shared tables."
	if _, err := tables.ListAgentTables(ctx); err == nil || err.Error() != newer {
		t.Fatalf("list err = %v, want newer message", err)
	}
	if _, err := tables.QueryAgentData(ctx, "SELECT * FROM notes", nil); err == nil || err.Error() != newer {
		t.Fatalf("query err = %v, want newer message", err)
	}
	if _, err := tables.ExecuteAgentData(ctx, "agent-a", "INSERT INTO notes (body) VALUES ('lost')", nil); err == nil || err.Error() != newer {
		t.Fatalf("execute err = %v, want newer message", err)
	}
	if _, err := tables.RemoveAgentTable(ctx, "agent-a", "notes"); err == nil || err.Error() != newer {
		t.Fatalf("remove err = %v, want newer message", err)
	}
	rows, err := tables.db.Query(ctx, "SELECT body FROM notes")
	if err != nil || len(rows) != 0 {
		t.Fatalf("notes after refusals = %v, %v; want untouched empty", rows, err)
	}
}

func TestCheckAgentSQLScannedCases(t *testing.T) {
	ok := []struct {
		mode AgentDatabaseMode
		sql  string
	}{
		{AgentDatabaseRead, "  -- lead comment\n SELECT 1"},
		{AgentDatabaseRead, "/* lead */ SELECT ';'"},
		{AgentDatabaseRead, "SELECT 1; -- trailing comment only"},
		{AgentDatabaseRead, "SELECT 'a'';b'"},
		{AgentDatabaseRead, "SELECT [a;b] FROM t"},
		{AgentDatabaseRead, "SELECT x'3B'"},
		{AgentDatabaseRead, "EXPLAIN QUERY PLAN SELECT 1"},
		{AgentDatabaseRead, "VALUES (1), (2)"},
		{AgentDatabaseRead, "WITH x AS (SELECT 1) SELECT * FROM x"},
		{AgentDatabaseWrite, "/* c */ INSERT INTO t VALUES (1)"},
		{AgentDatabaseWrite, "WITH x AS (SELECT 1) DELETE FROM t WHERE id IN (SELECT * FROM x)"},
		{AgentDatabaseWrite, "REPLACE INTO t VALUES (1)"},
		{AgentDatabaseWrite, "CREATE TRIGGER trg AFTER INSERT ON t BEGIN UPDATE t SET a = 1; SELECT 1; END"},
		{AgentDatabaseWrite, "CREATE TEMP TABLE tmp_t (id INTEGER)"},
	}
	for _, tc := range ok {
		if err := CheckAgentSQL(tc.sql, tc.mode); err != nil {
			t.Errorf("CheckAgentSQL(%q, %s) = %v, want ok", tc.sql, tc.mode, err)
		}
	}
}

func TestCheckAgentParametersCases(t *testing.T) {
	// Numbered placeholders make the count unknowable: any count passes.
	checked, err := CheckAgentParameters([]any{7}, "SELECT ?1, ?2")
	if err != nil || len(checked) != 1 || checked[0] != int64(7) {
		t.Fatalf("numbered = %v, %v; want [7]", checked, err)
	}
	// A ? inside a string literal is not a placeholder.
	if _, err := CheckAgentParameters([]any{"x"}, "SELECT '?', ?"); err != nil {
		t.Fatalf("string placeholder = %v, want ok", err)
	}
	// Named placeholders also make the count unknowable.
	if _, err := CheckAgentParameters(nil, "SELECT $named"); err != nil {
		t.Fatalf("named placeholder = %v, want ok", err)
	}
	// Bool normalizes to 1/0.
	checked, err = CheckAgentParameters([]any{true, false}, "INSERT INTO t VALUES (?, ?)")
	if err != nil || checked[0] != int64(1) || checked[1] != int64(0) {
		t.Fatalf("bools = %v, %v; want [1 0]", checked, err)
	}
	// Count cap precedes matching.
	many := make([]any, AgentDatabaseMaxParameters+1)
	if _, err := CheckAgentParameters(many, "SELECT 1"); err == nil ||
		!strings.Contains(err.Error(), "A statement may take at most 100 parameters.") {
		t.Fatalf("101 params err = %v, want count message", err)
	}
	// String units cap (UTF-16, astral counts twice).
	huge := strings.Repeat("a", AgentDatabaseMaxParameterBytes+1)
	if _, err := CheckAgentParameters([]any{huge}, "SELECT ?"); err == nil ||
		!strings.Contains(err.Error(), "The parameters together are too large. Write fewer rows per call.") {
		t.Fatalf("huge param err = %v, want size message", err)
	}
	// Unsupported types refuse with Bun's message.
	if _, err := CheckAgentParameters([]any{[]string{"x"}}, "SELECT ?"); err == nil ||
		!strings.Contains(err.Error(), "Parameters must be text, numbers, booleans, or null.") {
		t.Fatalf("slice param err = %v, want type message", err)
	}
	// Singular wording.
	if _, err := CheckAgentParameters([]any{"a", "b"}, "SELECT ?"); err == nil ||
		!strings.Contains(err.Error(), "This statement has 1 ? placeholder, but params has 2 values.") {
		t.Fatalf("singular err = %v, want singular wording", err)
	}
}
