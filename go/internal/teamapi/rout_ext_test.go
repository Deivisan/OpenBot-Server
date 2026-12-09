package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Hermetic tests for the routines2 lane (rout_ext.go): fake seams,
// a real SQLite store in t.TempDir() for the RoutExt* SQL readers,
// and a temp workspace tree. No network, no real userData.

func routExtPtr(s string) *string { return &s }

func routExtAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func routExtDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.Dispatch(context.Background(), "POST", path, raw)
}

func routExtDispatchPeer(t *testing.T, router *Router, peer PeerContext, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.DispatchPeer(context.Background(), "POST", path, peer, raw)
}

func routExtDecode[T any](t *testing.T, res Result) T {
	t.Helper()
	encoded, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v (%+v)", err, res.Body)
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("decode result body %s: %v", encoded, err)
	}
	return out
}

func routExtRouter(t *testing.T, deps RoutExtDeps) (*Router, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	router.WithRoutExt(store, deps)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithRoutExt: %v", err)
	}
	return router, store
}

// --- fakes --------------------------------------------------------------------

type routExtSaveCall struct {
	agentID   string
	routineID string
	runIn     string
}

type routExtFakeRoutines struct {
	list  []routines.Routine
	saves []routExtSaveCall
}

func (f *routExtFakeRoutines) ListRoutines(_ context.Context, agentID string) ([]routines.Routine, error) {
	out := []routines.Routine{}
	for _, routine := range f.list {
		if routine.AgentID != nil && *routine.AgentID == agentID {
			out = append(out, routine)
		}
	}
	return out, nil
}

func (f *routExtFakeRoutines) SaveRoutine(_ context.Context, agentID, routineID string, input routines.RoutineInput) (routines.Routine, error) {
	runIn := ""
	if input.RunIn != nil {
		runIn = *input.RunIn
	}
	f.saves = append(f.saves, routExtSaveCall{agentID: agentID, routineID: routineID, runIn: runIn})
	for i := range f.list {
		if f.list[i].ID == routineID {
			if input.RunIn != nil {
				value := *input.RunIn
				f.list[i].RunIn = &value
			}
			return f.list[i], nil
		}
	}
	return routines.Routine{}, routines.ErrNotFound("routine not found")
}

type routExtFakeCheckScripts struct {
	entries []RoutExtCheckScriptEntry
	found   map[string]bool
	removed []string
}

func (f *routExtFakeCheckScripts) RoutExtListCheckScripts(_ context.Context, _ string) ([]RoutExtCheckScriptEntry, error) {
	return f.entries, nil
}

func (f *routExtFakeCheckScripts) RoutExtRemoveCheckScript(_ context.Context, _, routineID string) (bool, error) {
	f.removed = append(f.removed, routineID)
	return f.found[routineID], nil
}

type routExtFakeMedia struct {
	offer        *RoutExtMediaOffer
	hold         *RoutExtCreditsHold
	respondErr   error
	holdErr      error
	muted        bool
	respondCalls []RoutExtMediaChoice
	holdActions  []string
}

func (f *routExtFakeMedia) PendingMediaApproval(_ context.Context, _ string, _ json.RawMessage) (*RoutExtMediaOffer, *RoutExtCreditsHold, error) {
	return f.offer, f.hold, nil
}

func (f *routExtFakeMedia) RespondToMediaApproval(_ context.Context, _ string, _ json.RawMessage, choice RoutExtMediaChoice, _ bool) error {
	f.respondCalls = append(f.respondCalls, choice)
	return f.respondErr
}

func (f *routExtFakeMedia) RespondToCreditsHold(_ context.Context, _ string, _ json.RawMessage, action string, _, _ bool) (*RoutExtCreditsHold, error) {
	f.holdActions = append(f.holdActions, action)
	if f.holdErr != nil {
		return nil, f.holdErr
	}
	return f.hold, nil
}

func (f *routExtFakeMedia) MediaApprovalMuted(_ context.Context, _ string, _ bool) (bool, error) {
	return f.muted, nil
}

func (f *routExtFakeMedia) SetMediaApprovalMuted(_ context.Context, _ string, _ bool, muted bool) error {
	f.muted = muted
	return nil
}

type routExtRecapCall struct {
	year     int
	timeZone string
	memberID string
	hidden   []string
}

type routExtFakeRecap struct {
	recap RoutExtServerRecap
	calls []routExtRecapCall
}

func (f *routExtFakeRecap) ServerRecap(_ context.Context, year int, timeZone, memberID string, hidden []string) (RoutExtServerRecap, error) {
	f.calls = append(f.calls, routExtRecapCall{year: year, timeZone: timeZone, memberID: memberID, hidden: hidden})
	return f.recap, nil
}

