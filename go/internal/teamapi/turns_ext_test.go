package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Hermetic tests for turns_ext.go (lane turns2): wire builders and
// the peer gate, the announcement batch, the strict task resolver
// and the recap reader over a real temp SQLite. No network, no
// real userData.

func turnsExtAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func TestTurnsExtRoutineThreadTurnWire(t *testing.T) {
	tests := []struct {
		name    string
		routine bool
		quiet   bool
		want    bool
	}{
		{name: "routine non-quiet announces", routine: true, quiet: false, want: true},
		{name: "routine quiet stays silent", routine: true, quiet: true, want: false},
		{name: "non-routine stays silent", routine: false, quiet: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TurnsExtShouldEmitRoutineThreadTurn(tt.routine, tt.quiet); got != tt.want {
				t.Fatalf("ShouldEmit(routine=%v, quiet=%v) = %v, want %v", tt.routine, tt.quiet, got, tt.want)
			}
		})
	}
	input := RoutExtThreadTurnInput{AgentID: "a1", ThreadID: "th1", TurnID: "tu1", Status: "completed", Origin: "routine", Routine: true}
	wire, ok := TurnsExtRoutineThreadTurnWire(input, "task-1")
	if !ok {
		t.Fatal("routine wire dropped")
	}
	if wire["type"] != "routine-thread-turn-completed" || wire["agentId"] != "a1" ||
		wire["threadId"] != "th1" || wire["taskId"] != "task-1" || wire["turnId"] != "tu1" ||
		wire["status"] != "completed" || wire["origin"] != "routine" {
		t.Fatalf("wire = %+v", wire)
	}
	// The pin codec round-trips through the rout_ext decoder.
	encoded := turnsExtMustJSON(t, wire)
	decoded, err := DecodeRoutExtRoutineThreadTurnEvent(encoded)
	if err != nil || decoded == nil || decoded.TaskID != "task-1" {
		t.Fatalf("round-trip decode = %+v err=%v", decoded, err)
	}
	// Non-routine and invalid task ids drop the projection.
	input.Routine = false
	if _, ok := TurnsExtRoutineThreadTurnWire(input, "task-1"); ok {
		t.Fatal("non-routine wire built")
	}
	input.Routine = true
	if _, ok := TurnsExtRoutineThreadTurnWire(input, "tttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttt"); ok {
		t.Fatal("invalid task id built a wire")
	}
	if _, ok := TurnsExtRoutineThreadTurnWire(input, ""); ok {
		t.Fatal("empty task id built a wire")
	}
	// An origin outside the codec enum is omitted, not fatal.
	input.Origin = "bogus"
	wire, ok = TurnsExtRoutineThreadTurnWire(input, "task-1")
	if !ok {
		t.Fatal("bogus-origin wire dropped")
	}
	if _, present := wire["origin"]; present {
		t.Fatalf("bogus origin survived: %+v", wire)
	}
}

func turnsExtMustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return encoded
}

func TestTurnsExtModelSwitchErrorWire(t *testing.T) {
	wire, ok := TurnsExtModelSwitchErrorWire("a1", "model-1", "provider exploded")
	if !ok {
		t.Fatal("valid wire dropped")
	}
	if wire["type"] != "model-switch-error" || wire["agentId"] != "a1" ||
		wire["model"] != "model-1" || wire["reason"] != "provider exploded" {
		t.Fatalf("wire = %+v", wire)
	}
	// Codec truncation bounds (512 / 4000 UTF-16 units, Bun slice).
	wire, ok = TurnsExtModelSwitchErrorWire("a1", strings.Repeat("m", 600), strings.Repeat("r", 5000))
	if !ok {
		t.Fatal("oversized wire dropped")
	}
	if utf16Len(wire["model"].(string)) != RoutExtModelSwitchErrorModelLimit ||
		utf16Len(wire["reason"].(string)) != RoutExtModelSwitchErrorReasonLimit {
		t.Fatalf("truncation model=%d reason=%d", utf16Len(wire["model"].(string)), utf16Len(wire["reason"].(string)))
	}
	// Astral runes count double: 300 astral = 600 units → cut to 256 runes.
	astral := strings.Repeat("😀", 300)
	wire, _ = TurnsExtModelSwitchErrorWire("a1", astral, "r")
	if got := utf16Len(wire["model"].(string)); got != RoutExtModelSwitchErrorModelLimit {
		t.Fatalf("astral model units = %d, want %d", got, RoutExtModelSwitchErrorModelLimit)
	}
	// Codec-invalid inputs drop: bad agent id, empty model/reason.
	for _, tc := range [][3]string{
		{"", "m", "r"},
		{strings.Repeat("a", 200), "m", "r"},
		{"a1", "", "r"},
		{"a1", "m", ""},
	} {
		if _, ok := TurnsExtModelSwitchErrorWire(tc[0], tc[1], tc[2]); ok {
			t.Fatalf("invalid wire built for %+v", tc)
		}
	}
}

