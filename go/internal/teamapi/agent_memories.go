// Agent memories: the durable facts one agent keeps about its user
// (projection_agent_memories + agent_memory_selections), mirroring the
// Bun AgentMemoryStore (src/backend/agent-memory-store.ts over
// src/backend/memory-store.ts, fork pin 5221b9a222). This is a
// DIFFERENT store from the connectors' messaging memories
// (projection_messaging_memories, messaging_memories.go): agent
// memories are per-agent (agent_id), carry an essential/searchable
// selection with an 8 KiB context budget, and are served to the app
// by the routes in agent_memories_routes.go.
//
// Persistence mirrors the Bun DDL (migrations 0008 baseline +
// 0032-agent-memory-selection + 0060-agent-memory-site) minus the
// REFERENCES clause, like the messaging-memories mirror: a
// Bun-written database already has the tables (CREATE TABLE IF NOT
// EXISTS never recreates them), and deletes clean the selection rows
// explicitly instead of relying on the FK cascade. last_event_sequence
// is always 0 (the Go host has no orchestration event log, the same
// divergence as messaging_memories.go).
//
// Bun maintains a FTS5 shadow (agent_memory_search) and the
// selection revision bump with triggers (0032). On a Bun-written
// database those triggers still fire for Go writes, so the FTS stays
// current; on a Go-created database they do not exist and this store
// bumps revisions explicitly (detected via sqlite_master). The FTS
// is never written directly: memory search is a turn-lane tool
// surface, not part of this lane.
package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

// Agent memory bounds, mirroring the Bun wire limits: INPUT_LIMITS
// (packages/contracts/src/input-limits.ts) and the agent-memories-v1
// contract. Text and identifiers are counted in UTF-16 code units
// (JS .length), never bytes or runes.
const (
	// AgentMemoryTextMax is INPUT_LIMITS.agentMemoryText: one saved
	// fact is at most 500 UTF-16 units after trimming.
	AgentMemoryTextMax = 500
	// AgentMemoryIdentifierMax is INPUT_LIMITS.identifier: agent and
	// memory ids on the wire are at most 128 UTF-16 units.
	AgentMemoryIdentifierMax = 128
	// AgentMemoryPageSize is AGENT_MEMORIES_PAGE_SIZE (agent-memories-v1).
	AgentMemoryPageSize = 256
	// AgentMemoryInclusionBatchSize is
	// AGENT_MEMORY_INCLUSION_BATCH_SIZE: one inclusion request carries
	// at most 25 changes.
	AgentMemoryInclusionBatchSize = 25
	// AgentMemoryContextBudgetBytes is
	// AGENT_MEMORY_CONTEXT_BUDGET_BYTES (agent-memory-context.ts):
	// the essential memories serialize into at most this many bytes.
	AgentMemoryContextBudgetBytes = 8192
	// DefaultAgentMemoryLimit is DEFAULT_AGENT_MEMORY_LIMIT.
	DefaultAgentMemoryLimit = 256
)

// AgentMemoryLimits are AGENT_MEMORY_LIMITS: INPUT_LIMITS.agentMemories
// (64), 128, 256, 512.
var AgentMemoryLimits = []int{64, 128, 256, 512}

// MemoryReviewIntervals are MEMORY_REVIEW_INTERVALS.
var MemoryReviewIntervals = []int{0, 10, 20, 40}

// DefaultMemoryReviewInterval is DEFAULT_MEMORY_REVIEW_INTERVAL.
const DefaultMemoryReviewInterval = 20

// IsAgentMemoryLimit reports whether limit is an accepted
// agent-memory-limit choice (isAgentMemoryLimit).
func IsAgentMemoryLimit(limit int) bool {
	for _, choice := range AgentMemoryLimits {
		if choice == limit {
			return true
		}
	}
	return false
}

// IsMemoryReviewInterval reports whether interval is an accepted
// memory-review interval choice (isMemoryReviewInterval).
func IsMemoryReviewInterval(interval int) bool {
	for _, choice := range MemoryReviewIntervals {
		if choice == interval {
			return true
		}
	}
	return false
}

// The Bun verbatim error texts (packages/i18n/src/messages/en/error):
// error.backend.memoryGone / memoryTextRequired / memoryTextTooLong /
// memorySelectionConflict / memoryEssentialBudget /
// memorySelectionUserControlled / agentMemoryLimit.
var (
	ErrAgentMemoryGone              = errors.New("This memory no longer exists.")
	ErrAgentMemoryTextRequired      = errors.New("Memory text is required.")
	ErrAgentMemoryTextTooLong       = errors.New("Memory text is too long.")
	ErrAgentMemorySelectionConflict = errors.New("The memory changed. Reload it and try again.")
	ErrAgentMemoryEssentialBudget   = errors.New("The essential memories exceed the prompt limit. Set an entry to search when needed, then try again.")
	ErrAgentMemoryUserControlled    = errors.New("The user controls this memory selection. Keep the user's choice.")
)

// agentMemoryLimitError is the typed limit failure so handlers can
// tell it apart from other save errors.
type agentMemoryLimitError struct{ limit int }

func (e *agentMemoryLimitError) Error() string {
	return fmt.Sprintf("An agent can have up to %d memories.", e.limit)
}

// AgentMemoryLimitError is the Bun limit text with the limit filled
// in (error.backend.agentMemoryLimit).
func AgentMemoryLimitError(limit int) error {
	return &agentMemoryLimitError{limit: limit}
}