func routExtTestRoutine(id, kind, runIn string) routines.Routine {
	return routines.Routine{
		ID: id, AgentID: routExtPtr("a1"), BotID: routExtPtr("a1"),
		Name: "R", Instruction: "do", Active: true, Timezone: "UTC",
		Trigger: routines.Trigger{ID: "t-" + id, RoutineID: id, Schedule: map[string]any{"kind": kind}},
		RunIn:   routExtPtr(runIn),
	}
}

// --- announce policy ------------------------------------------------------------

func TestRoutExtNilDepsUnannounced(t *testing.T) {
	router, _ := routExtRouter(t, RoutExtDeps{})
	announced := router.Capabilities()
	for _, name := range []string{
		RoutExtRoutineRunPlaceCapability, RoutExtRoutinePauseReasonsCapability,
		RoutExtRoutineCheckScriptsCapability, RoutExtWorkspaceDirectoryCapability,
		RoutExtMediaApprovalChoiceCapability, RoutExtServerRecapCapability,
		RoutExtRoutineQuietAnswersCapability, RoutExtRoutineThreadTurnCapability,
		MemoryChangesCapability, RoutExtLibraryFoldersEventsCapability,
		RoutExtSettingLinkMarkersCapability, RoutExtModelSwitchErrorCapability,
		RoutExtVideoGenerationCapability, FeedbackWithdrawCapability, PhoneFeedbackCapability,
	} {
		if routExtAnnounced(router, name) {
			t.Fatalf("%s announced without a producer (%v)", name, announced)
		}
	}
	if !routExtAnnounced(router, RoutExtLargeAgentListsCapability) {
		t.Fatal("large-agent-lists-v1 must announce with a store (ListAgents cap 500 is the producer)")
	}
	// Unwired routes answer the honest 400, never 404.
	for path, body := range map[string]string{
		"/v1/routine-run-places":         `{"agentId":"a1"}`,
		"/v1/routine-pause-reasons":      `{"agentId":"a1"}`,
		"/v1/routine-check-scripts":      `{"agentId":"a1"}`,
		"/v1/workspace-directory":        `{"agentId":"a1","path":"."}`,
		"/v1/agent-approvals/media/read": `{"agentId":"a1","requestId":"r1"}`,
		"/v1/recap":                      `{"year":2026}`,
	} {
		if res := routExtDispatch(t, router, path, body); res.Status != 400 {
			t.Fatalf("%s status = %d, want honest 400 (%v)", path, res.Status, res.Body)
		}
	}
	// Unknown agent still 404s before the producer gate.
	if res := routExtDispatch(t, router, "/v1/routine-run-places", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("unknown agent status = %d, want 404", res.Status)
	}
}

