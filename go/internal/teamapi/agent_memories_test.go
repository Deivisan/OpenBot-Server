package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func TestAgentMemoryCreateListRoundTrip(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	memory, err := sqlStore.CreateAgentMemory(ctx, "a1", "  The repo is openbot  ", 256)
	if err != nil {
		t.Fatalf("CreateAgentMemory: %v", err)
	}
	if memory.ID == "" || memory.Text != "The repo is openbot" {
		t.Fatalf("memory = %+v, want trimmed text and an id", memory)
	}
	if memory.Origin != "manual" || memory.SourceTurnID != nil {
		t.Fatalf("memory = %+v, want manual origin and no source turn", memory)
	}
	if memory.AgentID != "a1" {
		t.Fatalf("AgentID = %q, want a1", memory.AgentID)
	}
	listed, err := sqlStore.ListAgentMemories(ctx, "a1")
	if err != nil || len(listed) != 1 || listed[0].ID != memory.ID {
		t.Fatalf("List = %+v, %v, want the one memory", listed, err)
	}
	// The selection row defaults to searchable / not user-controlled
	// / revision 0 (the Bun insert-trigger default).
	selections, usedBytes, budget, hasMore, err := sqlStore.SelectionPage(ctx, "a1", nil, 256)
	if err != nil || hasMore {
		t.Fatalf("SelectionPage = %v, %v, hasMore=%v", selections, err, hasMore)
	}
	if budget != AgentMemoryContextBudgetBytes || len(selections) != 1 {
		t.Fatalf("selections = %+v budget=%d, want one selection and budget 8192", selections, budget)
	}
	sel := selections[0]
	if sel.MemoryID != memory.ID || sel.Inclusion != "searchable" || sel.UserControlled || sel.Revision != 0 {
		t.Fatalf("selection = %+v, want searchable/0/0", sel)
	}
	if usedBytes > budget {
		t.Fatalf("usedBytes = %d > budget %d", usedBytes, budget)
	}
	// Unknown agent lists empty (no agent check at the store layer).
	empty, err := sqlStore.ListAgentMemories(ctx, "ghost")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("List ghost = %v, %v, want empty non-nil", empty, err)
	}
}

func TestAgentMemoryDuplicateReturnsExisting(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	first, err := sqlStore.CreateAgentMemory(ctx, "a1", "Bun fact", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	again, err := sqlStore.CreateAgentMemory(ctx, "a1", "Bun fact", 256)
	if err != nil || again.ID != first.ID {
		t.Fatalf("duplicate create = %+v, %v, want id %q", again, err, first.ID)
	}
	// Updating a second memory onto the first's text deletes the
	// second and returns the first (Bun save duplicate branch).
	other, err := sqlStore.CreateAgentMemory(ctx, "a1", "Other fact", 256)
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	merged, err := sqlStore.UpdateAgentMemory(ctx, "a1", other.ID, "Bun fact")
	if err != nil || merged.ID != first.ID {
		t.Fatalf("update onto duplicate = %+v, %v, want id %q", merged, err, first.ID)
	}
	listed, err := sqlStore.ListAgentMemories(ctx, "a1")
	if err != nil || len(listed) != 1 {
		t.Fatalf("List = %d, %v, want 1 (replaced fact deleted)", len(listed), err)
	}
}

func TestAgentMemoryUpdateReplace(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	saved, err := sqlStore.CreateAgentMemory(ctx, "a1", "Old text", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	replaced, err := sqlStore.UpdateAgentMemory(ctx, "a1", saved.ID, "New text")
	if err != nil || replaced.ID != saved.ID || replaced.Text != "New text" || replaced.Origin != "manual" {
		t.Fatalf("replace = %+v, %v, want same id, new text, manual", replaced, err)
	}
	if replaced.CreatedAt != saved.CreatedAt {
		t.Fatalf("CreatedAt = %q, want %q (replace keeps it)", replaced.CreatedAt, saved.CreatedAt)
	}
	// The selection revision bumps on a text update (the Bun update
	// trigger; explicit here on a Go-created database).
	sel, err := sqlStore.getSelection(ctx, "a1", saved.ID)
	if err != nil || sel == nil || sel.Revision != 1 {
		t.Fatalf("selection after update = %+v, %v, want revision 1", sel, err)
	}
	if _, err := sqlStore.UpdateAgentMemory(ctx, "a1", "memory-nope", "Text"); err != ErrAgentMemoryGone {
		t.Fatalf("update unknown err = %v, want ErrAgentMemoryGone", err)
	}
}

func TestAgentMemoryTextValidationUTF16(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	for _, text := range []string{"", "   "} {
		if _, err := sqlStore.CreateAgentMemory(ctx, "a1", text, 256); err != ErrAgentMemoryTextRequired {
			t.Fatalf("text %q err = %v, want ErrAgentMemoryTextRequired", text, err)
		}
	}
	tooLong := strings.Repeat("x", AgentMemoryTextMax+1)
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", tooLong, 256); err != ErrAgentMemoryTextTooLong {
		t.Fatalf("501 units err = %v, want ErrAgentMemoryTextTooLong", err)
	}
	// The cap counts UTF-16 units: 500 astral runes are 1000 units.
	astral := strings.Repeat("\U0001F600", AgentMemoryTextMax)
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", astral, 256); err != ErrAgentMemoryTextTooLong {
		t.Fatalf("astral err = %v, want ErrAgentMemoryTextTooLong", err)
	}
	// 250 astral runes are exactly 500 UTF-16 units and fit.
	fits := strings.Repeat("\U0001F600", AgentMemoryTextMax/2)
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", fits, 256); err != nil {
		t.Fatalf("500-unit astral text: %v", err)
	}
}