// AgentMemory is one row of projection_agent_memories plus its owner
// (AgentMemory in ipc-agent-memories.ts). Site is "" for a memory of
// no site (the Bun NULL); the wire surfaces of this lane strip it
// (Bun releasedMemory), it only feeds the essential-byte budget.
type AgentMemory struct {
	ID           string  `json:"id"`
	AgentID      string  `json:"agentId"`
	Text         string  `json:"text"`
	Origin       string  `json:"origin"` // "automatic" | "manual"
	SourceTurnID *string `json:"sourceTurnId"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
	Site         string  `json:"-"`
}

// AgentMemorySelection is one row of agent_memory_selections
// (AgentMemorySelection in ipc-agent-memories.ts).
type AgentMemorySelection struct {
	MemoryID       string `json:"memoryId"`
	Inclusion      string `json:"inclusion"` // "essential" | "searchable"
	UserControlled bool   `json:"userControlled"`
	Revision       int    `json:"revision"`
}

// AgentMemorySelectionChange is one inclusion change
// (AgentMemorySelectionChange): the target inclusion ("essential",
// "searchable" or "automatic" = release the user's choice, keeping
// the current inclusion) and the revision it was read at.
type AgentMemorySelectionChange struct {
	MemoryID         string
	Inclusion        string
	ExpectedRevision int
}

// AgentMemorySource is the per-agent external memory app pointer
// stored in agent_json (AgentMemorySource in
// ipc-agent-memory-source.ts).
type AgentMemorySource struct {
	App         string `json:"app"`
	MCPServerID string `json:"mcpServerId"`
}

// Agent memory choices (AGENT_MEMORY_CHOICES).
const (
	AgentMemoryChoiceOpenBot   = "openbot"
	AgentMemoryChoiceOff       = "off"
	AgentMemoryChoiceHindsight = "hindsight"
	AgentMemoryChoiceMem0      = "mem0"
)

// AgentMemoryAppNames are AGENT_MEMORY_APP_NAMES.
var AgentMemoryAppNames = map[string]string{
	AgentMemoryChoiceHindsight: "Hindsight",
	AgentMemoryChoiceMem0:      "Mem0",
}

// IsAgentMemoryApp reports whether choice is an external memory app.
func IsAgentMemoryApp(choice string) bool {
	return choice == AgentMemoryChoiceHindsight || choice == AgentMemoryChoiceMem0
}

// IsAgentMemoryChoice reports whether choice is a known memory choice.
func IsAgentMemoryChoice(choice string) bool {
	switch choice {
	case AgentMemoryChoiceOpenBot, AgentMemoryChoiceOff,
		AgentMemoryChoiceHindsight, AgentMemoryChoiceMem0:
		return true
	}
	return false
}

// AgentMemoryChoiceOf derives the memory choice from the agent flags
// (agentMemoryChoice): memory=false is "off", else the external
// app, else "openbot".
func AgentMemoryChoiceOf(memory *bool, source *AgentMemorySource) string {
	if memory != nil && !*memory {
		return AgentMemoryChoiceOff
	}
	if source != nil {
		return source.App
	}
	return AgentMemoryChoiceOpenBot
}

const agentMemoriesSchema = `CREATE TABLE IF NOT EXISTS projection_agent_memories (
	memory_id TEXT PRIMARY KEY,
	agent_id TEXT NOT NULL,
	text TEXT NOT NULL,
	normalized_text TEXT NOT NULL,
	origin TEXT NOT NULL CHECK(origin IN ('automatic', 'manual')),
	source_turn_id TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	last_event_sequence INTEGER NOT NULL DEFAULT 0,
	site TEXT CHECK(site IS NULL OR length(site) BETWEEN 1 AND 253),
	UNIQUE(agent_id, normalized_text)
);
CREATE INDEX IF NOT EXISTS agent_memories_agent
	ON projection_agent_memories(agent_id, updated_at DESC, memory_id);
CREATE INDEX IF NOT EXISTS agent_memories_site
	ON projection_agent_memories(agent_id, site) WHERE site IS NOT NULL;
CREATE TABLE IF NOT EXISTS agent_memory_selections (
	memory_id TEXT PRIMARY KEY,
	inclusion TEXT NOT NULL DEFAULT 'searchable' CHECK(inclusion IN ('essential', 'searchable')),
	user_controlled INTEGER NOT NULL DEFAULT 0 CHECK(user_controlled IN (0, 1)),
	revision INTEGER NOT NULL DEFAULT 0 CHECK(revision >= 0)
)`

// agentMemoryColumns is the SELECT column list with the optional site
// column (migration 0060): a pre-0060 Bun database has no site column
// yet, and reading it would fail.
func (s *SQLStore) agentMemoryColumns(ctx context.Context) string {
	cols := "memory_id, agent_id, text, normalized_text, origin, source_turn_id, created_at, updated_at"
	if s.agentMemoriesSitePresent(ctx) {
		cols += ", site"
	}
	return cols
}

func (s *SQLStore) agentMemoriesSitePresent(ctx context.Context) bool {
	rows, err := s.db.Query(ctx, "PRAGMA table_info(projection_agent_memories)")
	if err != nil {
		return false
	}
	for _, row := range rows {
		if rowString(row, "name") == "site" {
			return true
		}
	}
	return false
}

// agentMemoryTriggersPresent reports whether the Bun 0032 triggers
// exist (a Bun-written database). When they do, an UPDATE of the
// memories table already bumps the selection revision and maintains
// the FTS; bumping again here would double-count.
func (s *SQLStore) agentMemoryTriggersPresent(ctx context.Context) bool {
	rows, err := s.db.Query(ctx,
		"SELECT name FROM sqlite_master WHERE type = 'trigger' AND name = 'agent_memory_update'")
	return err == nil && len(rows) > 0
}

// ensureAgentMemorySchema creates the tables when missing (a fresh
// Go database) and adds the site column to a pre-0060 Bun table.
// CREATE TABLE IF NOT EXISTS never touches a Bun-written table.
func (s *SQLStore) ensureAgentMemorySchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, agentMemoriesSchema); err != nil {
		return err
	}
	if !s.agentMemoriesSitePresent(ctx) {
		if _, err := s.db.Exec(ctx,
			"ALTER TABLE projection_agent_memories ADD COLUMN site TEXT CHECK(site IS NULL OR length(site) BETWEEN 1 AND 253)"); err != nil {
			return err
		}
	}
	return nil
}

func decodeAgentMemory(row map[string]any) AgentMemory {
	memory := AgentMemory{
		ID:        rowString(row, "memory_id"),
		AgentID:   rowString(row, "agent_id"),
		Text:      rowString(row, "text"),
		Origin:    rowString(row, "origin"),
		CreatedAt: rowString(row, "created_at"),
		UpdatedAt: rowString(row, "updated_at"),
		Site:      rowString(row, "site"),
	}
	if turnID := rowString(row, "source_turn_id"); turnID != "" {
		memory.SourceTurnID = &turnID
	}
	// normalized_text is the duplicate key only; normalizeMemoryText
	// is the identity in Bun, so it equals Text after trimming.
	return memory
}

// AgentMemoryStoreIface is the agent-memories surface the routes
// need. *SQLStore implements it over SQLite; tests may fake it.
type AgentMemoryStoreIface interface {
	ListAgentMemories(ctx context.Context, agentID string) ([]AgentMemory, error)
	ListAgentMemoriesPage(ctx context.Context, agentID string, after *string, limit int) ([]AgentMemory, bool, error)
	CreateAgentMemory(ctx context.Context, agentID, text string, limit int) (AgentMemory, error)
	UpdateAgentMemory(ctx context.Context, agentID, memoryID, text string) (AgentMemory, error)
	DeleteAgentMemory(ctx context.Context, agentID, memoryID string) (bool, error)
	ClearAgentMemories(ctx context.Context, agentID string) (int, error)
	SelectionPage(ctx context.Context, agentID string, after *string, limit int) ([]AgentMemorySelection, int, int, bool, error)
	SetAgentMemoryInclusions(ctx context.Context, agentID string, changes []AgentMemorySelectionChange) error
	AgentMemoryFlags(ctx context.Context, agentID string) (memory *bool, source *AgentMemorySource, found bool, err error)
	SetAgentMemoryFlags(ctx context.Context, agentID string, memory *bool, source *AgentMemorySource, clearSource bool) error
}

var _ AgentMemoryStoreIface = (*SQLStore)(nil)

// validateAgentMemoryText is Bun validateMemoryText: trim, non-empty,
// at most 500 UTF-16 units.
func validateAgentMemoryText(value string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", ErrAgentMemoryTextRequired
	}
	if len(utf16.Encode([]rune(text))) > AgentMemoryTextMax {
		return "", ErrAgentMemoryTextTooLong
	}
	return text, nil
}

// essentialMemoryBytes mirrors essentialMemoryBytes in
// agent-memory-context.ts: the byte length (UTF-8) of the serialized
// `<agent_memories count="N">\n[entries]\n</agent_memories>` block,
// entries carrying id/text/origin and site when present, in that key
// order. HTML escaping is off so `<` in a memory counts like JS.
func essentialMemoryBytes(memories []AgentMemory) int {
	type entry struct {
		ID     string `json:"id"`
		Text   string `json:"text"`
		Origin string `json:"origin"`
		Site   string `json:"site,omitempty"`
	}
	entries := make([]entry, 0, len(memories))
	for _, memory := range memories {
		entries = append(entries, entry{
			ID: memory.ID, Text: memory.Text, Origin: memory.Origin, Site: memory.Site,
		})
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(entries); err != nil {
		return 0
	}
	encoded := bytes.TrimRight(buf.Bytes(), "\n")
	block := fmt.Sprintf("<agent_memories count=\"%d\">\n%s\n</agent_memories>", len(entries), encoded)
	return len(block)
}

// --- reads -------------------------------------------------------------------

func (s *SQLStore) agentMemoryByID(ctx context.Context, agentID, memoryID string) (*AgentMemory, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+s.agentMemoryColumns(ctx)+` FROM projection_agent_memories
		 WHERE agent_id = ? AND memory_id = ?`,
		agentID, memoryID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	memory := decodeAgentMemory(rows[0])
	return &memory, nil
}

func (s *SQLStore) agentMemoryByNormalizedText(ctx context.Context, agentID, normalizedText string) (*AgentMemory, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+s.agentMemoryColumns(ctx)+` FROM projection_agent_memories
		 WHERE agent_id = ? AND normalized_text = ?`,
		agentID, normalizedText)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	memory := decodeAgentMemory(rows[0])
	return &memory, nil
}

func (s *SQLStore) countAgentMemories(ctx context.Context, agentID string) (int, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return 0, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT COUNT(*) AS n FROM projection_agent_memories WHERE agent_id = ?", agentID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rowInt(rows[0], "n")), nil
}

// ListAgentMemories returns the agent's memories newest first (Bun
// MemoryStore.list: ORDER BY updated_at DESC, memory_id). A missing
// table reads as no memories. The result is never nil.
func (s *SQLStore) ListAgentMemories(ctx context.Context, agentID string) ([]AgentMemory, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return []AgentMemory{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+s.agentMemoryColumns(ctx)+` FROM projection_agent_memories
		 WHERE agent_id = ? ORDER BY updated_at DESC, memory_id`,
		agentID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentMemory, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeAgentMemory(row))
	}
	return out, nil
}

// ListAgentMemoriesPage returns one page ordered by memory_id ASC
// (the agent-memories page route re-sorts the Bun list by id), the
// rows strictly after the cursor id. hasMore reports whether another
// page follows.
func (s *SQLStore) ListAgentMemoriesPage(ctx context.Context, agentID string, after *string, limit int) ([]AgentMemory, bool, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return []AgentMemory{}, false, nil
	}
	query := `SELECT ` + s.agentMemoryColumns(ctx) + ` FROM projection_agent_memories WHERE agent_id = ?`
	args := []any{agentID}
	if after != nil {
		query += " AND memory_id > ?"
		args = append(args, *after)
	}
	query += " ORDER BY memory_id ASC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	out := make([]AgentMemory, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeAgentMemory(row))
	}
	return out, hasMore, nil
}

// --- selections ---------------------------------------------------------------

func decodeAgentMemorySelection(row map[string]any) AgentMemorySelection {
	return AgentMemorySelection{
		MemoryID:       rowString(row, "memory_id"),
		Inclusion:      rowString(row, "inclusion"),
		UserControlled: rowInt(row, "user_controlled") == 1,
		Revision:       int(rowInt(row, "revision")),
	}
}

func (s *SQLStore) listSelections(ctx context.Context, agentID string) ([]AgentMemorySelection, error) {
	if !s.tableExists(ctx, "agent_memory_selections") || !s.tableExists(ctx, "projection_agent_memories") {
		return []AgentMemorySelection{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT s.memory_id, s.inclusion, s.user_controlled, s.revision
		 FROM agent_memory_selections s
		 JOIN projection_agent_memories m ON m.memory_id = s.memory_id
		 WHERE m.agent_id = ? ORDER BY s.memory_id`, agentID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentMemorySelection, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeAgentMemorySelection(row))
	}
	return out, nil
}