func TestRoutExtAllProducersAnnounce(t *testing.T) {
	media := &routExtFakeMedia{}
	recap := &routExtFakeRecap{}
	resolver := func(_ context.Context, agentID string) (string, string, bool, error) {
		return t.TempDir(), agentID, agentID == "a1", nil
	}
	router, _ := routExtRouter(t, RoutExtDeps{
		Routines:          &routExtFakeRoutines{},
		CheckScripts:      &routExtFakeCheckScripts{},
		PauseReasons:      routExtFakePauseSeam{},
		WorkspaceResolver: resolver,
		MediaApproval:     media,
		Recap:             recap,
	})
	for _, name := range []string{
		RoutExtRoutineRunPlaceCapability, RoutExtRoutinePauseReasonsCapability,
		RoutExtRoutineCheckScriptsCapability, RoutExtWorkspaceDirectoryCapability,
		RoutExtMediaApprovalChoiceCapability, RoutExtServerRecapCapability,
		RoutExtLargeAgentListsCapability,
	} {
		if !routExtAnnounced(router, name) {
			t.Fatalf("%s not announced with its producer wired", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with all producers: %v", err)
	}
}

type routExtFakePauseSeam struct{}

func (routExtFakePauseSeam) RoutExtListPauseReasons(_ context.Context, _ string) ([]RoutExtPauseReasonRecord, error) {
	return []RoutExtPauseReasonRecord{}, nil
}

// --- routine-run-place-v1 -------------------------------------------------------

func TestRoutExtRunPlaceListAndSet(t *testing.T) {
	fake := &routExtFakeRoutines{list: []routines.Routine{
		routExtTestRoutine("rDaily", "daily", "chat"),
		routExtTestRoutine("rOnce", "once", "thread"),
		routExtTestRoutine("rWebhook", "webhook", "chat"),
	}}
	router, _ := routExtRouter(t, RoutExtDeps{Routines: fake})
	if !routExtAnnounced(router, RoutExtRoutineRunPlaceCapability) {
		t.Fatal("routine-run-place-v1 not announced with the routines producer")
	}
	type listWire struct {
		Routines []routExtRunPlaceWire `json:"routines"`
	}
	// Local socket (admin): daily + webhook shown, once hidden.
	res := routExtDispatch(t, router, "/v1/routine-run-places", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	got := routExtDecode[listWire](t, res)
	if len(got.Routines) != 2 || got.Routines[0].RoutineID != "rDaily" || got.Routines[1].RoutineID != "rWebhook" {
		t.Fatalf("admin list = %+v, want [rDaily rWebhook]", got.Routines)
	}
	// Member peer: webhook hidden.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = routExtDispatchPeer(t, router, member, "/v1/routine-run-places", `{"agentId":"a1"}`)
	got = routExtDecode[listWire](t, res)
	if len(got.Routines) != 1 || got.Routines[0].RoutineID != "rDaily" || got.Routines[0].RunIn != "chat" {
		t.Fatalf("member list = %+v, want [rDaily/chat]", got.Routines)
	}
	// Set by a member remote peer: 403 (manage maps to admin).
	res = routExtDispatchPeer(t, router, member, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"rDaily","runIn":"thread"}`)
	if res.Status != 403 {
		t.Fatalf("member set status = %d, want 403", res.Status)
	}
	// Set by local socket: persists once; repeating the same value
	// does not save again (Bun parity).
	res = routExtDispatch(t, router, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"rDaily","runIn":"thread"}`)
	if res.Status != 200 {
		t.Fatalf("set status = %d (%v)", res.Status, res.Body)
	}
	if wire := routExtDecode[routExtRunPlaceWire](t, res); wire.RunIn != "thread" || wire.RoutineID != "rDaily" {
		t.Fatalf("set wire = %+v", wire)
	}
	if len(fake.saves) != 1 {
		t.Fatalf("saves = %+v, want exactly one", fake.saves)
	}
	res = routExtDispatch(t, router, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"rDaily","runIn":"thread"}`)
	if res.Status != 200 || len(fake.saves) != 1 {
		t.Fatalf("repeat set status = %d saves = %d, want 200/1", res.Status, len(fake.saves))
	}
	// Unknown routine and the hidden once routine both 404.
	for _, id := range []string{"ghost", "rOnce"} {
		res = routExtDispatch(t, router, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"`+id+`","runIn":"chat"}`)
		if res.Status != 404 {
			t.Fatalf("set %s status = %d, want 404", id, res.Status)
		}
	}
	// Invalid bodies: extra key and non-string runIn.
	if res := routExtDispatch(t, router, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"rDaily","runIn":"chat","x":1}`); res.Status != 400 {
		t.Fatalf("extra key status = %d, want 400", res.Status)
	}
	if res := routExtDispatch(t, router, "/v1/routine-run-places/set", `{"agentId":"a1","routineId":"rDaily","runIn":3}`); res.Status != 400 {
		t.Fatalf("numeric runIn status = %d, want 400", res.Status)
	}
}

// --- routine-check-scripts-v1 (routes over a fake seam) -------------------------

func TestRoutExtCheckScriptsRoutes(t *testing.T) {
	fake := &routExtFakeCheckScripts{
		entries: []RoutExtCheckScriptEntry{
			{RoutineID: "r1", CheckScript: "check.sh"},
			{RoutineID: "r2", CheckScript: "bad name.sh"},
		},
		found: map[string]bool{"r1": true},
	}
	router, _ := routExtRouter(t, RoutExtDeps{CheckScripts: fake})
	// Remote member is refused by the dispatcher Admin gate (403).
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	if res := routExtDispatchPeer(t, router, member, "/v1/routine-check-scripts", `{"agentId":"a1"}`); res.Status != 403 {
		t.Fatalf("member list status = %d, want 403", res.Status)
	}
	res := routExtDispatch(t, router, "/v1/routine-check-scripts", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	var wire struct {
		Routines []RoutExtCheckScriptEntry `json:"routines"`
	}
	wire = routExtDecode[struct {
		Routines []RoutExtCheckScriptEntry `json:"routines"`
	}](t, res)
	if len(wire.Routines) != 1 || wire.Routines[0].CheckScript != "check.sh" {
		t.Fatalf("list = %+v, want only the valid entry", wire.Routines)
	}
	res = routExtDispatch(t, router, "/v1/routine-check-scripts/remove", `{"agentId":"a1","routineId":"r1"}`)
	if res.Status != 200 {
		t.Fatalf("remove status = %d (%v)", res.Status, res.Body)
	}
	if got := routExtDecode[map[string]string](t, res); got["routineId"] != "r1" {
		t.Fatalf("remove wire = %+v", got)
	}
	res = routExtDispatch(t, router, "/v1/routine-check-scripts/remove", `{"agentId":"a1","routineId":"ghost"}`)
	if res.Status != 404 {
		t.Fatalf("remove unknown status = %d, want 404", res.Status)
	}
}

// --- SQL producers (real temp SQLite) -------------------------------------------

func routExtSQLFixture(t *testing.T, withCheckColumn bool) (*SQLStore, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	checkColumn := ""
	if withCheckColumn {
		checkColumn = ", check_script TEXT"
	}
	stmts := []string{
		`CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, sort_order INTEGER)`,
		`INSERT INTO projection_agents VALUES ('a1', 'th1', '', '2026-12-08T00:00:00Z', '{"id":"a1"}', 1)`,
		`CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, name TEXT, instruction TEXT, active INTEGER NOT NULL, timezone TEXT, created_at TEXT, updated_at TEXT, last_event_sequence INTEGER NOT NULL DEFAULT 0, limit_policy TEXT, missed_policy TEXT, run_in TEXT` + checkColumn + `)`,
		`CREATE TABLE projection_routine_triggers (trigger_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL, schedule_json TEXT NOT NULL, next_run_at TEXT, created_at TEXT, updated_at TEXT, last_event_sequence INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE orchestration_events (sequence INTEGER PRIMARY KEY, event_type TEXT, payload_json TEXT)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	return NewSQLStore(db), db
}