func TestAgentMemoryLimitEnforcement(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	const limit = 2
	first, err := sqlStore.CreateAgentMemory(ctx, "a1", "Fact one", limit)
	if err != nil {
		t.Fatalf("create 1: %v", err)
	}
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", "Fact two", limit); err != nil {
		t.Fatalf("create 2: %v", err)
	}
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", "Fact three", limit); err == nil ||
		!strings.Contains(err.Error(), "up to 2 memories") {
		t.Fatalf("third create err = %v, want the Bun limit text", err)
	}
	// A duplicate save at the limit returns the existing fact.
	if again, err := sqlStore.CreateAgentMemory(ctx, "a1", "Fact one", limit); err != nil || again.ID != first.ID {
		t.Fatalf("duplicate at limit = %+v, %v, want id %q", again, err, first.ID)
	}
	// Replacing an existing fact past the limit still works.
	listed, err := sqlStore.ListAgentMemories(ctx, "a1")
	if err != nil || len(listed) != 2 {
		t.Fatalf("List = %d, %v, want 2", len(listed), err)
	}
	if _, err := sqlStore.UpdateAgentMemory(ctx, "a1", listed[0].ID, "Replaced"); err != nil {
		t.Fatalf("replace at limit: %v", err)
	}
}

func TestAgentMemoryDeleteAndClear(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	saved, err := sqlStore.CreateAgentMemory(ctx, "a1", "A fact", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := sqlStore.CreateAgentMemory(ctx, "a1", "B fact", 256); err != nil {
		t.Fatalf("create B: %v", err)
	}
	if deleted, err := sqlStore.DeleteAgentMemory(ctx, "a1", saved.ID); err != nil || !deleted {
		t.Fatalf("Delete = %v, %v, want true", deleted, err)
	}
	// The selection row went with it.
	if sel, err := sqlStore.getSelection(ctx, "a1", saved.ID); err != nil || sel != nil {
		t.Fatalf("selection after delete = %+v, %v, want nil", sel, err)
	}
	if deleted, err := sqlStore.DeleteAgentMemory(ctx, "a1", saved.ID); err != nil || deleted {
		t.Fatalf("Delete again = %v, %v, want false", deleted, err)
	}
	if deleted, err := sqlStore.DeleteAgentMemory(ctx, "ghost", saved.ID); err != nil || deleted {
		t.Fatalf("Delete unknown agent = %v, %v, want false", deleted, err)
	}
	count, err := sqlStore.ClearAgentMemories(ctx, "a1")
	if err != nil || count != 1 {
		t.Fatalf("Clear = %d, %v, want 1", count, err)
	}
	if count, err := sqlStore.ClearAgentMemories(ctx, "a1"); err != nil || count != 0 {
		t.Fatalf("Clear again = %d, %v, want 0", count, err)
	}
}

func TestAgentMemoryPageWalk(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	ids := make(map[string]bool)
	for i := 0; i < 5; i++ {
		memory, err := sqlStore.CreateAgentMemory(ctx, "a1", fmt.Sprintf("Fact %d", i), 256)
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids[memory.ID] = true
	}
	// Page size 2 walks id order with a cursor.
	var after *string
	seen := map[string]bool{}
	for page := 0; page < 10; page++ {
		memories, hasMore, err := sqlStore.ListAgentMemoriesPage(ctx, "a1", after, 2)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for i := 1; i < len(memories); i++ {
			if memories[i-1].ID >= memories[i].ID {
				t.Fatalf("page %d not id-ordered: %q >= %q", page, memories[i-1].ID, memories[i].ID)
			}
		}
		for _, memory := range memories {
			if seen[memory.ID] {
				t.Fatalf("memory %s seen twice", memory.ID)
			}
			seen[memory.ID] = true
		}
		if !hasMore {
			break
		}
		last := memories[len(memories)-1].ID
		after = &last
		if page == 9 {
			t.Fatal("page walk never ended")
		}
	}
	if len(seen) != 5 {
		t.Fatalf("walk saw %d memories, want 5", len(seen))
	}
}

func TestAgentMemoryInclusions(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	memory, err := sqlStore.CreateAgentMemory(ctx, "a1", "Essential fact", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Stale revision conflicts (Bun memorySelectionConflict).
	err = sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: memory.ID, Inclusion: "essential", ExpectedRevision: 7},
	})
	if err != ErrAgentMemorySelectionConflict {
		t.Fatalf("stale inclusion err = %v, want conflict", err)
	}
	// Unknown memory conflicts too.
	err = sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: "memory-nope", Inclusion: "essential", ExpectedRevision: 0},
	})
	if err != ErrAgentMemorySelectionConflict {
		t.Fatalf("unknown inclusion err = %v, want conflict", err)
	}
	// A good change applies: user-controlled, revision +1.
	err = sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: memory.ID, Inclusion: "essential", ExpectedRevision: 0},
	})
	if err != nil {
		t.Fatalf("set essential: %v", err)
	}
	sel, err := sqlStore.getSelection(ctx, "a1", memory.ID)
	if err != nil || sel == nil || sel.Inclusion != "essential" || !sel.UserControlled || sel.Revision != 1 {
		t.Fatalf("selection = %+v, %v, want essential/UC/rev1", sel, err)
	}
	// "automatic" releases the user choice, keeping the inclusion.
	err = sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: memory.ID, Inclusion: "automatic", ExpectedRevision: 1},
	})
	if err != nil {
		t.Fatalf("set automatic: %v", err)
	}
	sel, _ = sqlStore.getSelection(ctx, "a1", memory.ID)
	if sel == nil || sel.Inclusion != "essential" || sel.UserControlled || sel.Revision != 2 {
		t.Fatalf("selection after automatic = %+v, want essential/not-UC/rev2", sel)
	}
	// Duplicate ids in one batch conflict.
	err = sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: memory.ID, Inclusion: "searchable", ExpectedRevision: 2},
		{MemoryID: memory.ID, Inclusion: "searchable", ExpectedRevision: 2},
	})
	if err != ErrAgentMemorySelectionConflict {
		t.Fatalf("duplicate batch err = %v, want conflict", err)
	}
}

