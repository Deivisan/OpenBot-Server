package teamapi

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
)

func fixedAgentResolver(id string) func(context.Context) string {
	return func(context.Context) string { return id }
}

func findAgentTablesTool(t *testing.T, tables *AgentDataTables, resolver func(context.Context) string, name string) mcp.Tool {
	t.Helper()
	for _, tool := range tables.AgentTablesMCPTools(resolver) {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("no tool named %q in the agent tables catalog", name)
	return mcp.Tool{}
}

func TestAgentTablesMCPToolsCatalog(t *testing.T) {
	tables := openAgentTablesWriter(t)
	tools := tables.AgentTablesMCPTools(fixedAgentResolver("agent-a"))
	if len(tools) != 4 {
		t.Fatalf("tools = %d, want 4 (list_tables, query_data, execute_data, delete_table)", len(tools))
	}
	want := []struct{ name, descriptionPart string }{
		{"list_tables", "List the tables in the shared database"},
		{"query_data", "Run one SELECT against the shared database"},
		{"execute_data", "Run one INSERT, UPDATE, DELETE, CREATE TABLE, or other write"},
		{"delete_table", "Delete a table and every row in it"},
	}
	for i, w := range want {
		tool := tools[i]
		if tool.Name != w.name {
			t.Fatalf("tools[%d] = %q, want %q", i, tool.Name, w.name)
		}
		if !strings.Contains(tool.Description, w.descriptionPart) {
			t.Fatalf("%s description = %q, want Bun text containing %q", tool.Name, tool.Description, w.descriptionPart)
		}
		if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Fatalf("%s schema = %v, want strict object", tool.Name, tool.InputSchema)
		}
	}
	required, _ := tools[1].InputSchema["required"].([]any)
	if len(required) != 1 || required[0] != "sql" {
		t.Fatalf("query_data required = %v, want [sql]", required)
	}
	required, _ = tools[3].InputSchema["required"].([]any)
	if len(required) != 1 || required[0] != "name" {
		t.Fatalf("delete_table required = %v, want [name]", required)
	}
}

func TestAgentTablesMCPToolsRoundTrip(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	resolver := fixedAgentResolver("agent-a")

	list := findAgentTablesTool(t, tables, resolver, "list_tables")
	value, err := list.Call(ctx, map[string]any{"ignored": true})
	if err != nil {
		t.Fatalf("list_tables: %v", err)
	}
	answer, _ := value.(map[string]any)
	listed, _ := answer["tables"].([]AgentTableSummary)
	if len(listed) != 0 {
		t.Fatalf("fresh tables = %+v, want empty", listed)
	}

	execute := findAgentTablesTool(t, tables, resolver, "execute_data")
	if _, err := execute.Call(ctx, map[string]any{
		"sql": "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)",
	}); err != nil {
		t.Fatalf("execute_data create: %v", err)
	}
	written, err := execute.Call(ctx, map[string]any{
		"sql":    "INSERT INTO notes (body) VALUES (?)",
		"params": []any{"hello"},
	})
	if err != nil {
		t.Fatalf("execute_data insert: %v", err)
	}
	result, _ := written.(AgentDatabaseWriteResult)
	if result.Changes != 1 || result.LastInsertRowid == nil || *result.LastInsertRowid != 1 {
		t.Fatalf("insert result = %+v, want changes 1 rowid 1", result)
	}

	query := findAgentTablesTool(t, tables, resolver, "query_data")
	value, err = query.Call(ctx, map[string]any{
		"sql":    "SELECT body FROM notes WHERE body = ?",
		"params": []any{"hello"},
	})
	if err != nil {
		t.Fatalf("query_data: %v", err)
	}
	rows, _ := value.(AgentDatabaseQueryResult)
	if len(rows.Rows) != 1 || rows.Rows[0][0] != "hello" || rows.Note != "" {
		t.Fatalf("query result = %+v, want one hello row, no note", rows)
	}

	remove := findAgentTablesTool(t, tables, resolver, "delete_table")
	value, err = remove.Call(ctx, map[string]any{"name": "notes"})
	if err != nil {
		t.Fatalf("delete_table: %v", err)
	}
	answer, _ = value.(map[string]any)
	if answer["deleted"] != "notes" {
		t.Fatalf("delete result = %v, want deleted notes", answer)
	}
}