func TestRoutExtCheckScriptsSQL(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := routExtSQLFixture(t, true)
	seed := []string{
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, check_script) VALUES ('r1', 'a1', 1, 'check.sh')`,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, check_script) VALUES ('r2', 'a1', 1, 'bad name')`,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, check_script) VALUES ('r3', 'a1', 1, NULL)`,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, check_script) VALUES ('r4', 'other', 1, 'other.sh')`,
	}
	for _, stmt := range seed {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	entries, err := sqlStore.RoutExtListCheckScripts(ctx, "a1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(entries) != 1 || entries[0].RoutineID != "r1" || entries[0].CheckScript != "check.sh" {
		t.Fatalf("entries = %+v, want only r1/check.sh", entries)
	}
	found, err := sqlStore.RoutExtRemoveCheckScript(ctx, "a1", "r1")
	if err != nil || !found {
		t.Fatalf("remove r1 found=%v err=%v", found, err)
	}
	found, err = sqlStore.RoutExtRemoveCheckScript(ctx, "a1", "r3")
	if err != nil || !found {
		t.Fatalf("remove scriptless r3 found=%v err=%v, want true/nil", found, err)
	}
	found, err = sqlStore.RoutExtRemoveCheckScript(ctx, "a1", "ghost")
	if err != nil || found {
		t.Fatalf("remove ghost found=%v err=%v, want false/nil", found, err)
	}
	entries, err = sqlStore.RoutExtListCheckScripts(ctx, "a1")
	if err != nil || len(entries) != 0 {
		t.Fatalf("after remove entries = %+v err=%v", entries, err)
	}
}

func TestRoutExtCheckScriptsSQLWithoutColumn(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := routExtSQLFixture(t, false)
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active) VALUES ('r1', 'a1', 1)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	entries, err := sqlStore.RoutExtListCheckScripts(ctx, "a1")
	if err != nil || len(entries) != 0 {
		t.Fatalf("no-column list = %+v err=%v, want empty", entries, err)
	}
	found, err := sqlStore.RoutExtRemoveCheckScript(ctx, "a1", "r1")
	if err != nil || !found {
		t.Fatalf("no-column remove found=%v err=%v, want true/nil", found, err)
	}
}