func (s *SQLStore) getSelection(ctx context.Context, agentID, memoryID string) (*AgentMemorySelection, error) {
	selections, err := s.listSelections(ctx, agentID)
	if err != nil {
		return nil, err
	}
	for i := range selections {
		if selections[i].MemoryID == memoryID {
			return &selections[i], nil
		}
	}
	return nil, nil
}

// ensureAgentSelections backfills a selection row (searchable,
// not user-controlled, revision 0 — the Bun trigger default) for
// every memory that lacks one. When the selections table itself was
// just created it then runs the greedy initializer (migration
// 0032): manual memories first, then newest, essential while the
// byte budget holds. Steady-state backfill never re-runs the greedy
// pass, which would flip non-user-controlled inclusions.
func (s *SQLStore) ensureAgentSelections(ctx context.Context, agentID string) error {
	tableExisted := s.tableExists(ctx, "agent_memory_selections")
	if err := s.ensureAgentMemorySchema(ctx); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx,
		`INSERT OR IGNORE INTO agent_memory_selections (memory_id)
		 SELECT memory_id FROM projection_agent_memories WHERE agent_id = ?`, agentID); err != nil {
		return err
	}
	if !tableExisted {
		// The selections table was just created (a pre-0032 database
		// opened by this host): run the greedy initializer once,
		// like migration 0032 does for every agent it finds.
		return s.initializeAgentSelections(ctx, agentID)
	}
	return nil
}

