package teamapi

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
)

// The agent-tables resolver wired to the bridge's real identity
// carrier: a context the host bridge injected (here built directly
// with mcp.WithAgentIdentity, exactly what identityHandler does
// from the registry) claims ownership; a bare context refuses —
// the same refusal the daemon's shared-token path yields today.

func TestAgentTablesMCPToolsRealResolverClaimsOwnership(t *testing.T) {
	ctx := context.Background()
	tables := openAgentTablesWriter(t)
	tools := tables.AgentTablesMCPTools(mcp.AgentIdentityResolver)
	byName := make(map[string]int, len(tools))
	for i, tool := range tools {
		byName[tool.Name] = i
	}
	execute := tools[byName["execute_data"]]
	remove := tools[byName["delete_table"]]

	// Anonymous (shared-token path): refuse, create nothing.
	if _, err := execute.Call(ctx, map[string]any{"sql": "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)"}); err == nil ||
		!strings.Contains(err.Error(), "Shared data is unavailable.") {
		t.Fatalf("anonymous execute err = %v, want unavailable", err)
	}

	// Agent A's resolved identity: create claims the table for A.
	agentACtx := mcp.WithAgentIdentity(ctx, "agent-a")
	if _, err := execute.Call(agentACtx, map[string]any{"sql": "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)"}); err != nil {
		t.Fatalf("agent-a execute create: %v", err)
	}
	entries, err := tables.ListAgentTables(ctx)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "notes" ||
		entries[0].OwnerAgentID == nil || *entries[0].OwnerAgentID != "agent-a" {
		t.Fatalf("tables = %+v, want notes owned by agent-a", entries)
	}

	// Agent B's identity does not own the table: delete refuses and
	// the table survives.
	agentBCtx := mcp.WithAgentIdentity(ctx, "agent-b")
	if _, err := remove.Call(agentBCtx, map[string]any{"name": "notes"}); err == nil {
		t.Fatal("agent-b delete of agent-a's table: want refusal, got success")
	}
	// Anonymous delete refuses too (unchanged honest refusal).
	if _, err := remove.Call(ctx, map[string]any{"name": "notes"}); err == nil ||
		!strings.Contains(err.Error(), "Shared data is unavailable.") {
		t.Fatalf("anonymous delete err = %v, want unavailable", err)
	}

	// The owner deletes.
	value, err := remove.Call(agentACtx, map[string]any{"name": "notes"})
	if err != nil {
		t.Fatalf("agent-a delete: %v", err)
	}
	if deleted, _ := value.(map[string]any)["deleted"].(string); deleted != "notes" {
		t.Fatalf("delete result = %v, want deleted notes", value)
	}
}