func TestRoutExtPauseReasonsSQLAndRoute(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := routExtSQLFixture(t, true)
	seed := []string{
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, last_event_sequence) VALUES ('rDaily', 'a1', 0, 7)`,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, last_event_sequence) VALUES ('rHook', 'a1', 0, 8)`,
		`INSERT INTO projection_agent_routines (routine_id, agent_id, active, last_event_sequence) VALUES ('rLive', 'a1', 1, 9)`,
		`INSERT INTO projection_routine_triggers VALUES ('t1', 'rDaily', '{"kind":"daily","time":"09:00"}', '', '', '', 0)`,
		`INSERT INTO projection_routine_triggers VALUES ('t2', 'rHook', '{"kind":"webhook"}', '', '', '', 0)`,
		`INSERT INTO projection_routine_triggers VALUES ('t3', 'rLive', '{"kind":"daily","time":"10:00"}', '', '', '', 0)`,
		`INSERT INTO orchestration_events VALUES (7, 'routine.paused-by-run', '{"scheduledFor":"2026-12-01T09:00:00.000Z"}')`,
		`INSERT INTO orchestration_events VALUES (8, 'routine.paused-by-run', '{"scheduledFor":"2026-12-02T09:00:00.000Z"}')`,
		`INSERT INTO orchestration_events VALUES (9, 'routine.paused-by-run', '{"scheduledFor":"2026-12-03T09:00:00.000Z"}')`,
	}
	for _, stmt := range seed {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	records, err := sqlStore.RoutExtListPauseReasons(ctx, "a1")
	if err != nil {
		t.Fatalf("list pauses: %v", err)
	}
	// The live routine's pause row is pinned to a stale sequence in
	// Bun's model but our reader also requires !active, so only the
	// two inactive routines surface.
	if len(records) != 2 || records[0].RoutineID != "rDaily" || records[0].ScheduleKind != "daily" {
		t.Fatalf("records = %+v", records)
	}
	router := NewRouter(sqlStore, "test")
	router.WithRoutExt(sqlStore, RoutExtDeps{PauseReasons: sqlStore})
	var wire struct {
		Routines []routExtPauseReasonWire `json:"routines"`
	}
	res := routExtDispatch(t, router, "/v1/routine-pause-reasons", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("pause list status = %d (%v)", res.Status, res.Body)
	}
	wire = routExtDecode[struct {
		Routines []routExtPauseReasonWire `json:"routines"`
	}](t, res)
	if len(wire.Routines) != 2 || wire.Routines[0].ScheduledFor != "2026-12-01T09:00:00.000Z" {
		t.Fatalf("admin pause list = %+v", wire.Routines)
	}
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = routExtDispatchPeer(t, router, member, "/v1/routine-pause-reasons", `{"agentId":"a1"}`)
	wire = routExtDecode[struct {
		Routines []routExtPauseReasonWire `json:"routines"`
	}](t, res)
	if len(wire.Routines) != 1 || wire.Routines[0].RoutineID != "rDaily" {
		t.Fatalf("member pause list = %+v, want only the schedule routine", wire.Routines)
	}
}

// --- workspace-directory-v1 -------------------------------------------------------

func TestRoutExtWorkspaceDirectory(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"a.txt":     "a",
		"sub/b.txt": "b",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "link-in")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link-out")); err != nil {
		t.Fatal(err)
	}
	resolver := func(_ context.Context, agentID string) (string, string, bool, error) {
		return root, agentID, agentID == "a1", nil
	}
	router, _ := routExtRouter(t, RoutExtDeps{WorkspaceResolver: resolver})
	if !routExtAnnounced(router, RoutExtWorkspaceDirectoryCapability) {
		t.Fatal("workspace-directory-v1 not announced with a resolver")
	}
	res := routExtDispatch(t, router, "/v1/workspace-directory", `{"agentId":"a1","path":"."}`)
	if res.Status != 200 {
		t.Fatalf("root list status = %d (%v)", res.Status, res.Body)
	}
	wire := routExtDecode[routExtWorkspaceDirectoryWire](t, res)
	if wire.Path != "." || wire.Root != root || wire.Name != filepath.Base(root) || wire.ParentPath != nil {
		t.Fatalf("root wire = %+v", wire)
	}
	names := []string{}
	for _, entry := range wire.Entries {
		names = append(names, entry.Name)
	}
	// Directories first (link-in -> sub, then sub), then files; the
	// outside symlink is dropped by confinement.
	if strings.Join(names, ",") != "link-in,sub,a.txt" {
		t.Fatalf("entries = %v, want [link-in sub a.txt]", names)
	}
	if wire.Entries[0].Kind != "directory" || wire.Entries[2].Kind != "file" || wire.Entries[2].Size != 1 {
		t.Fatalf("entry shapes = %+v", wire.Entries)
	}
	if wire.Entries[1].Path != "./sub" {
		t.Fatalf("sub entry path = %q, want ./sub", wire.Entries[1].Path)
	}
	// Subdirectory: parentPath points back at the root.
	res = routExtDispatch(t, router, "/v1/workspace-directory", `{"agentId":"a1","path":"./sub"}`)
	wire = routExtDecode[routExtWorkspaceDirectoryWire](t, res)
	if wire.Path != "./sub" || wire.ParentPath == nil || *wire.ParentPath != "." || len(wire.Entries) != 1 || wire.Entries[0].Name != "b.txt" {
		t.Fatalf("sub wire = %+v parent=%v", wire, wire.ParentPath)
	}
	// Missing and escaping paths answer 404; a file answers 400.
	for path, want := range map[string]int{"./nope": 404, "../": 404, "./a.txt": 400} {
		res = routExtDispatch(t, router, "/v1/workspace-directory", `{"agentId":"a1","path":"`+path+`"}`)
		if res.Status != want {
			t.Fatalf("path %s status = %d, want %d (%v)", path, res.Status, want, res.Body)
		}
	}
}