func TestAgentMemoryEssentialBudget(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	// Each fact serializes to ~460 bytes of essential block; the
	// 8192-byte budget holds fewer than 25 of them.
	const total = 30
	ids := make([]string, 0, total)
	for i := 0; i < total; i++ {
		text := strings.Repeat("x", 400) + fmt.Sprintf("-%02d", i)
		memory, err := sqlStore.CreateAgentMemory(ctx, "a1", text, 256)
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids = append(ids, memory.ID)
	}
	budgetErrAt := -1
	for i, id := range ids {
		err := sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
			{MemoryID: id, Inclusion: "essential", ExpectedRevision: 0},
		})
		if err == ErrAgentMemoryEssentialBudget {
			budgetErrAt = i
			break
		}
		if err != nil {
			t.Fatalf("set essential %d: %v", i, err)
		}
		_, usedBytes, budget, _, err := sqlStore.SelectionPage(ctx, "a1", nil, 256)
		if err != nil {
			t.Fatalf("SelectionPage: %v", err)
		}
		if usedBytes > budget {
			t.Fatalf("usedBytes %d > budget %d after %d essentials", usedBytes, budget, i+1)
		}
	}
	if budgetErrAt < 0 {
		t.Fatal("essential budget never rejected within 30 facts")
	}
	// The rejected memory stayed searchable (no partial write).
	sel, err := sqlStore.getSelection(ctx, "a1", ids[budgetErrAt])
	if err != nil || sel == nil || sel.Inclusion != "searchable" {
		t.Fatalf("rejected selection = %+v, %v, want searchable", sel, err)
	}
}