// initializeAgentSelections is the greedy initializer of migration
// 0032 (initializeAgentMemorySelection): user-controlled essential
// entries seed the selection; every other memory becomes essential
// while the serialized budget holds, in manual-first, newest-first
// order. It runs once when the selections table is first created
// for an agent with pre-existing memories.
func (s *SQLStore) initializeAgentSelections(ctx context.Context, agentID string) error {
	memories, err := s.ListAgentMemories(ctx, agentID)
	if err != nil {
		return err
	}
	// ORDER BY origin manual first, updated_at DESC, memory_id.
	ordered := make([]AgentMemory, 0, len(memories))
	manual := make([]AgentMemory, 0)
	automatic := make([]AgentMemory, 0)
	for _, memory := range memories {
		if memory.Origin == "manual" {
			manual = append(manual, memory)
		} else {
			automatic = append(automatic, memory)
		}
	}
	ordered = append(ordered, manual...)
	ordered = append(ordered, automatic...)
	// ListAgentMemories is already updated_at DESC, memory_id ASC
	// within each origin partition, matching the Bun order.
	selections, err := s.listSelections(ctx, agentID)
	if err != nil {
		return err
	}
	byID := make(map[string]AgentMemorySelection, len(selections))
	for _, selection := range selections {
		byID[selection.MemoryID] = selection
	}
	selected := make([]AgentMemory, 0)
	for _, memory := range ordered {
		if sel, ok := byID[memory.ID]; ok && sel.UserControlled && sel.Inclusion == "essential" {
			selected = append(selected, memory)
		}
	}
	for _, memory := range ordered {
		if sel, ok := byID[memory.ID]; ok && sel.UserControlled {
			continue
		}
		inclusion := "searchable"
		if essentialMemoryBytes(append(append([]AgentMemory{}, selected...), memory)) <= AgentMemoryContextBudgetBytes {
			inclusion = "essential"
			selected = append(selected, memory)
		}
		if _, err := s.db.Exec(ctx,
			`UPDATE agent_memory_selections SET inclusion = ?, revision = revision + 1
			 WHERE memory_id = ? AND user_controlled = 0`, inclusion, memory.ID); err != nil {
			return err
		}
	}
	return nil
}

