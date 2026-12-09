package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// agentsChangedFixture builds a Daemon over a real SQLite roster with
// the given agent rows (nil rows = empty roster), capturing log lines.
// The bridge is absent (remoteGlue nil), so events go to the log like
// the other changed events in events_test.go.
func agentsChangedFixture(t *testing.T, agents ...string) (*Daemon, *[]string, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.Exec(ctx, `CREATE TABLE projection_agents (
		agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
		updated_at TEXT, agent_json TEXT, sort_order INTEGER
	)`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	for i, agentJSON := range agents {
		id := fmt.Sprintf("a%d", i+1)
		if _, err := db.Exec(ctx,
			`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
			 VALUES (?, 'th', 'opencode', '2026-12-09T00:00:00Z', ?, ?)`,
			id, agentJSON, i+1); err != nil {
			t.Fatalf("insert agent %s: %v", id, err)
		}
	}
	var logged []string
	d := &Daemon{
		cfg: Config{Logf: func(format string, args ...any) {
			logged = append(logged, fmt.Sprintf(format, args...))
		}},
		sqlStore: teamapi.NewSQLStore(db),
	}
	return d, &logged, db
}

func TestEmitAgentsChangedWithoutBridge(t *testing.T) {
	d, logged, _ := agentsChangedFixture(t,
		`{"id":"a1","name":"Rodin"}`,
		`{"id":"a2","name":"Second"}`,
	)

	d.emitAgentsChanged()
	if len(*logged) != 1 {
		t.Fatalf("logged = %v, want 1 line", *logged)
	}
	if !strings.Contains((*logged)[0], "agents changed agents=2") {
		t.Fatalf("logged[0] = %q, want agents changed agents=2", (*logged)[0])
	}

	// A genuinely empty roster is a real event (the app clears its
	// list), not a drop: the log line reports zero agents.
	d2, logged2, _ := agentsChangedFixture(t)
	d2.emitAgentsChanged()
	if len(*logged2) != 1 || !strings.Contains((*logged2)[0], "agents changed agents=0") {
		t.Fatalf("empty roster logged = %v, want one agents=0 line", *logged2)
	}
}

func TestEmitAgentsChangedSkipsMalformedRows(t *testing.T) {
	// Rows that are not summary objects (no non-empty string id) are
	// skipped instead of sinking the whole event: the app decoder
	// validates every entry.
	d, logged, _ := agentsChangedFixture(t,
		`{"id":"a1","name":"Rodin"}`,
		`{"name":"missing id"}`,
		`{"id":"","name":"empty id"}`,
		`["not","an","object"]`,
	)

	d.emitAgentsChanged()
	if len(*logged) != 1 || !strings.Contains((*logged)[0], "agents changed agents=1") {
		t.Fatalf("logged = %v, want one agents=1 line", *logged)
	}
}

func TestEmitAgentsChangedNoStore(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	// No roster store (partially built daemon): logged and dropped,
	// never sent, never panics.
	d.emitAgentsChanged()
	if len(logged) != 1 || !strings.Contains(logged[0], "roster unavailable") {
		t.Fatalf("logged = %v, want one roster-unavailable line", logged)
	}
}

func TestEmitHiddenAgentsChangedAgentsOrder(t *testing.T) {
	d, logged, _ := agentsChangedFixture(t, `{"id":"a1","name":"Rodin"}`)

	// Bun setAgentHidden order: hidden-agents-changed first, then
	// agents-changed with the fresh roster.
	d.emitHiddenAgentsChangedAgents([]hidden.Entry{
		{AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	})
	if len(*logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines (hidden, then agents)", *logged)
	}
	if !strings.Contains((*logged)[0], "hidden agents changed agents=1") {
		t.Fatalf("logged[0] = %q, want hidden agents changed agents=1", (*logged)[0])
	}
	if !strings.Contains((*logged)[1], "agents changed agents=1") {
		t.Fatalf("logged[1] = %q, want agents changed agents=1", (*logged)[1])
	}
}