func TestAgentTablesMCPToolsTruncationNote(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	mustExecuteAgentData(t, tables, "agent-a", "CREATE TABLE nums (n INTEGER)", nil)
	if _, err := tables.db.Exec(ctx,
		"WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 501) INSERT INTO nums (n) SELECT n FROM seq"); err != nil {
		t.Fatalf("seed nums: %v", err)
	}
	query := findAgentTablesTool(t, tables, fixedAgentResolver("agent-a"), "query_data")
	value, err := query.Call(ctx, map[string]any{"sql": "SELECT n FROM nums ORDER BY n"})
	if err != nil {
		t.Fatalf("query_data: %v", err)
	}
	rows, _ := value.(AgentDatabaseQueryResult)
	wantNote := "This answer stops at the first 500 rows. Count with SELECT count(*), or narrow the query with WHERE, LIMIT, and OFFSET."
	if !rows.Truncated || rows.Note != wantNote {
		t.Fatalf("truncated = %v note = %q, want Bun readResult note", rows.Truncated, rows.Note)
	}
}

func TestAgentTablesMCPToolsValidationAndIdentity(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	resolver := fixedAgentResolver("agent-a")

	query := findAgentTablesTool(t, tables, resolver, "query_data")
	for name, args := range map[string]map[string]any{
		"unknown key":  {"sql": "SELECT 1", "nope": true},
		"sql not text": {"sql": 3},
		"sql missing":  {},
		"params shape": {"sql": "SELECT 1", "params": "x"},
	} {
		if _, err := query.Call(ctx, args); err == nil {
			t.Fatalf("query_data %s: want a tool error", name)
		}
	}
	// Policy messages still come from the writer verbatim.
	if _, err := query.Call(ctx, map[string]any{"sql": "DELETE FROM t"}); err == nil ||
		!strings.Contains(err.Error(), "Use execute_data for DELETE. query_data only reads.") {
		t.Fatalf("query_data delete err = %v, want Bun policy message", err)
	}

	remove := findAgentTablesTool(t, tables, resolver, "delete_table")
	for name, args := range map[string]map[string]any{
		"unknown key": {"name": "t", "nope": true},
		"empty name":  {"name": ""},
		"long name":   {"name": strings.Repeat("a", 65)},
		"name type":   {"name": 3},
	} {
		if _, err := remove.Call(ctx, args); err == nil {
			t.Fatalf("delete_table %s: want a tool error", name)
		}
	}

	// Without an agent identity, execute/delete refuse honestly and
	// create nothing; reads keep working.
	anon := func(context.Context) string { return "" }
	execute := findAgentTablesTool(t, tables, anon, "execute_data")
	if _, err := execute.Call(ctx, map[string]any{"sql": "CREATE TABLE notes (id INTEGER)"}); err == nil ||
		!strings.Contains(err.Error(), "Shared data is unavailable.") {
		t.Fatalf("anonymous execute err = %v, want unavailable", err)
	}
	if _, err := execute.Call(ctx, map[string]any{"sql": "SELECT 1"}); err == nil ||
		!strings.Contains(err.Error(), "Shared data is unavailable.") {
		t.Fatalf("anonymous execute (read sql) err = %v, want unavailable before policy", err)
	}
	removeAnon := findAgentTablesTool(t, tables, anon, "delete_table")
	if _, err := removeAnon.Call(ctx, map[string]any{"name": "notes"}); err == nil ||
		!strings.Contains(err.Error(), "Shared data is unavailable.") {
		t.Fatalf("anonymous delete err = %v, want unavailable", err)
	}
	entries, err := tables.ListAgentTables(ctx)
	if err != nil || len(entries) != 0 {
		t.Fatalf("tables after anonymous calls = %+v, %v; want none created", entries, err)
	}
	if _, err := query.Call(ctx, map[string]any{"sql": "SELECT 1"}); err != nil {
		t.Fatalf("anonymous query_data should still read: %v", err)
	}
}

func TestAgentTablesMCPToolsNilStore(t *testing.T) {
	var tables *AgentDataTables
	tools := tables.AgentTablesMCPTools(fixedAgentResolver("agent-a"))
	if len(tools) != 4 {
		t.Fatalf("nil store tools = %d, want 4 catalogued (all refusing)", len(tools))
	}
	for _, tool := range tools {
		args := map[string]any{}
		switch tool.Name {
		case "query_data", "execute_data":
			args["sql"] = "SELECT 1"
			if tool.Name == "execute_data" {
				args["sql"] = "CREATE TABLE t (id INTEGER)"
			}
		case "delete_table":
			args["name"] = "t"
		}
		if _, err := tool.Call(context.Background(), args); err == nil ||
			!strings.Contains(err.Error(), "Shared data is unavailable.") {
			t.Fatalf("%s on nil store err = %v, want unavailable", tool.Name, err)
		}
	}
}