func TestAgentMemoryEssentialUpdateBudget(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	// One essential memory; growing its text past the budget via a
	// manual update is refused before the write (Bun save check).
	memory, err := sqlStore.CreateAgentMemory(ctx, "a1", "short", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: memory.ID, Inclusion: "essential", ExpectedRevision: 0},
	}); err != nil {
		t.Fatalf("set essential: %v", err)
	}
	// 500-unit text of 3-byte runes: serialized block stays well
	// under 8192 for a single memory, so fill with siblings first.
	big := memory.ID
	for i := 0; i < 16; i++ {
		text := strings.Repeat("y", 400) + fmt.Sprintf("-%02d", i)
		other, err := sqlStore.CreateAgentMemory(ctx, "a1", text, 256)
		if err != nil {
			t.Fatalf("create sibling %d: %v", i, err)
		}
		if err := sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
			{MemoryID: other.ID, Inclusion: "essential", ExpectedRevision: 0},
		}); err != nil {
			// Budget may trip while filling; the update check below
			// only needs the block near-full, so stop filling here.
			break
		}
		big = other.ID
		_ = big
	}
	// Growing the first essential memory to the 500-unit cap must
	// either succeed (block still fits) with usedBytes within
	// budget, or refuse with the budget error — never overflow.
	_, err = sqlStore.UpdateAgentMemory(ctx, "a1", memory.ID, strings.Repeat("z", 500))
	if err != nil && err != ErrAgentMemoryEssentialBudget {
		t.Fatalf("update essential err = %v, want nil or budget", err)
	}
	_, usedBytes, budget, _, err := sqlStore.SelectionPage(ctx, "a1", nil, 256)
	if err != nil {
		t.Fatalf("SelectionPage: %v", err)
	}
	if usedBytes > budget {
		t.Fatalf("usedBytes %d > budget %d after essential update", usedBytes, budget)
	}
}