// selectionTotals computes usedBytes for the essential subset.
func (s *SQLStore) selectionTotals(ctx context.Context, agentID string, selections []AgentMemorySelection) (int, error) {
	essential := make(map[string]bool)
	for _, selection := range selections {
		if selection.Inclusion == "essential" {
			essential[selection.MemoryID] = true
		}
	}
	if len(essential) == 0 {
		// Bun still serializes the empty block; its byte length is
		// the usedBytes of an agent with nothing essential.
		return essentialMemoryBytes([]AgentMemory{}), nil
	}
	memories, err := s.ListAgentMemories(ctx, agentID)
	if err != nil {
		return 0, err
	}
	picked := make([]AgentMemory, 0, len(essential))
	for _, memory := range memories {
		if essential[memory.ID] {
			picked = append(picked, memory)
		}
	}
	return essentialMemoryBytes(picked), nil
}

// SelectionPage returns one page of selections ordered by memory_id
// plus the budget totals (the selection route answer).
func (s *SQLStore) SelectionPage(ctx context.Context, agentID string, after *string, limit int) ([]AgentMemorySelection, int, int, bool, error) {
	if err := s.ensureAgentSelections(ctx, agentID); err != nil {
		return nil, 0, 0, false, err
	}
	selections, err := s.listSelections(ctx, agentID)
	if err != nil {
		return nil, 0, 0, false, err
	}
	usedBytes, err := s.selectionTotals(ctx, agentID, selections)
	if err != nil {
		return nil, 0, 0, false, err
	}
	page := make([]AgentMemorySelection, 0, limit)
	hasMore := false
	for _, selection := range selections {
		if after != nil && selection.MemoryID <= *after {
			continue
		}
		if len(page) >= limit {
			hasMore = true
			break
		}
		page = append(page, selection)
	}
	return page, usedBytes, AgentMemoryContextBudgetBytes, hasMore, nil
}

// SetAgentMemoryInclusions applies user inclusion changes (Bun
// setInclusions with actor "user"): every change must name a known
// memory at its current revision, duplicates conflict, "automatic"
// releases the user choice keeping the inclusion, and the resulting
// essential set must fit the byte budget. Nothing is written when a
// change conflicts or the budget would break (the Bun transaction
// semantics).
func (s *SQLStore) SetAgentMemoryInclusions(ctx context.Context, agentID string, changes []AgentMemorySelectionChange) error {
	if len(changes) > AgentMemoryInclusionBatchSize {
		return ErrAgentMemorySelectionConflict
	}
	if err := s.ensureAgentSelections(ctx, agentID); err != nil {
		return err
	}
	current, err := s.listSelections(ctx, agentID)
	if err != nil {
		return err
	}
	byID := make(map[string]AgentMemorySelection, len(current))
	for _, selection := range current {
		byID[selection.MemoryID] = selection
	}
	seen := make(map[string]bool, len(changes))
	updates := make([]AgentMemorySelection, 0, len(changes))
	for _, change := range changes {
		existing, ok := byID[change.MemoryID]
		if !ok || existing.Revision != change.ExpectedRevision || seen[change.MemoryID] {
			return ErrAgentMemorySelectionConflict
		}
		seen[change.MemoryID] = true
		inclusion := change.Inclusion
		if inclusion == "automatic" {
			inclusion = existing.Inclusion
		}
		updates = append(updates, AgentMemorySelection{
			MemoryID:       change.MemoryID,
			Inclusion:      inclusion,
			UserControlled: change.Inclusion != "automatic",
			Revision:       existing.Revision + 1,
		})
	}
	updated := make(map[string]AgentMemorySelection, len(updates))
	for _, update := range updates {
		updated[update.MemoryID] = update
	}
	essentialIDs := make(map[string]bool)
	for _, selection := range current {
		effective := updated[selection.MemoryID]
		if effective.MemoryID == "" {
			effective = selection
		}
		if effective.Inclusion == "essential" {
			essentialIDs[effective.MemoryID] = true
		}
	}
	memories, err := s.ListAgentMemories(ctx, agentID)
	if err != nil {
		return err
	}
	picked := make([]AgentMemory, 0, len(essentialIDs))
	for _, memory := range memories {
		if essentialIDs[memory.ID] {
			picked = append(picked, memory)
		}
	}
	if essentialMemoryBytes(picked) > AgentMemoryContextBudgetBytes {
		return ErrAgentMemoryEssentialBudget
	}
	for _, update := range updates {
		if _, err := s.db.Exec(ctx,
			`UPDATE agent_memory_selections
			 SET inclusion = ?, user_controlled = ?, revision = ?
			 WHERE memory_id = ?`,
			update.Inclusion, boolToInt(update.UserControlled), update.Revision, update.MemoryID); err != nil {
			return err
		}
	}
	return nil
}

// --- writes -------------------------------------------------------------------