func TestTurnsExtGateEventForPeer(t *testing.T) {
	payload := map[string]any{"type": "model-switch-error"}
	capable := PeerContext{SessionID: "s1", Capabilities: []string{"model-switch-error-v1"}}
	other := PeerContext{SessionID: "s2", Capabilities: []string{"library-folders-events-v1"}}
	none := PeerContext{SessionID: "s3"}
	if got := TurnsExtGateEventForPeer(payload, capable, "model-switch-error-v1"); got == nil {
		t.Fatal("capable peer gated out")
	}
	if got := TurnsExtGateEventForPeer(payload, other, "model-switch-error-v1"); got != nil {
		t.Fatalf("peer without the capability got the event: %+v", got)
	}
	if got := TurnsExtGateEventForPeer(payload, none, "model-switch-error-v1"); got != nil {
		t.Fatalf("peer with no claims got the event: %+v", got)
	}
	if got := TurnsExtGateEventForPeer(nil, capable, "model-switch-error-v1"); got != nil {
		t.Fatalf("nil payload passed the gate: %+v", got)
	}
}

func TestWithTurnsExtEventsAnnounces(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	names := []string{
		RoutExtRoutineThreadTurnCapability, RoutExtModelSwitchErrorCapability,
		RoutExtRoutineQuietAnswersCapability, RoutExtLibraryFoldersEventsCapability,
	}
	for _, name := range names {
		if turnsExtAnnounced(router, name) {
			t.Fatalf("%s announced before the wiring batch", name)
		}
	}
	attached := router.WithTurnsExtEvents()
	if len(attached) != len(names) {
		t.Fatalf("attached = %v, want %v", attached, names)
	}
	for _, name := range names {
		if !turnsExtAnnounced(router, name) {
			t.Fatalf("%s not announced by WithTurnsExtEvents", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after announce: %v", err)
	}
	// Deferred capabilities of this lane stay unannounced.
	for _, name := range []string{
		RoutExtSettingLinkMarkersCapability, MemoryChangesCapability,
		RoutExtVideoGenerationCapability, RoutExtMediaApprovalChoiceCapability,
		FeedbackWithdrawCapability, PhoneFeedbackCapability,
	} {
		if turnsExtAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	// Idempotent: a second attach announces nothing new and passes.
	router.WithTurnsExtEvents()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after second attach: %v", err)
	}
}

// --- strict task resolver + recap over a real temp SQLite ---------------------

func turnsExtRecapFixture(t *testing.T, withUsage bool) (*SQLStore, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stmts := []string{
		`CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, sort_order INTEGER)`,
		`INSERT INTO projection_agents VALUES ('a1', 'th1', 'model-1', '2026-08-01T00:00:00Z', '{"id":"a1","name":"Alpha"}', 1)`,
		`CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT, active_turn_id TEXT, created_at TEXT, updated_at TEXT, last_event_sequence INTEGER)`,
		`INSERT INTO projection_threads VALUES ('th1', 'a1', '', NULL, '2026-08-01T00:00:00Z', '2026-08-01T00:00:00Z', 0)`,
		`CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT, legacy_task_id TEXT)`,
		`INSERT INTO projection_agent_threads VALUES ('th1', 'a1', NULL)`,
		`CREATE TABLE projection_thread_messages (message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT, status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT, group_first INTEGER, group_id TEXT, turn_rank INTEGER, message_json TEXT, item_type TEXT, last_event_sequence INTEGER, PRIMARY KEY (thread_id, message_id))`,
		`INSERT INTO projection_thread_messages VALUES ('m1', 'th1', 't1', 'user', 'completed', '2026-08-02T10:00:00.000Z', 1, '2026-08-02T10:00:00.000Z', 1, 'turn:t1', 0, '{"id":"m1","turnId":"t1","author":"user","text":"hi","createdAt":"2026-08-02T10:00:00.000Z","status":"completed","itemType":""}', NULL, 0)`,
		// A user message from another member must not be owned by us
		// when a member id is given.
		`INSERT INTO projection_thread_messages VALUES ('m9', 'th1', 't9', 'user', 'completed', '2026-08-02T12:00:00.000Z', 2, '2026-08-02T12:00:00.000Z', 1, 'turn:t9', 0, '{"id":"m9","turnId":"t9","author":"user","text":"theirs","createdAt":"2026-08-02T12:00:00.000Z","status":"completed","itemType":"","senderMember":{"id":"other-member"}}', NULL, 0)`,
		`CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL, agent_id TEXT NOT NULL, trigger_id TEXT, run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL, routine_name TEXT NOT NULL, instruction TEXT NOT NULL, delivery_id TEXT, status TEXT NOT NULL, error TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, missed_count INTEGER, missed_until TEXT, run_source TEXT)`,
		`INSERT INTO projection_routine_runs (run_id, routine_id, agent_id, run_kind, scheduled_for, routine_name, instruction, status, created_at, updated_at, last_event_sequence) VALUES ('run1', 'r1', 'a1', 'scheduled', '2026-08-02T09:00:00.000Z', 'Routine One', 'do', 'succeeded', '2026-08-02T09:00:00.000Z', '2026-08-02T09:01:00.000Z', 1)`,
		`INSERT INTO projection_routine_runs (run_id, routine_id, agent_id, run_kind, scheduled_for, routine_name, instruction, status, created_at, updated_at, last_event_sequence) VALUES ('run2', 'r1', 'a1', 'manual', '2026-08-02T11:00:00.000Z', 'Routine One', 'do', 'succeeded', '2026-08-02T11:00:00.000Z', '2026-08-02T11:01:00.000Z', 2)`,
		`INSERT INTO projection_routine_runs (run_id, routine_id, agent_id, run_kind, scheduled_for, routine_name, instruction, status, created_at, updated_at, last_event_sequence) VALUES ('run3', 'r1', 'a1', 'scheduled', '2026-08-02T09:00:00.000Z', 'Routine One', 'do', 'failed', '2026-08-02T09:00:00.000Z', '2026-08-02T09:01:00.000Z', 3)`,
	}
	if withUsage {
		stmts = append(stmts,
			`CREATE TABLE agent_usage_activity (agent_id TEXT NOT NULL, activity_id TEXT NOT NULL, session_id TEXT NOT NULL, turn_id TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, occurred_at TEXT NOT NULL, PRIMARY KEY (agent_id, activity_id))`,
			`INSERT INTO agent_usage_activity VALUES ('a1', 'turn:sess:t1', 'sess', 't1', 'opencode', 'model-1', 'turn', '2026-08-02T10:00:05.000Z')`,
			`INSERT INTO agent_usage_activity VALUES ('a1', 'message:m2', '', 't1', 'opencode', 'model-1', 'assistant', '2026-08-02T10:01:00.000Z')`,
			`CREATE TABLE agent_usage_records (agent_id TEXT NOT NULL, activity_id TEXT NOT NULL, session_id TEXT NOT NULL, turn_id TEXT, provider TEXT NOT NULL, model TEXT NOT NULL, tokens_json TEXT NOT NULL, estimated_cost_usd REAL, occurred_at TEXT NOT NULL, PRIMARY KEY (agent_id, activity_id))`,
			`INSERT INTO agent_usage_records VALUES ('a1', 'rec1', 'sess', 't1', 'opencode', 'model-1', '{"uncachedInput":100,"cachedInput":10,"cacheCreation":5,"output":40}', NULL, '2026-08-02T10:01:00.000Z')`,
		)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	return NewSQLStore(db), db
}

func TestTurnsExtTaskIDForThreadSQL(t *testing.T) {
	ctx := context.Background()
	sqlStore, _ := turnsExtRecapFixture(t, false)
	taskID, found, err := sqlStore.TurnsExtTaskIDForThread(ctx, "th1")
	if err != nil || !found || taskID != "th1" {
		t.Fatalf("th1 = %q found=%v err=%v, want th1/true/nil (legacy NULL coalesces)", taskID, found, err)
	}
	if _, found, err := sqlStore.TurnsExtTaskIDForThread(ctx, "ghost"); err != nil || found {
		t.Fatalf("ghost found=%v err=%v, want false/nil", found, err)
	}
	if _, found, err := sqlStore.TurnsExtTaskIDForThread(ctx, ""); err != nil || found {
		t.Fatalf("empty found=%v err=%v, want false/nil", found, err)
	}
	// A database without the registry table reads as not-found.
	bare, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open bare: %v", err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	if _, found, err := NewSQLStore(bare).TurnsExtTaskIDForThread(ctx, "th1"); err != nil || found {
		t.Fatalf("no-table found=%v err=%v, want false/nil", found, err)
	}
}

func TestTurnsExtServerRecap(t *testing.T) {
	sqlStore, _ := turnsExtRecapFixture(t, true)
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	recap, err := sqlStore.turnsExtServerRecapAt(context.Background(), "UTC", "", nil, now)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if recap.Year != 2026 || recap.Start != "2026-08-01" || recap.End != "2026-08-03" || recap.TimeZone != "UTC" {
		t.Fatalf("header = %+v", recap)
	}
	// Aug 2 (day index 1): owned user message m1 + assistant usage
	// row; m9 belongs to another member id — with memberID "" the
	// unsigned bucket owns sender-less rows only, and m9 HAS a
	// sender (other-member ≠ "") so it stays out.
	if len(recap.Daily) != 3 || recap.Daily[1] != 2 {
		t.Fatalf("daily = %v, want [0 2 0]", recap.Daily)
	}
	if len(recap.UserDaily) != 3 || recap.UserDaily[1] != 1 {
		t.Fatalf("userDaily = %v, want [0 1 0]", recap.UserDaily)
	}
	if len(recap.Hourly) != 24 || recap.Hourly[10] != 1 {
		t.Fatalf("hourly[10] = %d, want 1 (%v)", recap.Hourly[10], recap.Hourly)
	}
	// Aug 1 2026 is a Saturday: week 0 holds Aug 1–2; 10:00 is morning.
	if len(recap.Dayparts.Morning) != 2 || recap.Dayparts.Morning[0] != 1 {
		t.Fatalf("dayparts.morning = %v, want [1 0]", recap.Dayparts.Morning)
	}
	if recap.ActiveAgents != 1 || len(recap.Agents) != 1 {
		t.Fatalf("agents = %+v active=%d, want one", recap.Agents, recap.ActiveAgents)
	}
	agent := recap.Agents[0]
	if agent.ID != "a1" || agent.Name != "Alpha" || agent.Turns != 1 || len(agent.Weekly) != 2 || agent.Weekly[0] != 1 {
		t.Fatalf("agent = %+v", agent)
	}
	if len(recap.Models) != 1 {
		t.Fatalf("models = %+v, want one", recap.Models)
	}
	model := recap.Models[0]
	if model.ID != "model-1" || model.Turns != 1 || model.Tokens != 155 || model.OutputTokens != 40 {
		t.Fatalf("model = %+v, want turns 1 tokens 155 output 40", model)
	}
	if recap.Tokens != 155 || recap.OutputTokens != 40 {
		t.Fatalf("tokens = %d/%d, want 155/40", recap.Tokens, recap.OutputTokens)
	}
	if len(recap.Routines) != 1 {
		t.Fatalf("routines = %+v, want one (failed run excluded)", recap.Routines)
	}
	routine := recap.Routines[0]
	if routine.ID != "r1" || routine.Name != "Routine One" || routine.ScheduledRuns != 1 || routine.Hourly[9] != 1 {
		t.Fatalf("routine = %+v", routine)
	}
	if recap.OtherRuns != 1 {
		t.Fatalf("otherRuns = %d, want 1 (the manual run)", recap.OtherRuns)
	}
	// The other member's own recap sees only their message: no
	// usage owned through t1 (sender-less rows belong to the
	// unsigned person only) and no agent turns, but the routine
	// runs are owned through their chat thread (the documented
	// chat-ownership adaptation).
	theirs, err := sqlStore.turnsExtServerRecapAt(context.Background(), "UTC", "other-member", nil, now)
	if err != nil {
		t.Fatalf("their recap: %v", err)
	}
	if theirs.UserDaily[1] != 1 || theirs.Daily[1] != 1 || len(theirs.Agents) != 0 || theirs.Tokens != 0 {
		t.Fatalf("other-member recap daily=%v agents=%+v tokens=%d", theirs.Daily, theirs.Agents, theirs.Tokens)
	}
	if len(theirs.Routines) != 1 || theirs.Routines[0].ScheduledRuns != 1 || theirs.OtherRuns != 1 {
		t.Fatalf("other-member routines = %+v other=%d, want the chat-owned runs", theirs.Routines, theirs.OtherRuns)
	}
}

func TestTurnsExtServerRecapHiddenAndMissingUsage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	sqlStore, _ := turnsExtRecapFixture(t, true)
	hiddenRecap, err := sqlStore.turnsExtServerRecapAt(ctx, "UTC", "", []string{"a1"}, now)
	if err != nil {
		t.Fatalf("hidden recap: %v", err)
	}
	// Hidden agent: usage-derived fields and runs drop; the owned
	// user message still counts toward daily (Bun parity).
	if len(hiddenRecap.Agents) != 0 || len(hiddenRecap.Models) != 0 || len(hiddenRecap.Routines) != 0 ||
		hiddenRecap.Tokens != 0 || hiddenRecap.OtherRuns != 0 {
		t.Fatalf("hidden recap leaks usage: %+v", hiddenRecap)
	}
	if hiddenRecap.Daily[1] != 1 || hiddenRecap.UserDaily[1] != 1 {
		t.Fatalf("hidden daily = %v userDaily = %v, want the user message only", hiddenRecap.Daily, hiddenRecap.UserDaily)
	}
	// No usage tables (Go-only database): usage fields zero, but
	// chat activity and routine runs (chat ownership adaptation)
	// are real.
	bare, _ := turnsExtRecapFixture(t, false)
	bareRecap, err := bare.turnsExtServerRecapAt(ctx, "UTC", "", nil, now)
	if err != nil {
		t.Fatalf("bare recap: %v", err)
	}
	if len(bareRecap.Agents) != 0 || len(bareRecap.Models) != 0 || bareRecap.Tokens != 0 {
		t.Fatalf("bare recap invented usage: %+v", bareRecap)
	}
	if bareRecap.Daily[1] != 1 || len(bareRecap.Routines) != 1 || bareRecap.Routines[0].ScheduledRuns != 1 || bareRecap.OtherRuns != 1 {
		t.Fatalf("bare recap = daily %v routines %+v other %d", bareRecap.Daily, bareRecap.Routines, bareRecap.OtherRuns)
	}
	// An invalid zone buckets in UTC and echoes UTC.
	badZone, err := bare.turnsExtServerRecapAt(ctx, "Bogus/Zone", "", nil, now)
	if err != nil {
		t.Fatalf("bad-zone recap: %v", err)
	}
	if badZone.TimeZone != "UTC" || badZone.Daily[1] != 1 {
		t.Fatalf("bad-zone recap tz=%q daily=%v", badZone.TimeZone, badZone.Daily)
	}
	// Before the edition opens the window collapses to the start
	// day (Bun recapEnd) and out-of-window rows stay out.
	early := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	earlyRecap, err := bare.turnsExtServerRecapAt(ctx, "UTC", "", nil, early)
	if err != nil {
		t.Fatalf("early recap: %v", err)
	}
	if earlyRecap.End != "2026-08-01" || len(earlyRecap.Daily) != 1 {
		t.Fatalf("early recap end=%q daily=%v, want start day only", earlyRecap.End, earlyRecap.Daily)
	}
}