func TestAgentMemoryBunRowInterop(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	// A row + selection written in the Bun DDL shape (migrations
	// 0008/0032/0060) reads back unchanged, site included.
	if _, err := db.Exec(ctx, agentMemoriesSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_agent_memories (
			 memory_id, agent_id, text, normalized_text, origin, source_turn_id,
			 created_at, updated_at, last_event_sequence, site
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"bun-memory-1", "a1", "Bun fact", "Bun fact", "automatic",
		"turn-1", "2026-12-09T00:00:00.000Z", "2026-12-09T00:00:00.000Z", 7, "github.com"); err != nil {
		t.Fatalf("insert Bun row: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO agent_memory_selections (memory_id, inclusion, user_controlled, revision)
		 VALUES (?, 'essential', 1, 3)`, "bun-memory-1"); err != nil {
		t.Fatalf("insert Bun selection: %v", err)
	}
	listed, err := sqlStore.ListAgentMemories(ctx, "a1")
	if err != nil || len(listed) != 1 || listed[0].ID != "bun-memory-1" || listed[0].Site != "github.com" ||
		listed[0].SourceTurnID == nil || *listed[0].SourceTurnID != "turn-1" {
		t.Fatalf("List = %+v, %v, want the Bun row with site", listed, err)
	}
	sel, err := sqlStore.getSelection(ctx, "a1", "bun-memory-1")
	if err != nil || sel == nil || sel.Inclusion != "essential" || !sel.UserControlled || sel.Revision != 3 {
		t.Fatalf("selection = %+v, %v, want the Bun selection", sel, err)
	}
	// And the Go save can replace it by id.
	replaced, err := sqlStore.UpdateAgentMemory(ctx, "a1", "bun-memory-1", "Edited by Go")
	if err != nil || replaced.ID != "bun-memory-1" || replaced.Text != "Edited by Go" {
		t.Fatalf("replace Bun row = %+v, %v", replaced, err)
	}
}

func TestAgentMemoryFlags(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	memory, source, found, err := sqlStore.AgentMemoryFlags(ctx, "a1")
	if err != nil || !found || memory != nil || source != nil {
		t.Fatalf("flags = %v, %v, found=%v, %v, want defaults found", memory, source, found, err)
	}
	if choice := AgentMemoryChoiceOf(memory, source); choice != "openbot" {
		t.Fatalf("choice = %q, want openbot", choice)
	}
	off := false
	if err := sqlStore.SetAgentMemoryFlags(ctx, "a1", &off, nil, true); err != nil {
		t.Fatalf("SetFlags off: %v", err)
	}
	memory, source, _, _ = sqlStore.AgentMemoryFlags(ctx, "a1")
	if AgentMemoryChoiceOf(memory, source) != "off" {
		t.Fatalf("choice after off = %q, want off", AgentMemoryChoiceOf(memory, source))
	}
	// Clearing the source deletes the key (never a JSON null).
	rows, err := db.Query(ctx, "SELECT agent_json FROM projection_agents WHERE agent_id = 'a1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("agent row: %v %v", rows, err)
	}
	var agent map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rowString(rows[0], "agent_json")), &agent); err != nil {
		t.Fatalf("agent_json parse: %v", err)
	}
	if _, present := agent["memorySource"]; present {
		t.Fatal("memorySource key present after clear, want deleted")
	}
	if string(agent["memory"]) != "false" {
		t.Fatalf("memory = %s, want false", agent["memory"])
	}
	// An app source flips the choice even with memory=true.
	on := true
	src := &AgentMemorySource{App: "hindsight", MCPServerID: "memory-hindsight-a1"}
	if err := sqlStore.SetAgentMemoryFlags(ctx, "a1", &on, src, false); err != nil {
		t.Fatalf("SetFlags source: %v", err)
	}
	memory, source, _, _ = sqlStore.AgentMemoryFlags(ctx, "a1")
	if AgentMemoryChoiceOf(memory, source) != "hindsight" {
		t.Fatalf("choice = %q, want hindsight", AgentMemoryChoiceOf(memory, source))
	}
	// Unknown agent: not found on read, ErrAgentNotFound on write.
	if _, _, found, err := sqlStore.AgentMemoryFlags(ctx, "ghost"); err != nil || found {
		t.Fatalf("ghost flags found=%v err=%v, want false/nil", found, err)
	}
	if err := sqlStore.SetAgentMemoryFlags(ctx, "ghost", &on, nil, true); err != ErrAgentNotFound {
		t.Fatalf("SetFlags ghost err = %v, want ErrAgentNotFound", err)
	}
}

func TestAgentMemoryPersistenceReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, stmt := range strings.Split(sqlStoreSchema, ";") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			if _, err := db.Exec(ctx, stmt); err != nil {
				t.Fatalf("schema: %v", err)
			}
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents
		(agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th1', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a1"}', 1)`); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	sqlStore := NewSQLStore(db)
	saved, err := sqlStore.CreateAgentMemory(ctx, "a1", "Survives restart", 256)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{
		{MemoryID: saved.ID, Inclusion: "essential", ExpectedRevision: 0},
	}); err != nil {
		t.Fatalf("set essential: %v", err)
	}
	off := false
	if err := sqlStore.SetAgentMemoryFlags(ctx, "a1", &off, nil, true); err != nil {
		t.Fatalf("SetFlags: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	sqlStore2 := NewSQLStore(reopened)
	listed, err := sqlStore2.ListAgentMemories(ctx, "a1")
	if err != nil || len(listed) != 1 || listed[0].ID != saved.ID || listed[0].Text != "Survives restart" {
		t.Fatalf("List after reopen = %+v, %v, want the saved memory", listed, err)
	}
	sel, err := sqlStore2.getSelection(ctx, "a1", saved.ID)
	if err != nil || sel == nil || sel.Inclusion != "essential" || !sel.UserControlled {
		t.Fatalf("selection after reopen = %+v, %v, want essential UC", sel, err)
	}
	memory, _, found, err := sqlStore2.AgentMemoryFlags(ctx, "a1")
	if err != nil || !found || memory == nil || *memory {
		t.Fatalf("flags after reopen = %v found=%v %v, want memory=false", memory, found, err)
	}
}

func TestEssentialMemoryBytesSerializesLikeBun(t *testing.T) {
	// The block for one short memory:
	// <agent_memories count="1">\n[{"id":"m1","text":"hi","origin":"manual"}]\n</agent_memories>
	memories := []AgentMemory{{ID: "m1", Text: "hi", Origin: "manual"}}
	want := len("<agent_memories count=\"1\">\n[{\"id\":\"m1\",\"text\":\"hi\",\"origin\":\"manual\"}]\n</agent_memories>")
	if got := essentialMemoryBytes(memories); got != want {
		t.Fatalf("bytes = %d, want %d", got, want)
	}
	// Site rides along when present, and < is not escaped (JS lengths).
	withSite := []AgentMemory{{ID: "m1", Text: "a<b", Origin: "automatic", Site: "github.com"}}
	wantSite := len("<agent_memories count=\"1\">\n[{\"id\":\"m1\",\"text\":\"a<b\",\"origin\":\"automatic\",\"site\":\"github.com\"}]\n</agent_memories>")
	if got := essentialMemoryBytes(withSite); got != wantSite {
		t.Fatalf("site bytes = %d, want %d", got, wantSite)
	}
}