type agentMemorySave struct {
	MemoryID     *string
	Text         string
	Origin       string
	SourceTurnID *string
	Site         *string // nil: keep the previous site (or none)
	Limit        int
	Uncapped     bool
}

type selectionMerge struct {
	Inclusion      string
	UserControlled bool
}

// mergedSelection mirrors #mergedSelection in agent-memory-store.ts.
func (s *SQLStore) mergedSelection(ctx context.Context, agentID, sourceID, targetID string) (*selectionMerge, error) {
	source, err := s.getSelection(ctx, agentID, sourceID)
	if err != nil {
		return nil, err
	}
	target, err := s.getSelection(ctx, agentID, targetID)
	if err != nil {
		return nil, err
	}
	if source == nil || target == nil {
		return nil, ErrAgentMemoryGone
	}
	if source.UserControlled && target.UserControlled && source.Inclusion != target.Inclusion {
		return nil, ErrAgentMemorySelectionConflict
	}
	if target.UserControlled {
		return &selectionMerge{Inclusion: target.Inclusion, UserControlled: true}, nil
	}
	if source.UserControlled {
		return &selectionMerge{Inclusion: source.Inclusion, UserControlled: true}, nil
	}
	inclusion := target.Inclusion
	if source.Inclusion == "essential" {
		inclusion = "essential"
	}
	return &selectionMerge{Inclusion: inclusion, UserControlled: false}, nil
}

// deleteAgentMemoryRow removes one memory and its selection row
// (the Bun cascade removes the selection; Go deletes it explicitly,
// which is a no-op when the cascade already fired).
func (s *SQLStore) deleteAgentMemoryRow(ctx context.Context, agentID, memoryID string) error {
	if _, err := s.db.Exec(ctx,
		"DELETE FROM projection_agent_memories WHERE agent_id = ? AND memory_id = ?",
		agentID, memoryID); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		"DELETE FROM agent_memory_selections WHERE memory_id = ?", memoryID)
	return err
}