func TestRoutExtWorkspaceDirectoryTruncates(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "many")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < RoutExtWorkspaceDirectoryLimit+1; i++ {
		name := filepath.Join(dir, strings.Repeat("f", 3)+string(rune('a'+i%26))+strings.Repeat("x", i/26))
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resolver := func(_ context.Context, agentID string) (string, string, bool, error) {
		return root, agentID, true, nil
	}
	router, _ := routExtRouter(t, RoutExtDeps{WorkspaceResolver: resolver})
	res := routExtDispatch(t, router, "/v1/workspace-directory", `{"agentId":"a1","path":"./many"}`)
	if res.Status != 200 {
		t.Fatalf("status = %d (%v)", res.Status, res.Body)
	}
	wire := routExtDecode[routExtWorkspaceDirectoryWire](t, res)
	if !wire.Truncated || len(wire.Entries) != RoutExtWorkspaceDirectoryLimit {
		t.Fatalf("truncated=%v entries=%d, want true/%d", wire.Truncated, len(wire.Entries), RoutExtWorkspaceDirectoryLimit)
	}
}

// --- media-approval-choice-v1 -----------------------------------------------------

func TestRoutExtMediaApprovalChoice(t *testing.T) {
	hold := &RoutExtCreditsHold{Reason: "balance", Images: 1, Videos: 0, Cost: 5, CanEnable: true}
	fake := &routExtFakeMedia{
		offer: &RoutExtMediaOffer{
			Kind: "image", Prompt: "a cat", AgentModel: "img-1",
			Choice:  RoutExtMediaChoice{Model: "img-1"},
			Balance: &RoutExtMediaBalance{Available: 10, Welcome: 5},
		},
		hold: hold,
	}
	router, _ := routExtRouter(t, RoutExtDeps{MediaApproval: fake})
	if !routExtAnnounced(router, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 not announced with its seam")
	}
	res := routExtDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"a1","requestId":"req1"}`)
	if res.Status != 200 {
		t.Fatalf("read status = %d (%v)", res.Status, res.Body)
	}
	var readWire struct {
		Media *RoutExtMediaOffer  `json:"media"`
		Hold  *RoutExtCreditsHold `json:"hold"`
	}
	readWire = routExtDecode[struct {
		Media *RoutExtMediaOffer  `json:"media"`
		Hold  *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if readWire.Media == nil || readWire.Media.AgentModel != "img-1" || !readWire.Media.CanSetDefault || readWire.Hold == nil {
		t.Fatalf("read wire = %+v", readWire)
	}
	// Respond with a valid choice.
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/respond",
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":"1024","duration":5,"audio":true}}`)
	if res.Status != 204 {
		t.Fatalf("respond status = %d (%v)", res.Status, res.Body)
	}
	if len(fake.respondCalls) != 1 || fake.respondCalls[0].Model != "img-1" ||
		fake.respondCalls[0].Duration == nil || *fake.respondCalls[0].Duration != 5 || !fake.respondCalls[0].Audio {
		t.Fatalf("respond calls = %+v", fake.respondCalls)
	}
	// Invalid choices are 400 before the seam.
	invalid := []string{
		`{"agentId":"a1","requestId":"req1","choice":{"model":"BAD MODEL","aspect":null,"resolution":null,"duration":null,"audio":false}}`,
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":"bad aspect","resolution":null,"duration":null,"audio":false}}`,
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":0,"audio":false}}`,
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":601,"audio":false}}`,
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":null,"audio":false,"x":1}}`,
	}
	for _, body := range invalid {
		if res := routExtDispatch(t, router, "/v1/agent-approvals/media/respond", body); res.Status != 400 {
			t.Fatalf("invalid choice status = %d, want 400 (%s)", res.Status, body)
		}
	}
	// Hold: bogus action 400, valid action answers the hold.
	if res := routExtDispatch(t, router, "/v1/agent-approvals/media/hold", `{"agentId":"a1","requestId":"req1","action":"bogus"}`); res.Status != 400 {
		t.Fatalf("bogus action status = %d, want 400", res.Status)
	}
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/hold", `{"agentId":"a1","requestId":"req1","action":"skip"}`)
	if res.Status != 200 {
		t.Fatalf("hold status = %d (%v)", res.Status, res.Body)
	}
	holdWire := routExtDecode[struct {
		Hold *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if holdWire.Hold == nil || holdWire.Hold.Reason != "balance" {
		t.Fatalf("hold wire = %+v", holdWire)
	}
	// Muted preference round-trip through the seam.
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/muted/read", `{}`)
	if wire := routExtDecode[map[string]bool](t, res); wire["muted"] {
		t.Fatalf("muted initially = %+v", wire)
	}
	if res := routExtDispatch(t, router, "/v1/agent-approvals/media/muted", `{"muted":true}`); res.Status != 204 {
		t.Fatalf("set muted status = %d", res.Status)
	}
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/muted/read", `{}`)
	if wire := routExtDecode[map[string]bool](t, res); !wire["muted"] {
		t.Fatalf("muted after set = %+v", wire)
	}
	// Seam refusal mapping: inactive 409, forbidden 403.
	fake.respondErr = ErrRoutExtMediaApprovalInactive
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/respond",
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":null,"audio":false}}`)
	if res.Status != 409 {
		t.Fatalf("inactive respond status = %d, want 409", res.Status)
	}
	fake.respondErr = ErrRoutExtMediaApprovalForbidden
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/respond",
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":null,"audio":false}}`)
	if res.Status != 403 {
		t.Fatalf("forbidden respond status = %d, want 403", res.Status)
	}
	// Unknown agent 404s before the seam.
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"ghost","requestId":"req1"}`)
	if res.Status != 404 {
		t.Fatalf("unknown agent read status = %d, want 404", res.Status)
	}
}

// --- server-recap-v1 --------------------------------------------------------------

func TestRoutExtServerRecap(t *testing.T) {
	fake := &routExtFakeRecap{recap: RoutExtServerRecap{
		Year: 2026, Start: "2026-08-01", End: "2026-12-31", TimeZone: "UTC",
		Daily: []int{1}, Hourly: make([]int, 24),
	}}
	router, _ := routExtRouter(t, RoutExtDeps{Recap: fake})
	if !routExtAnnounced(router, RoutExtServerRecapCapability) {
		t.Fatal("server-recap-v1 not announced with its seam")
	}
	res := routExtDispatch(t, router, "/v1/recap", `{"year":2026}`)
	if res.Status != 200 {
		t.Fatalf("recap status = %d (%v)", res.Status, res.Body)
	}
	if wire := routExtDecode[RoutExtServerRecap](t, res); wire.Year != 2026 || wire.Start != "2026-08-01" {
		t.Fatalf("recap wire = %+v", wire)
	}
	if len(fake.calls) != 1 || fake.calls[0].timeZone != "UTC" || fake.calls[0].year != 2026 {
		t.Fatalf("recap calls = %+v", fake.calls)
	}
	if res := routExtDispatch(t, router, "/v1/recap", `{"year":2025}`); res.Status != 400 {
		t.Fatalf("off-edition year status = %d, want 400", res.Status)
	}
	if res := routExtDispatch(t, router, "/v1/recap", `{"year":2026,"x":1}`); res.Status != 400 {
		t.Fatalf("extra key status = %d, want 400", res.Status)
	}
}

// --- pure projections and event types ----------------------------------------------

func TestRoutExtMemoryChangesProjection(t *testing.T) {
	change := func(id, action string) map[string]any {
		return map[string]any{"memoryId": id, "action": action, "text": "remembered"}
	}
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "memoryChanges": []any{change("mem1", "saved")}},
			map[string]any{"id": "m2", "memoryChanges": []any{change("mem2", "forgotten")}},
		},
	}
	projected := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "text": "one"},
			map[string]any{"id": "m2", "text": "two"},
			map[string]any{"id": "m3", "text": "three"},
		},
	}
	out, err := RoutExtWithConversationMemoryChanges(projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	messages := out["messages"].([]any)
	for index, want := range []bool{true, true, false} {
		record := messages[index].(map[string]any)
		_, present := record["memoryChanges"]
		if present != want {
			t.Fatalf("message %d memoryChanges present=%v, want %v (%v)", index, present, want, record)
		}
	}
	if !RoutExtIsConversationMemoryChanges([]any{change("mem1", "saved")}) {
		t.Fatal("valid change rejected")
	}
	if RoutExtIsConversationMemoryChanges([]any{change("mem1", "bogus")}) {
		t.Fatal("invalid action accepted")
	}
	bad := map[string]any{"messages": []any{
		map[string]any{"id": "m1", "memoryChanges": []any{change("mem1", "bogus")}},
	}}
	if _, err := RoutExtWithConversationMemoryChanges(projected, bad); err == nil {
		t.Fatal("invalid source accepted, want error")
	}
}

func TestRoutExtVideoGenerationProjection(t *testing.T) {
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "videoGeneration": map[string]any{
				"prompt": "a beach", "aspectRatio": "landscape", "durationSeconds": float64(5), "bogus": 1,
			}},
		},
	}
	projected := map[string]any{"messages": []any{map[string]any{"id": "m1", "text": "one"}}}
	out, err := RoutExtWithConversationVideoGeneration(projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	record := out["messages"].([]any)[0].(map[string]any)
	fact, ok := record["videoGeneration"].(map[string]any)
	if !ok || fact["aspectRatio"] != "landscape" || fact["prompt"] != "a beach" {
		t.Fatalf("videoGeneration = %+v", record["videoGeneration"])
	}
	if _, present := fact["bogus"]; present {
		t.Fatalf("unknown key survived normalization: %+v", fact)
	}
	bad := map[string]any{"messages": []any{
		map[string]any{"id": "m1", "videoGeneration": map[string]any{"aspectRatio": "wide"}},
	}}
	if _, err := RoutExtWithConversationVideoGeneration(projected, bad); err == nil {
		t.Fatal("invalid aspect accepted, want error")
	}
	if !RoutExtIsVideoGenerationInfo(map[string]any{"aspectRatio": "square"}) {
		t.Fatal("minimal valid info rejected")
	}
}

func TestRoutExtEventTypes(t *testing.T) {
	// model-switch-error: truncation + decoder discipline.
	event := NewRoutExtModelSwitchErrorEvent("a1", strings.Repeat("m", 600), strings.Repeat("r", 5000))
	if utf16Len(event.Model) != RoutExtModelSwitchErrorModelLimit || utf16Len(event.Reason) != RoutExtModelSwitchErrorReasonLimit {
		t.Fatalf("truncation model=%d reason=%d", utf16Len(event.Model), utf16Len(event.Reason))
	}
	decoded, err := DecodeRoutExtModelSwitchErrorEvent(json.RawMessage(`{"type":"model-switch-error","agentId":"a1","model":"m","reason":"r"}`))
	if err != nil || decoded == nil || decoded.AgentID != "a1" {
		t.Fatalf("decode valid = %+v err=%v", decoded, err)
	}
	decoded, err = DecodeRoutExtModelSwitchErrorEvent(json.RawMessage(`{"type":"other"}`))
	if err != nil || decoded != nil {
		t.Fatalf("decode other type = %+v err=%v, want nil,nil", decoded, err)
	}
	if _, err := DecodeRoutExtModelSwitchErrorEvent(json.RawMessage(`{"type":"model-switch-error","agentId":"a1","model":"","reason":"r"}`)); err == nil {
		t.Fatal("empty model accepted")
	}
	// routine-thread-turn: projection only for routine turns.
	turn := RoutExtThreadTurnInput{AgentID: "a1", ThreadID: "th1", TurnID: "tu1", Status: "completed", Origin: "routine", Routine: true}
	compressed := NewRoutExtRoutineThreadTurnEvent(turn, "task-1")
	if compressed == nil {
		t.Fatal("routine turn did not project")
	}
	turn.Routine = false
	if NewRoutExtRoutineThreadTurnEvent(turn, "task-1") != nil {
		t.Fatal("non-routine turn projected")
	}
	current := compressed.RoutExtRoutineThreadTurnToCurrent()
	if current["type"] != "thread-turn-completed" || current["routine"] != true || current["taskId"] != "task-1" {
		t.Fatalf("to-current = %+v", current)
	}
	decodedTurn, err := DecodeRoutExtRoutineThreadTurnEvent(json.RawMessage(`{"type":"routine-thread-turn-completed","agentId":"a1","threadId":"th1","taskId":"task-1","turnId":"tu1","status":"completed","origin":"bogus"}`))
	if err == nil || decodedTurn != nil {
		t.Fatalf("bogus origin decoded = %+v err=%v", decodedTurn, err)
	}
	// library-folders event.
	if got := NewRoutExtLibraryFoldersChangedEvent(); got["type"] != "library-folders-changed" {
		t.Fatalf("library event = %+v", got)
	}
	decodedLib, err := DecodeRoutExtLibraryFoldersEvent(json.RawMessage(`{"type":"library-folders-changed"}`))
	if err != nil || decodedLib == nil {
		t.Fatalf("library decode = %+v err=%v", decodedLib, err)
	}
	// setting-link helpers.
	if itemType, ok := RoutExtSettingLinkItemType("agent.model"); !ok || itemType != "setting-link:agent.model" {
		t.Fatalf("setting link item type = %q ok=%v", itemType, ok)
	}
	if _, ok := RoutExtSettingLinkItemType("agent.nope"); ok {
		t.Fatal("unknown setting link accepted")
	}
	if scope, ok := RoutExtSettingLinkScope("agent.model"); !ok || scope != "agent" {
		t.Fatalf("scope = %q ok=%v", scope, ok)
	}
	if !RoutExtIsSettingLinkMarker("setting-link:general.theme") || RoutExtIsSettingLinkMarker("other:x") {
		t.Fatal("marker prefix check wrong")
	}
	// quiet-answer marker + large lists facts.
	if !RoutExtIsRoutineQuietAnswerItemType(RoutExtRoutineQuietAnswerItemType) {
		t.Fatal("quiet item type self-check failed")
	}
	if RoutExtNeedsLargeAgentLists(100) || !RoutExtNeedsLargeAgentLists(101) {
		t.Fatal("large-agent-lists limit wrong")
	}
	if RoutExtLargeAgentListsCloseReason != "Update OpenBot to connect to this server" {
		t.Fatalf("close reason = %q", RoutExtLargeAgentListsCloseReason)
	}
}