// saveAgentMemory is the Bun AgentMemoryStore.save over
// MemoryStore.save for the manual surfaces of this lane.
func (s *SQLStore) saveAgentMemory(ctx context.Context, agentID string, in agentMemorySave) (AgentMemory, error) {
	if err := s.ensureAgentMemorySchema(ctx); err != nil {
		return AgentMemory{}, err
	}
	text, err := validateAgentMemoryText(in.Text)
	if err != nil {
		return AgentMemory{}, err
	}
	if err := s.ensureAgentSelections(ctx, agentID); err != nil {
		return AgentMemory{}, err
	}
	duplicate, err := s.agentMemoryByNormalizedText(ctx, agentID, text)
	if err != nil {
		return AgentMemory{}, err
	}
	var merged *selectionMerge
	if in.MemoryID != nil && duplicate != nil && duplicate.ID != *in.MemoryID {
		merged, err = s.mergedSelection(ctx, agentID, *in.MemoryID, duplicate.ID)
		if err != nil {
			return AgentMemory{}, err
		}
	}
	// Essential-update budget precheck (AgentMemoryStore.save): when
	// the edited memory is essential and no duplicate merges, the
	// proposed essential block must stay within budget.
	if merged == nil && in.MemoryID != nil {
		current, err := s.getSelection(ctx, agentID, *in.MemoryID)
		if err != nil {
			return AgentMemory{}, err
		}
		if current != nil && current.Inclusion == "essential" {
			selections, err := s.listSelections(ctx, agentID)
			if err != nil {
				return AgentMemory{}, err
			}
			essentialIDs := make(map[string]bool)
			for _, selection := range selections {
				if selection.Inclusion == "essential" {
					essentialIDs[selection.MemoryID] = true
				}
			}
			memories, err := s.ListAgentMemories(ctx, agentID)
			if err != nil {
				return AgentMemory{}, err
			}
			proposed := make([]AgentMemory, 0, len(essentialIDs))
			for _, memory := range memories {
				if !essentialIDs[memory.ID] {
					continue
				}
				if memory.ID == *in.MemoryID {
					memory = AgentMemory{
						ID: memory.ID, AgentID: memory.AgentID, Text: text,
						Origin: in.Origin, SourceTurnID: memory.SourceTurnID,
						CreatedAt: memory.CreatedAt, UpdatedAt: memory.UpdatedAt, Site: memory.Site,
					}
				}
				proposed = append(proposed, memory)
			}
			if essentialMemoryBytes(proposed) > AgentMemoryContextBudgetBytes {
				return AgentMemory{}, ErrAgentMemoryEssentialBudget
			}
		}
	}
	// Duplicate branch (MemoryStore.save): saving the text of an
	// existing fact returns that fact; a replaced id is deleted. A
	// differing site falls through to update the duplicate (the Bun
	// recursive save).
	effective := in
	effective.Text = text
	var result *AgentMemory
	if duplicate != nil && (in.MemoryID == nil || duplicate.ID != *in.MemoryID) {
		if in.MemoryID != nil {
			if err := s.deleteAgentMemoryRow(ctx, agentID, *in.MemoryID); err != nil {
				return AgentMemory{}, err
			}
		}
		if in.Site != nil && *in.Site != duplicate.Site {
			site := *in.Site
			effective = agentMemorySave{
				MemoryID: &duplicate.ID, Text: duplicate.Text, Origin: duplicate.Origin,
				SourceTurnID: duplicate.SourceTurnID, Site: &site,
				Limit: in.Limit, Uncapped: in.Uncapped,
			}
		} else {
			found := *duplicate
			result = &found
		}
	}
	if result == nil {
		var previous *AgentMemory
		if effective.MemoryID != nil {
			previous, err = s.agentMemoryByID(ctx, agentID, *effective.MemoryID)
			if err != nil {
				return AgentMemory{}, err
			}
			if previous == nil {
				return AgentMemory{}, ErrAgentMemoryGone
			}
		}
		if previous == nil && !effective.Uncapped {
			limit := effective.Limit
			if limit <= 0 {
				limit = DefaultAgentMemoryLimit
			}
			count, err := s.countAgentMemories(ctx, agentID)
			if err != nil {
				return AgentMemory{}, err
			}
			if count >= limit {
				return AgentMemory{}, AgentMemoryLimitError(limit)
			}
		}
		now := nowRFC3339Millis()
		updatedAt := now
		createdAt := now
		id := ""
		var sitePtr *string
		if previous != nil {
			id = previous.ID
			createdAt = previous.CreatedAt
			if now <= previous.UpdatedAt {
				updatedAt = agentMemoryNextUpdatedAt(previous.UpdatedAt)
			}
			if previous.Site != "" {
				siteValue := previous.Site
				sitePtr = &siteValue
			}
		} else {
			id = newUUID()
		}
		if effective.Site != nil {
			if *effective.Site == "" {
				sitePtr = nil
			} else {
				siteValue := *effective.Site
				sitePtr = &siteValue
			}
		}
		var sourceTurn any
		if effective.SourceTurnID != nil {
			sourceTurn = *effective.SourceTurnID
		}
		var siteValue any
		if sitePtr != nil {
			siteValue = *sitePtr
		}
		if _, err := s.db.Exec(ctx,
			`INSERT INTO projection_agent_memories (
				 memory_id, agent_id, text, normalized_text, origin, source_turn_id,
				 created_at, updated_at, last_event_sequence, site
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
			 ON CONFLICT(memory_id) DO UPDATE SET
				 text = excluded.text,
				 normalized_text = excluded.normalized_text,
				 origin = excluded.origin,
				 source_turn_id = excluded.source_turn_id,
				 updated_at = excluded.updated_at,
				 last_event_sequence = excluded.last_event_sequence,
				 site = excluded.site`,
			id, agentID, text, text, effective.Origin, sourceTurn,
			createdAt, updatedAt, siteValue); err != nil {
			return AgentMemory{}, err
		}
		// Selection row (the Bun insert trigger does this on a
		// Bun-written database; INSERT OR IGNORE is a no-op then).
		if _, err := s.db.Exec(ctx,
			"INSERT OR IGNORE INTO agent_memory_selections (memory_id) VALUES (?)", id); err != nil {
			return AgentMemory{}, err
		}
		// The Bun update trigger bumps the revision; do it
		// explicitly only when no trigger is present.
		if previous != nil && !s.agentMemoryTriggersPresent(ctx) {
			if _, err := s.db.Exec(ctx,
				"UPDATE agent_memory_selections SET revision = revision + 1 WHERE memory_id = ?", id); err != nil {
				return AgentMemory{}, err
			}
		}
		saved := AgentMemory{
			ID: id, AgentID: agentID, Text: text, Origin: effective.Origin,
			SourceTurnID: effective.SourceTurnID, CreatedAt: createdAt, UpdatedAt: updatedAt,
		}
		if sitePtr != nil {
			saved.Site = *sitePtr
		}
		result = &saved
	}
	if merged != nil {
		if err := s.applySelectionMerge(ctx, agentID, merged, result.ID); err != nil {
			return AgentMemory{}, err
		}
	}
	return *result, nil
}

// applySelectionMerge writes the merged selection onto the surviving
// memory (revision + 1, like the Bun UPDATE) after a budget check.
func (s *SQLStore) applySelectionMerge(ctx context.Context, agentID string, merged *selectionMerge, memoryID string) error {
	selections, err := s.listSelections(ctx, agentID)
	if err != nil {
		return err
	}
	memories, err := s.ListAgentMemories(ctx, agentID)
	if err != nil {
		return err
	}
	byID := make(map[string]AgentMemory, len(memories))
	for _, memory := range memories {
		byID[memory.ID] = memory
	}
	picked := make([]AgentMemory, 0)
	for _, selection := range selections {
		inclusion := selection.Inclusion
		if selection.MemoryID == memoryID {
			inclusion = merged.Inclusion
		}
		if inclusion == "essential" {
			if memory, ok := byID[selection.MemoryID]; ok {
				picked = append(picked, memory)
			}
		}
	}
	if essentialMemoryBytes(picked) > AgentMemoryContextBudgetBytes {
		return ErrAgentMemoryEssentialBudget
	}
	_, err = s.db.Exec(ctx,
		`UPDATE agent_memory_selections
		 SET inclusion = ?, user_controlled = ?, revision = revision + 1
		 WHERE memory_id = ?`,
		merged.Inclusion, boolToInt(merged.UserControlled), memoryID)
	return err
}

// CreateAgentMemory saves one manual memory (Bun createManual):
// origin "manual", no source turn. Saving the text of an existing
// fact returns that fact instead of a near copy; a new fact over the
// limit fails with the Bun limit text.
func (s *SQLStore) CreateAgentMemory(ctx context.Context, agentID, text string, limit int) (AgentMemory, error) {
	return s.saveAgentMemory(ctx, agentID, agentMemorySave{
		Text: text, Origin: "manual", Limit: limit,
	})
}

// UpdateAgentMemory rewrites one memory's text (Bun updateManual):
// the origin becomes "manual" and the source turn is cleared, like
// the Bun save. An unknown id is ErrAgentMemoryGone; saving the
// text of another fact deletes this one and returns the other.
func (s *SQLStore) UpdateAgentMemory(ctx context.Context, agentID, memoryID, text string) (AgentMemory, error) {
	return s.saveAgentMemory(ctx, agentID, agentMemorySave{
		MemoryID: &memoryID, Text: text, Origin: "manual",
	})
}

// DeleteAgentMemory deletes one memory (Bun MemoryStore.delete):
// true when a row was deleted. A missing table deletes nothing.
func (s *SQLStore) DeleteAgentMemory(ctx context.Context, agentID, memoryID string) (bool, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return false, nil
	}
	if err := s.ensureAgentMemorySchema(ctx); err != nil {
		return false, err
	}
	res, err := s.db.Exec(ctx,
		"DELETE FROM projection_agent_memories WHERE agent_id = ? AND memory_id = ?",
		agentID, memoryID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if _, err := s.db.Exec(ctx,
		"DELETE FROM agent_memory_selections WHERE memory_id = ?", memoryID); err != nil {
		return false, err
	}
	return true, nil
}

// ClearAgentMemories deletes every memory of the agent (Bun
// clear) and returns how many were removed.
func (s *SQLStore) ClearAgentMemories(ctx context.Context, agentID string) (int, error) {
	if !s.tableExists(ctx, "projection_agent_memories") {
		return 0, nil
	}
	if err := s.ensureAgentMemorySchema(ctx); err != nil {
		return 0, err
	}
	count, err := s.countAgentMemories(ctx, agentID)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}
	if _, err := s.db.Exec(ctx,
		`DELETE FROM agent_memory_selections WHERE memory_id IN
		 (SELECT memory_id FROM projection_agent_memories WHERE agent_id = ?)`, agentID); err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(ctx,
		"DELETE FROM projection_agent_memories WHERE agent_id = ?", agentID); err != nil {
		return 0, err
	}
	return count, nil
}

// --- agent flags (builtin memory + memory source) ------------------------------

// AgentMemoryFlags reads the agent's `memory` and `memorySource`
// fields from agent_json. found is false when the agent row does
// not exist. Malformed field values read as absent (the Bun summary
// validator would reject the whole agent; the Go host stays lenient
// per-field like the rest of the projections).
func (s *SQLStore) AgentMemoryFlags(ctx context.Context, agentID string) (memory *bool, source *AgentMemorySource, found bool, err error) {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	if len(rows) == 0 {
		return nil, nil, false, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rowString(rows[0], "agent_json")), &raw); err != nil {
		return nil, nil, true, nil
	}
	if encoded, ok := raw["memory"]; ok {
		var value bool
		if json.Unmarshal(encoded, &value) == nil {
			memory = &value
		}
	}
	if encoded, ok := raw["memorySource"]; ok && string(encoded) != "null" {
		var parsed AgentMemorySource
		if json.Unmarshal(encoded, &parsed) == nil &&
			IsAgentMemoryApp(parsed.App) && parsed.MCPServerID != "" &&
			len(utf16.Encode([]rune(parsed.MCPServerID))) <= AgentMemoryIdentifierMax {
			source = &parsed
		}
	}
	return memory, source, true, nil
}

// SetAgentMemoryFlags writes the agent flags into agent_json:
// memory nil leaves the flag unchanged; clearSource deletes the
// memorySource key (a JSON null would fail the Bun summary
// validator, which admits only absent or a valid source); a non-nil
// source sets it. An unknown agent is ErrAgentNotFound.
func (s *SQLStore) SetAgentMemoryFlags(ctx context.Context, agentID string, memory *bool, source *AgentMemorySource, clearSource bool) error {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return ErrAgentNotFound
		}
		return err
	}
	if len(rows) == 0 {
		return ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	rawJSON := rowString(rows[0], "agent_json")
	if rawJSON != "" {
		if err := json.Unmarshal([]byte(rawJSON), &agent); err != nil {
			return fmt.Errorf("teamapi: agent_json for %s is corrupt: %w", agentID, err)
		}
	}
	if len(agent) == 0 {
		if idRaw, err := json.Marshal(agentID); err == nil {
			agent["id"] = idRaw
		}
	}
	if memory != nil {
		encoded, err := json.Marshal(*memory)
		if err != nil {
			return err
		}
		agent["memory"] = encoded
	}
	if clearSource {
		delete(agent, "memorySource")
	} else if source != nil {
		encoded, err := json.Marshal(source)
		if err != nil {
			return err
		}
		agent["memorySource"] = encoded
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET agent_json = ?, updated_at = ? WHERE agent_id = ?",
		string(encoded), nowRFC3339Millis(), agentID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrAgentNotFound
	}
	return nil
}

// agentMemoryNextUpdatedAt is the monotonic updatedAt rule for an
// updated memory (Bun: previous + 1ms when now <= previous), in the
// millisecond RFC3339 format this store writes.
func agentMemoryNextUpdatedAt(previousUpdatedAt string) string {
	previous, err := time.Parse("2006-01-02T15:04:05.000Z", previousUpdatedAt)
	if err != nil {
		return nowRFC3339Millis()
	}
	return previous.Add(time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
}
