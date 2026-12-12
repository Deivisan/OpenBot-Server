package turns

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// TestMain gates the stub ACP server: when the test binary is
// re-executed as the fake opencode (GO_TURNS_ACP_STUB=1) it runs the
// stub on stdio and never reaches the tests (the acp package's TestMain
// pattern).
func TestMain(m *testing.M) {
	if os.Getenv("GO_TURNS_ACP_STUB") == "1" {
		runStubACP()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Stub ACP server (mirrors internal/e2e/stub.go, plus a "fail" mode).
// Modes via GO_TURNS_STUB_MODE: "reply" (echo the prompt text back as
// agent_message_chunk chunks, then end_turn), "slow" (same as reply,
// but answers the prompt after 300ms — for the detached-turn tests),
// "hang" (never reply to session/prompt, for the interrupt test) and
// "fail" (answer session/prompt with a JSON-RPC error, for the
// failed-turn test).
// ---------------------------------------------------------------------------

func stubConfigOptions() []any {
	return []any{
		map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "opencode/test-model",
			"options": []any{
				map[string]any{"value": "opencode/test-model", "name": "Test Model"},
			}},
	}
}

func stubSessionNew() map[string]any {
	return map[string]any{
		"sessionId":     "turns-session-1",
		"configOptions": stubConfigOptions(),
	}
}

func stubUpdate(text string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": text},
		}},
	}
}

func stubPromptText(msg map[string]any) string {
	params, _ := msg["params"].(map[string]any)
	prompt, _ := params["prompt"].([]any)
	var parts []string
	for _, raw := range prompt {
		part, _ := raw.(map[string]any)
		switch part["type"] {
		case "text":
			if text, ok := part["text"].(string); ok {
				parts = append(parts, text)
			}
		case "image", "audio":
			// Mark non-text blocks so tests can prove they were sent:
			// the echo carries the marker instead of the block bytes.
			if mime, ok := part["mimeType"].(string); ok {
				typ, _ := part["type"].(string)
				parts = append(parts, "["+typ+":"+mime+"]")
			}
		}
	}
	return strings.Join(parts, "")
}

func runStubACP() {
	mode := os.Getenv("GO_TURNS_STUB_MODE")
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	write := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
	}
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		switch method {
		case "initialize":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": stubSessionNew()})
		case "session/prompt":
			if mode == "slow" {
				// A turn slower than the waiter's patience: the
				// reply arrives 300ms in, after a 50ms wait gave
				// up — the turn must still complete (bug #1).
				time.Sleep(300 * time.Millisecond)
			}
			switch mode {
			case "hang":
				continue
			case "fail":
				write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": "stub failure"}})
			case "narration-only":
				// Narration, one tool call, then the turn ends: a quiet
				// routine has no answer to persist (Bun suppresses it).
				write(stubUpdate("Checking the calendar."))
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"update": map[string]any{
					"sessionUpdate": "tool_call", "toolCallId": "sh-1", "name": "bash",
					"status": "pending", "rawInput": map[string]any{},
				}}})
				write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			case "narration":
				// Narration chunk, a tool call, then the final answer:
				// the quiet turn must persist only the answer.
				write(stubUpdate("I'll start by checking the workspace."))
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"update": map[string]any{
					"sessionUpdate": "tool_call", "toolCallId": "sh-1", "name": "bash",
					"status": "pending", "rawInput": map[string]any{},
				}}})
				write(stubUpdate("Running the helper."))
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"update": map[string]any{
					"sessionUpdate": "tool_call", "toolCallId": "sh-2", "name": "bash",
					"status": "pending", "rawInput": map[string]any{},
				}}})
				write(stubUpdate("The report."))
				// A late completion for the same call arrives after the answer
				// text; it must not wipe the answer (device 11:00 routine).
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"update": map[string]any{
					"sessionUpdate": "tool_call_update", "toolCallId": "sh-2", "name": "bash",
					"status": "completed", "rawOutput": map[string]any{"output": "ok"},
				}}})
				write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			default:
				text := stubPromptText(msg)
				half := len(text) / 2
				write(stubUpdate(text[:half]))
				write(stubUpdate(text[half:]))
				write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			}
		case "session/set_config_option":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": stubConfigOptions()}})
		case "session/cancel":
			// Notification; no reply.
		}
	}
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// turnsSchema is the Bun projection schema the driver writes, with the
// registry columns the real table carries (last_event_sequence,
// branch_source_*, routine_id) — the teamapi/e2e fixtures predate
// them, so this fixture carries the full shape.
const turnsSchema = `
CREATE TABLE projection_agents (
	agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
	updated_at TEXT, agent_json TEXT, sort_order INTEGER
);
CREATE TABLE projection_agent_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, legacy_task_id TEXT,
	origin TEXT, title TEXT, title_source TEXT, outcome TEXT, error TEXT,
	created_at TEXT, updated_at TEXT, archived_at TEXT,
	last_event_sequence INTEGER, branch_source_thread_id TEXT,
	branch_source_message_id TEXT, branch_through_message_id TEXT,
	routine_id TEXT
);
CREATE TABLE projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
	message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT,
	status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT,
	group_first INTEGER, group_id TEXT, turn_rank INTEGER,
	message_json TEXT, item_type TEXT, last_event_sequence INTEGER NOT NULL,
	PRIMARY KEY (thread_id, message_id)
);
`

func testStore(t *testing.T) *teamapi.SQLStore {
	t.Helper()
	s, _ := testStoreDB(t)
	return s
}

func testStoreDB(t *testing.T) (*teamapi.SQLStore, *store.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	for _, stmt := range strings.Split(turnsSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("fixture exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th1', 'opencode/test-model', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin","threadId":"th1"}', 1)`)
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at, last_event_sequence, branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		VALUES ('th1', 'a1', NULL, 'user', 'First chat', 'auto', NULL, NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL, 3, NULL, NULL, NULL, NULL)`)
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('th1', 'a1', 'First chat', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 3)`)
	return teamapi.NewSQLStore(db), db
}

// eventLog collects driver events in order.
type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) add(ev Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ev)
}

func (l *eventLog) ofType(typ string) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, ev := range l.events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (l *eventLog) types() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.events))
	for i, ev := range l.events {
		out[i] = ev.Type
	}
	return out
}

// newTestDriver builds a driver against the fixture store with the stub
// ACP client in the given mode.
func newTestDriver(t *testing.T, s *teamapi.SQLStore, mode string) (*Driver, *eventLog) {
	t.Helper()
	log := &eventLog{}
	d := New(Options{
		Version: "test",
		WorkDir: t.TempDir(),
		Store:   s,
		Emit:    log.add,
		Logf:    t.Logf,
		NewClient: func() *acp.Client {
			c := acp.New(os.Args[0], "test")
			c.Stderr = io.Discard
			c.Env = []string{"GO_TURNS_ACP_STUB=1", "GO_TURNS_STUB_MODE=" + mode}
			return c
		},
	})
	t.Cleanup(d.Close)
	return d, log
}

func strptr(s string) *string { return &s }

// newTestDriverFiles is newTestDriver with the file store wired, so
// turns can resolve attachment drafts.
func newTestDriverFiles(t *testing.T, s TurnStore, f *files.Store, mode string) (*Driver, *eventLog) {
	t.Helper()
	log := &eventLog{}
	d := New(Options{
		Version: "test",
		WorkDir: t.TempDir(),
		Store:   s,
		Files:   f,
		Emit:    log.add,
		Logf:    t.Logf,
		NewClient: func() *acp.Client {
			c := acp.New(os.Args[0], "test")
			c.Stderr = io.Discard
			c.Env = []string{"GO_TURNS_ACP_STUB=1", "GO_TURNS_STUB_MODE=" + mode}
			return c
		},
	})
	t.Cleanup(d.Close)
	return d, log
}

// stageDraft uploads payload through the file store and saves it as an
// attachment draft, returning the draft id.
func stageDraft(t *testing.T, f *files.Store, id, name, mime string, payload []byte) string {
	t.Helper()
	sum := sha256.Sum256(payload)
	replies := f.Control(map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": id,
		"name":       name,
		"size":       uint64(len(payload)),
		"mimeType":   mime,
		"sha256":     hex.EncodeToString(sum[:]),
	})
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got %v, want one file-ack", replies)
	}
	if replies := f.Chunk(files.EncodeChunk(id, 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v, want no reply", replies)
	}
	if replies := f.Control(map[string]any{"type": "file-complete", "transferId": id}); len(replies) != 0 {
		t.Fatalf("complete: got %v, want no reply", replies)
	}
	staged, ok := f.Staged(id)
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	summary, ferr := f.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	draftID, _ := summary["id"].(string)
	if draftID == "" {
		t.Fatal("summary has no id")
	}
	return draftID
}

// persistedUserMessage returns the persisted user message JSON for a
// turn id.
func persistedUserMessage(t *testing.T, s *teamapi.SQLStore, turnID string) map[string]any {
	t.Helper()
	rows, err := s.ListMessages(context.Background(), "th1", nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, row := range rows {
		if row.MessageID != turnID || row.Author != "user" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
			t.Fatalf("message JSON: %v", err)
		}
		return msg
	}
	t.Fatalf("user message %q not persisted", turnID)
	return nil
}

// ---------------------------------------------------------------------------
// Turns
// ---------------------------------------------------------------------------

func TestStartTurnCompleted(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "reply")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "hello world")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusCompleted {
		t.Fatalf("status = %q, want completed (err %v)", result.Status, result.Err)
	}
	if result.Text != "hello world" {
		t.Fatalf("reply = %q, want %q", result.Text, "hello world")
	}

	// Events: turn-started, two chunks spelling the reply, completed.
	chunks := log.ofType("agent_message_chunk")
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2 (%v)", len(chunks), log.types())
	}
	if chunks[0].Text+chunks[1].Text != "hello world" {
		t.Fatalf("chunks = %q + %q, want the reply", chunks[0].Text, chunks[1].Text)
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Status != StatusCompleted {
		t.Fatalf("turn-completed = %+v, want one completed", completed)
	}
	if len(log.ofType("turn-started")) != 1 {
		t.Fatalf("turn-started events = %v, want 1", log.types())
	}

	// Persistence: the user message (id == turn id) and the assistant
	// answer (id == turn id + ":assistant") are in the thread, and the
	// active turn is cleared.
	rows, err := s.ListMessages(ctx, "th1", nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	authors := map[string]bool{}
	for _, row := range rows {
		authors[row.Author+":"+row.MessageID] = true
	}
	if !authors["user:"+turnID] {
		t.Fatalf("user message %q missing in %+v", turnID, rows)
	}
	if !authors["assistant:"+turnID+":assistant"] {
		t.Fatalf("assistant message %q missing in %+v", turnID+":assistant", rows)
	}
	if _, active, err := s.ThreadMeta(ctx, "a1", "th1"); err != nil {
		t.Fatalf("ThreadMeta: %v", err)
	} else if active != nil {
		t.Fatalf("active turn = %q, want cleared", *active)
	}
}

// TestStartTurnRoutineEvent: a turn started with RunOptions.Routine
// carries Routine on its turn-completed event (for the push producer),
// Quiet stays false, and the wire map does not gain a routine field.
func TestStartTurnRoutineEvent(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "reply")
	ctx := context.Background()

	turnID, err := d.StartTurnWithOptions(ctx, "a1", "th1", "hello world", RunOptions{Routine: true})
	if err != nil {
		t.Fatalf("StartTurnWithOptions: %v", err)
	}
	if _, err := d.Wait(ctx, "a1", turnID); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 {
		t.Fatalf("turn-completed = %v, want 1", log.types())
	}
	if !completed[0].Routine {
		t.Fatal("turn-completed Routine = false, want true")
	}
	if completed[0].Quiet {
		t.Fatal("turn-completed Quiet = true, want false for a manual routine run")
	}
	if _, ok := completed[0].Map()["routine"]; ok {
		t.Fatal("wire map has a routine field, want none (no contract field)")
	}

	// A plain turn has Routine false.
	d2, log2 := newTestDriver(t, s, "reply")
	turnID2, err := d2.StartTurn(ctx, "a1", "th1", "hello again")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if _, err := d2.Wait(ctx, "a1", turnID2); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if plain := log2.ofType("turn-completed"); len(plain) != 1 || plain[0].Routine {
		t.Fatalf("plain turn-completed = %+v, want one with Routine=false", plain)
	}
}

// TestStartTurnOriginEvent: every turn carries its origin
// (AgentTurnOrigin) on turn-started and turn-completed, and
// answersUser only on the turn-completed of an agent-origin turn
// that answers the user. The default is "user"; routines run with
// "routine". The wire map carries `origin` on both event types and
// `answersUser` only on turn-completed, only when true.
func TestStartTurnOriginEvent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	// Default turn: origin "user" on both events, no answersUser.
	d, log := newTestDriver(t, s, "reply")
	turnID, err := d.StartTurn(ctx, "a1", "th1", "hello world")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if _, err := d.Wait(ctx, "a1", turnID); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	started := log.ofType("turn-started")
	if len(started) != 1 || started[0].Origin != OriginUser {
		t.Fatalf("turn-started = %+v, want one with Origin user", started)
	}
	if got := started[0].Map()["origin"]; got != OriginUser {
		t.Fatalf("turn-started wire origin = %v, want user", got)
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Origin != OriginUser {
		t.Fatalf("turn-completed = %+v, want one with Origin user", completed)
	}
	if got := completed[0].Map()["origin"]; got != OriginUser {
		t.Fatalf("turn-completed wire origin = %v, want user", got)
	}
	if _, ok := completed[0].Map()["answersUser"]; ok {
		t.Fatal("turn-completed wire has answersUser, want none for a user turn")
	}

	// Teammate turn: origin "agent", no answersUser.
	d2, log2 := newTestDriver(t, s, "reply")
	turnID2, err := d2.StartTurnWithOptions(ctx, "a1", "th1", "hello again", RunOptions{Origin: OriginAgent})
	if err != nil {
		t.Fatalf("StartTurnWithOptions: %v", err)
	}
	if _, err := d2.Wait(ctx, "a1", turnID2); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	agent := log2.ofType("turn-completed")
	if len(agent) != 1 || agent[0].Origin != OriginAgent || agent[0].AnswersUser {
		t.Fatalf("turn-completed = %+v, want one agent turn without answersUser", agent)
	}
	if got := agent[0].Map()["origin"]; got != "bot" {
		// Wire enum maps the internal agent origin to "bot".
		t.Fatalf("wire origin = %v, want bot", got)
	}
	if _, ok := agent[0].Map()["answersUser"]; ok {
		t.Fatal("wire has answersUser, want none when the turn does not answer the user")
	}

	// The final turn of a teammate chain: origin "agent" with
	// answersUser — the wire carries it on turn-completed only.
	d3, log3 := newTestDriver(t, s, "reply")
	turnID3, err := d3.StartTurnWithOptions(ctx, "a1", "th1", "final answer", RunOptions{Origin: OriginAgent, AnswersUser: true})
	if err != nil {
		t.Fatalf("StartTurnWithOptions: %v", err)
	}
	if _, err := d3.Wait(ctx, "a1", turnID3); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	answer := log3.ofType("turn-completed")
	if len(answer) != 1 || answer[0].Origin != OriginAgent || !answer[0].AnswersUser {
		t.Fatalf("turn-completed = %+v, want one agent turn with answersUser", answer)
	}
	if got := answer[0].Map()["answersUser"]; got != true {
		t.Fatalf("wire answersUser = %v, want true", got)
	}
	if _, ok := log3.ofType("turn-started")[0].Map()["answersUser"]; ok {
		t.Fatal("turn-started wire has answersUser, want it only on turn-completed")
	}

	// Routine turn (manual test run, not quiet): origin "routine".
	d4, log4 := newTestDriver(t, s, "reply")
	run := routines.RunContext{
		Routine: routines.Routine{ID: "r1", AgentID: strptr("a1"), Instruction: "routine work"},
		RunID:   "run-1",
		Kind:    "manual",
		Quiet:   false,
	}
	if err := d4.Execute(ctx, run); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	routine := log4.ofType("turn-completed")
	if len(routine) != 1 || routine[0].Origin != OriginRoutine || !routine[0].Routine {
		t.Fatalf("turn-completed = %+v, want one routine turn with Origin routine", routine)
	}
	if got := routine[0].Map()["origin"]; got != OriginRoutine {
		t.Fatalf("wire origin = %v, want routine", got)
	}
}

func TestStartTurnBusyAndInterrupt(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "hang")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "first")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if _, err := d.StartTurn(ctx, "a1", "th1", "second"); !errors.Is(err, ErrTurnBusy) {
		t.Fatalf("second StartTurn err = %v, want ErrTurnBusy", err)
	}
	if !d.Interrupt("a1") {
		t.Fatal("Interrupt = false, want true while a turn runs")
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	if d.Interrupt("a1") {
		t.Error("Interrupt after the turn ended = true, want false")
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Status != StatusInterrupted {
		t.Fatalf("turn-completed = %+v, want one interrupted", completed)
	}
}

// TestWaitTimeoutDoesNotCancelTurn is the bug #1 regression test: a
// waiter that stops waiting must not kill the turn. The "hang" stub
// never answers, so the turn would run until its own deadline; the
// test proves it is still alive after the wait gave up (an explicit
// Interrupt still cancels it).
func TestWaitTimeoutDoesNotCancelTurn(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "first")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := d.Wait(waitCtx, "a1", turnID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait err = %v, want context.DeadlineExceeded", err)
	}
	// The turn survived the wait: an explicit interrupt still finds
	// it running, and the outcome is interrupted.
	if !d.Interrupt("a1") {
		t.Fatal("Interrupt after a timed-out wait = false, want true: the wait cancelled the turn")
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
}

// TestTurnCompletesAfterWaitGivesUp is the bug #1 end-to-end
// regression: a turn slower than the waiter's patience still
// completes with its reply — the waiter leaving does not discard
// the work. The "slow" stub answers the prompt after 300ms; the
// first wait gives up at 50ms, the second reads the completed turn.
func TestTurnCompletesAfterWaitGivesUp(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "slow")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "hello slow")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := d.Wait(waitCtx, "a1", turnID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait err = %v, want context.DeadlineExceeded", err)
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusCompleted {
		t.Fatalf("status = %q, want completed (err %v)", result.Status, result.Err)
	}
	if result.Text != "hello slow" {
		t.Fatalf("reply = %q, want %q", result.Text, "hello slow")
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Status != StatusCompleted {
		t.Fatalf("turn-completed = %+v, want one completed", completed)
	}
}

// TestCloseCancelsTurn: driver shutdown still ends an in-flight turn —
// the detached turn context must not make turns immortal.
func TestCloseCancelsTurn(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "hang")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "first")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	d.Close()
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Status != StatusInterrupted {
		t.Fatalf("turn-completed = %+v, want one interrupted", completed)
	}
}

func TestStartTurnFailed(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "fail")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "boom")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusFailed {
		t.Fatalf("status = %q, want failed", result.Status)
	}
	if result.Err == nil {
		t.Fatal("failed turn has nil Err")
	}
	// The failure emits the `error` retry frame plus turn-completed.
	errs := log.ofType("error")
	if len(errs) != 1 {
		t.Fatalf("error events = %d, want 1 (%v)", len(errs), log.types())
	}
	if errs[0].Code != "turn_failed" || errs[0].Retry == nil {
		t.Fatalf("error event = %+v, want code turn_failed with a retry card", errs[0])
	}
	// Wire shape (device regression): the contract `error` event
	// requires a string `message`; emitting the harness `text` key
	// made the client reject the frame as malformed and drop the
	// peer on every failed turn.
	wire := errs[0].Map()
	if wire["message"] != errs[0].Text || wire["message"] == "" {
		t.Fatalf("error wire message = %v, want the event text %q", wire["message"], errs[0].Text)
	}
	if _, present := wire["text"]; present {
		t.Fatalf("error wire carries harness text key: %v", wire)
	}
	if wire["code"] != "turn_failed" {
		t.Fatalf("error wire code = %v, want turn_failed", wire["code"])
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || completed[0].Status != StatusFailed {
		t.Fatalf("turn-completed = %+v, want one failed", completed)
	}
}

func TestStartTurnValidation(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	if _, err := d.StartTurn(ctx, "a1", "th1", "   "); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("empty text err = %v, want ErrInvalidText", err)
	}
	if _, err := d.StartTurn(ctx, "nope", "th1", "hi"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unknown agent err = %v, want ErrAgentNotFound", err)
	}
	if _, err := d.Wait(ctx, "a1", "no-such-turn"); !errors.Is(err, ErrTurnNotFound) {
		t.Fatalf("unknown turn err = %v, want ErrTurnNotFound", err)
	}
}

func TestRunOnceAgent(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	reply, status, err := d.RunOnce(ctx, "a1", "th1", "ping", RunOptions{})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if status != StatusCompleted || reply != "ping" {
		t.Fatalf("RunOnce = (%q, %q), want (ping, completed)", reply, status)
	}
	reply, err = d.RunOnceAgent(ctx, "a1", "ping2", RunOptions{})
	if err != nil {
		t.Fatalf("RunOnceAgent: %v", err)
	}
	if reply != "ping2" {
		t.Fatalf("RunOnceAgent reply = %q, want ping2", reply)
	}
}

// ---------------------------------------------------------------------------
// Tasks
// ---------------------------------------------------------------------------

func TestStartTaskSendStop(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	task, err := d.StartTask(ctx, "a1", "first line\nsecond line", "")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if task.ID == "" || task.ThreadID == "" {
		t.Fatalf("task = %+v, want ids", task)
	}
	if !strings.HasPrefix(task.ThreadID, "openbot-thread-") {
		t.Fatalf("thread %q, want openbot-thread- prefix", task.ThreadID)
	}
	if task.Title != "first line" {
		t.Fatalf("title = %q, want first line", task.Title)
	}
	if task.State != "idle" {
		t.Fatalf("state = %q, want idle (the first turn finished)", task.State)
	}
	// The agent now points at the new thread.
	if threadID, err := s.RequireAgent(ctx, "a1"); err != nil || threadID != task.ThreadID {
		t.Fatalf("agent thread = %q (%v), want %q", threadID, err, task.ThreadID)
	}

	receipt, err := d.SendTask(ctx, "a1", task.ID, "follow up", "")
	if err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	deliveries, _ := receipt["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != StatusCompleted {
		t.Fatalf("delivery = %+v, want status completed", delivery)
	}

	if err := d.StopTask(ctx, "a1", task.ID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	if err := d.StopTask(ctx, "a1", "no-such-task"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("unknown task StopTask err = %v, want ErrTaskNotFound", err)
	}
	if _, err := d.SendTask(ctx, "nope", task.ID, "hi", ""); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unknown agent SendTask err = %v, want ErrAgentNotFound", err)
	}
}

func TestQuietRoutineKeepsOnlyTheFinalAnswer(t *testing.T) {
	s, db := testStoreDB(t)
	d, _ := newTestDriver(t, s, "narration")
	reply, status, err := d.RunOnce(context.Background(), "a1", "th1", "routine instruction", RunOptions{Quiet: true, Routine: true})
	if err != nil || status != StatusCompleted || reply != "The report." {
		t.Fatalf("quiet narration turn: reply=%q status=%q err=%v", reply, status, err)
	}
	rows, err := db.Query(context.Background(),
		"SELECT message_json, item_type FROM projection_thread_messages WHERE thread_id = 'th1' AND author = 'assistant' ORDER BY ordinal DESC LIMIT 1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("assistant row: %v", err)
	}
	var stored map[string]any
	rawJSON, _ := rows[0]["message_json"].(string)
	if err := json.Unmarshal([]byte(rawJSON), &stored); err != nil {
		t.Fatal(err)
	}
	itemType, _ := rows[0]["item_type"].(string)
	if stored["text"] != "The report." || itemType != "routine_quiet_answer" {
		t.Fatalf("persisted quiet answer = %v / %v", stored["text"], itemType)
	}
}

func TestQuietRoutineNarrationOnlyPersistsNothing(t *testing.T) {
	s, db := testStoreDB(t)
	d, _ := newTestDriver(t, s, "narration-only")
	reply, status, err := d.RunOnce(context.Background(), "a1", "th1", "routine instruction", RunOptions{Quiet: true, Routine: true})
	if err != nil || status != StatusCompleted || reply != "" {
		t.Fatalf("narration-only turn: reply=%q status=%q err=%v", reply, status, err)
	}
	rows, err := db.Query(context.Background(),
		"SELECT message_id FROM projection_thread_messages WHERE thread_id = 'th1' AND author = 'assistant'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("assistant rows = %d, want 0 (narration suppressed)", len(rows))
	}
}

func TestSendMessage(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	turnID, status, reply, err := d.SendMessage(ctx, "a1", "hello", 0)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if status != StatusCompleted || reply != "hello" || turnID == "" {
		t.Fatalf("SendMessage = (%q, %q, %q), want (id, completed, hello)", turnID, status, reply)
	}
	if _, _, _, err := d.SendMessage(ctx, "nope", "hello", 0); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unknown agent SendMessage err = %v, want ErrAgentNotFound", err)
	}
}

// TestSendMessageLandsInCurrentThread pins the thread selection: a
// plain agent send must land in the agent's CURRENT thread
// (projection_agents.thread_id, what the app's main chat reads),
// not the newest registry task — when they diverge (device:
// Deivinho Home), replies split into side topics.
func TestSendMessageLandsInCurrentThread(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	for _, stmt := range strings.Split(turnsSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("fixture exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th-main', 'opencode/test-model', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin","threadId":"th-main"}', 1)`)
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at, last_event_sequence, branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		VALUES ('th-main', 'a1', NULL, 'user', 'Main', 'auto', NULL, NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL, 3, NULL, NULL, NULL, NULL),
		       ('th-newer', 'a1', NULL, 'user', 'Newer task', 'auto', NULL, NULL, '2026-12-08T01:00:00Z', '2026-12-08T01:00:00Z', NULL, 3, NULL, NULL, NULL, NULL)`)
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('th-main', 'a1', 'Main', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 3),
		       ('th-newer', 'a1', 'Newer task', NULL, '2026-12-08T01:00:00Z', '2026-12-08T01:00:00Z', 3)`)

	s := teamapi.NewSQLStore(db)
	d, _ := newTestDriver(t, s, "reply")
	if _, status, _, err := d.SendMessage(ctx, "a1", "hello main", 0); err != nil || status != StatusCompleted {
		t.Fatalf("SendMessage = (%q, %v), want completed", status, err)
	}
	count := func(threadID string) int {
		rows, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM projection_thread_messages WHERE thread_id = ?", threadID)
		if err != nil || len(rows) == 0 {
			t.Fatalf("count messages in %s: %v", threadID, err)
		}
		switch n := rows[0]["n"].(type) {
		case int64:
			return int(n)
		case float64:
			return int(n)
		}
		return 0
	}
	if got := count("th-main"); got != 2 {
		t.Fatalf("main thread messages = %d, want 2 (user+assistant)", got)
	}
	if got := count("th-newer"); got != 0 {
		t.Fatalf("newer task thread messages = %d, want 0 (send must land in current thread)", got)
	}
}

// SendMessageToThread runs the turn on the given thread instead of
// the agent's first task thread: the messaging link thread is a
// plain projection_threads row (no task registry row), and the
// user message must land in it, not in the first task thread.
func TestSendMessageToThread(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	// The first link adopts th1; the second key gets a fresh
	// thread with no task registry row.
	if _, err := s.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "dm", Title: "Deivi",
	}); err != nil {
		t.Fatalf("EnsureMessagingLink dm: %v", err)
	}
	link, err := s.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "t5", Title: "Topic 5",
	})
	if err != nil {
		t.Fatalf("EnsureMessagingLink t5: %v", err)
	}
	if link.ThreadID == "th1" {
		t.Fatalf("link thread = th1, want a fresh thread for the second key")
	}
	turnID, status, reply, err := d.SendMessageToThread(ctx, "a1", link.ThreadID, "hello", 0)
	if err != nil {
		t.Fatalf("SendMessageToThread: %v", err)
	}
	if status != StatusCompleted || reply != "hello" || turnID == "" {
		t.Fatalf("SendMessageToThread = (%q, %q, %q), want (id, completed, hello)", turnID, status, reply)
	}
	rows, err := s.ListMessages(ctx, link.ThreadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Author == "user" && strings.Contains(row.MessageJSON, "hello") {
			found = true
		}
	}
	if !found {
		t.Fatalf("messages in %s = %+v, want the user hello in the link thread", link.ThreadID, rows)
	}
}

// ---------------------------------------------------------------------------
// Messages with attachments
// ---------------------------------------------------------------------------

func TestSendMessageWithFiles(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	textID := stageDraft(t, f, "t1", "nota.txt", "text/plain", []byte("hello attachment"))
	imgID := stageDraft(t, f, "t2", "photo.png", "image/png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})

	turnID, status, reply, err := d.SendMessageWithFiles(ctx, "a1", "look at these", []string{textID, imgID}, 0)
	if err != nil {
		t.Fatalf("SendMessageWithFiles: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	// The stub echoes the prompt: the attached-files list, the
	// local-file reference for the text file and the image marker.
	for _, want := range []string{
		"look at these",
		"Attached local files:",
		"- nota.txt: ",
		"- photo.png: ",
		"Attached local file: ",
		"[image:image/png]",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply = %q, want it to contain %q", reply, want)
		}
	}
	// Persistence: the user message carries the original text plus
	// both attachment summaries.
	msg := persistedUserMessage(t, s, turnID)
	if msg["text"] != "look at these" {
		t.Fatalf("persisted text = %v, want the user text without the header", msg["text"])
	}
	atts, _ := msg["attachments"].([]any)
	if len(atts) != 2 {
		t.Fatalf("persisted attachments = %v, want 2", msg["attachments"])
	}
	names := map[string]bool{}
	for _, raw := range atts {
		m, _ := raw.(map[string]any)
		names[m["name"].(string)] = true
	}
	if !names["nota.txt"] || !names["photo.png"] {
		t.Fatalf("persisted attachment names = %v, want nota.txt + photo.png", names)
	}
	// A duplicate draft id resolves once.
	turnID2, _, _, err := d.SendMessageWithFiles(ctx, "a1", "again", []string{textID, textID}, 0)
	if err != nil {
		t.Fatalf("duplicate drafts SendMessageWithFiles: %v", err)
	}
	msg2 := persistedUserMessage(t, s, turnID2)
	if atts2, _ := msg2["attachments"].([]any); len(atts2) != 1 {
		t.Fatalf("duplicate drafts persisted attachments = %v, want 1", msg2["attachments"])
	}
}

func TestSendMessageWithFilesEmptyText(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "t1", "nota.txt", "text/plain", []byte("hello attachment"))
	_, status, reply, err := d.SendMessageWithFiles(ctx, "a1", "", []string{id}, 0)
	if err != nil {
		t.Fatalf("empty text SendMessageWithFiles: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	if !strings.Contains(reply, "The user shared attached local files.") {
		t.Fatalf("reply = %q, want the attachments-only line", reply)
	}
}

func TestSendMessageWithFilesUnknownDraft(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	if _, _, _, err := d.SendMessageWithFiles(ctx, "a1", "hi", []string{"nope"}, 0); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("unknown draft err = %v, want ErrAttachmentNotFound", err)
	}
	// No turn was created: the agent is still idle.
	if _, _, _, err := d.SendMessage(ctx, "a1", "hi", 0); err != nil {
		t.Fatalf("agent should still be idle: %v", err)
	}
}

func TestSendMessageWithFilesHashMismatch(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "t1", "x.bin", "application/octet-stream", []byte("abcd"))
	staged, ok := f.Attachment(id)
	if !ok {
		t.Fatal("attachment: draft not found")
	}
	if err := os.WriteFile(staged.Path, []byte("wxyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := d.SendMessageWithFiles(ctx, "a1", "hi", []string{id}, 0); !errors.Is(err, ErrAttachmentHashMismatch) {
		t.Fatalf("tampered draft err = %v, want ErrAttachmentHashMismatch", err)
	}
}

func TestSendMessageWithFilesNoStore(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	if _, _, _, err := d.SendMessageWithFiles(ctx, "a1", "hi", []string{"x"}, 0); !errors.Is(err, ErrAttachmentsUnavailable) {
		t.Fatalf("no store err = %v, want ErrAttachmentsUnavailable", err)
	}
}

func TestSendMessageWithFilesMediaBudgetFallback(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	old := maxPromptMediaBase64Bytes
	maxPromptMediaBase64Bytes = 10
	t.Cleanup(func() { maxPromptMediaBase64Bytes = old })

	id := stageDraft(t, f, "t1", "photo.png", "image/png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	_, status, reply, err := d.SendMessageWithFiles(ctx, "a1", "look", []string{id}, 0)
	if err != nil {
		t.Fatalf("SendMessageWithFiles: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	if strings.Contains(reply, "[image:image/png]") {
		t.Fatalf("reply = %q, want no image block past the budget", reply)
	}
	if !strings.Contains(reply, "Attached local file: ") {
		t.Fatalf("reply = %q, want the text reference fallback", reply)
	}
}

func TestSendMessageWithFilesChunkedLarge(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	payload := make([]byte, 2*1024*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	sum := sha256.Sum256(payload)
	replies := f.Control(map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": "big",
		"name":       "big.bin",
		"size":       uint64(len(payload)),
		"mimeType":   "application/octet-stream",
		"sha256":     hex.EncodeToString(sum[:]),
	})
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got %v, want one file-ack", replies)
	}
	const chunk = 256 * 1024
	for off := 0; off < len(payload); off += chunk {
		end := off + chunk
		if end > len(payload) {
			end = len(payload)
		}
		replies := f.Chunk(files.EncodeChunk("big", uint64(off), payload[off:end]))
		// Acks fire every 1 MiB: the chunks ending at 1 MiB and 2 MiB ack.
		if end%(1024*1024) == 0 {
			if len(replies) != 1 || replies[0]["type"] != "file-ack" || replies[0]["receivedThrough"] != uint64(end) {
				t.Fatalf("chunk at %d: got %v, want one file-ack through %d", off, replies, end)
			}
		} else if len(replies) != 0 {
			t.Fatalf("chunk at %d: got %v, want no reply", off, replies)
		}
	}
	if replies := f.Control(map[string]any{"type": "file-complete", "transferId": "big"}); len(replies) != 0 {
		t.Fatalf("complete: got %v, want no reply", replies)
	}
	staged, ok := f.Staged("big")
	if !ok {
		t.Fatal("staged: large upload not staged")
	}
	summary, ferr := f.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	id, _ := summary["id"].(string)

	turnID, status, reply, err := d.SendMessageWithFiles(ctx, "a1", "big file", []string{id}, 0)
	if err != nil {
		t.Fatalf("SendMessageWithFiles: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	if !strings.Contains(reply, "- big.bin: ") {
		t.Fatalf("reply = %q, want the big file reference", reply)
	}
	msg := persistedUserMessage(t, s, turnID)
	atts, _ := msg["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
	m, _ := atts[0].(map[string]any)
	if m["size"] != float64(len(payload)) {
		t.Fatalf("persisted size = %v, want %d", m["size"], len(payload))
	}
}

// ---------------------------------------------------------------------------
// Queue
// ---------------------------------------------------------------------------

func TestSendTaskEnqueuesWhenBusy(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	// No hooks: no drain worker starts, so the queued delivery stays
	// put for the assertions below (the drain path is covered by
	// TestQueueRunnerAndDrain in reply mode).
	d.AttachQueue(rt, nil)

	// A hanging turn holds the agent slot.
	turnID, err := d.StartTurn(ctx, "a1", "th1", "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	taskID, _, err := s.CreateTask(ctx, "a1", "queued task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	receipt, err := d.SendTask(ctx, "a1", taskID, "hello behind", "")
	if err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	deliveries, _ := receipt["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != "queued" || delivery["position"] != 1 {
		t.Fatalf("delivery = %+v, want queued at position 1", delivery)
	}

	// The delivery stays queued while the turn runs; interrupting the
	// turn does not drain it without a worker.
	if !d.Interrupt("a1") {
		t.Fatal("Interrupt = false, want true")
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	list, err := d.QueueList(ctx, "a1")
	if err != nil {
		t.Fatalf("QueueList: %v", err)
	}
	ql, ok := list.(queue.ThreadQueueList)
	if !ok {
		t.Fatalf("QueueList = %T, want ThreadQueueList", list)
	}
	if len(ql.Threads) != 1 || len(ql.Threads[0].Deliveries) != 1 {
		t.Fatalf("QueueList = %+v, want one delivery still queued", ql)
	}
}

func TestStopTaskCancelsQueuedMessages(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	var mu sync.Mutex
	var changed []queue.Snapshot
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{OnQueueChanged: func(_ context.Context, _ string, snap queue.Snapshot) {
			mu.Lock()
			changed = append(changed, snap)
			mu.Unlock()
		}}
	})

	taskA, threadA, err := s.CreateTask(ctx, "a1", "task a")
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	taskB, _, err := s.CreateTask(ctx, "a1", "task b")
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}
	// A hanging turn holds the agent slot on task A's thread.
	turnID, err := d.StartTurn(ctx, "a1", threadA, "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	receiptA1, err := d.SendTask(ctx, "a1", taskA, "one behind", "")
	if err != nil {
		t.Fatalf("SendTask A1: %v", err)
	}
	if _, err := d.SendTask(ctx, "a1", taskA, "two behind", ""); err != nil {
		t.Fatalf("SendTask A2: %v", err)
	}
	receiptB, err := d.SendTask(ctx, "a1", taskB, "other task", "")
	if err != nil {
		t.Fatalf("SendTask B: %v", err)
	}
	_ = receiptA1
	if got := len(rt.Snapshot(ctx, "a1").Deliveries); got != 3 {
		t.Fatalf("want 3 queued deliveries, got %d", got)
	}

	if err := d.StopTask(ctx, "a1", taskA); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	// Task A's queued messages are gone; task B's is untouched.
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 1 {
		t.Fatalf("want 1 delivery left, got %d", len(snap.Deliveries))
	}
	if snap.Deliveries[0].MessageID != receiptB["messageId"] {
		t.Fatalf("remaining delivery = %q, want task B's %q", snap.Deliveries[0].MessageID, receiptB["messageId"])
	}
	// The stop emitted exactly one more queue-changed (three came
	// from the enqueues) with the fresh snapshot.
	mu.Lock()
	defer mu.Unlock()
	if len(changed) != 4 {
		t.Fatalf("queue-changed emissions = %d, want 4", len(changed))
	}
	if len(changed[3].Deliveries) != 1 {
		t.Fatalf("last snapshot = %d deliveries, want 1", len(changed[3].Deliveries))
	}
}

func TestStopTaskWithoutTurnCancelsQueue(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskA, threadA, err := s.CreateTask(ctx, "a1", "task a")
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	taskB, threadB, err := s.CreateTask(ctx, "a1", "task b")
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}
	// No turn running: the entries sit queued (no worker attached).
	for id, thread := range map[string]string{"d-a1": threadA, "d-a2": threadA, "d-b1": threadB} {
		e := queue.NewEntry(id, "m-"+id, "hi "+id, nil)
		e.ThreadID = thread
		rt.Enqueue(ctx, "a1", e)
	}
	if got := len(rt.Snapshot(ctx, "a1").Deliveries); got != 3 {
		t.Fatalf("want 3 queued deliveries, got %d", got)
	}

	if err := d.StopTask(ctx, "a1", taskA); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d-b1" {
		t.Fatalf("snapshot = %+v, want only d-b1", snap.Deliveries)
	}
	// Stopping the other task now clears the line.
	if err := d.StopTask(ctx, "a1", taskB); err != nil {
		t.Fatalf("StopTask B: %v", err)
	}
	if got := len(rt.Snapshot(ctx, "a1").Deliveries); got != 0 {
		t.Fatalf("want an empty queue, got %d", got)
	}
}

func TestQueueRunnerAndDrain(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	// The Runner runs one entry end to end.
	entry := queue.NewEntry("d-1", "m-1", "queued hello", nil)
	result := d.RunTurn(ctx, "a1", entry)
	if result.Err != nil {
		t.Fatalf("RunTurn: %v", result.Err)
	}
	if result.TurnID == "" {
		t.Fatal("RunTurn returned an empty turn id")
	}
	d.CancelTurn(ctx, "a1") // no turn running: a no-op
	d.ShutdownAgent(ctx, "a1")

	// The drain worker picks a queued entry up and runs it.
	entry2 := queue.NewEntry("d-2", "m-2", "drain me", nil)
	if pos := rt.Enqueue(ctx, "a1", entry2); pos != 1 {
		t.Fatalf("Enqueue position = %d, want 1", pos)
	}
	d.EnsureQueueWorker(ctx, "a1")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(rt.Snapshot(ctx, "a1").Deliveries) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := rt.Snapshot(ctx, "a1").Deliveries; len(got) != 0 {
		t.Fatalf("queue still holds %d deliveries after the drain", len(got))
	}
	rows, err := s.ListMessages(ctx, "th1", nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Author == "assistant" && strings.Contains(row.MessageJSON, "drain me") {
			found = true
		}
	}
	if !found {
		t.Fatalf("drained turn answer missing in %+v", rows)
	}
}

// summaryJSON returns the attachment summary wire JSON for a staged draft.
func summaryJSON(t *testing.T, f *files.Store, id string) json.RawMessage {
	t.Helper()
	summary, ok := f.Summary(id)
	if !ok {
		t.Fatalf("Summary(%q) missing", id)
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	return raw
}

// rpcErrCode extracts the team API code and status of an error.
func rpcErrCode(t *testing.T, err error) (string, int) {
	t.Helper()
	var rpcErr *teamapi.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("err = %v (%T), want a *teamapi.Error", err, err)
	}
	return rpcErr.Code, rpcErr.Status
}

// attachmentIDs returns the ids of an entry's attachment summaries.
func attachmentIDs(t *testing.T, e queue.Entry) []string {
	t.Helper()
	ids := make([]string, 0, len(e.Attachments))
	for _, raw := range e.Attachments {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("summary JSON: %v", err)
		}
		id, _ := obj["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestQueueUpdate(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	oldID := stageDraft(t, f, "u1", "old.txt", "text/plain", []byte("old file"))
	newID := stageDraft(t, f, "u2", "new.txt", "text/plain", []byte("new file"))

	entry := queue.NewEntry("d-1", "m-1", "original", nil)
	entry.Attachments = []json.RawMessage{summaryJSON(t, f, oldID)}
	entry.AttachmentDraftIDs = []string{oldID}
	rt.Enqueue(ctx, "a1", entry)

	// Keep the old attachment, add the new draft.
	if err := d.QueueUpdate(ctx, "a1", "d-1", "edited", []string{oldID}, []string{newID}); err != nil {
		t.Fatalf("QueueUpdate: %v", err)
	}
	got, ok := rt.Get(ctx, "a1", "d-1")
	if !ok {
		t.Fatal("updated entry missing from the queue")
	}
	if got.Text != "edited" {
		t.Fatalf("text = %q, want edited", got.Text)
	}
	if ids := attachmentIDs(t, got); len(ids) != 2 || ids[0] != oldID || ids[1] != newID {
		t.Fatalf("attachment ids = %v, want [%s %s]", ids, oldID, newID)
	}
	if len(got.AttachmentDraftIDs) != 2 || got.AttachmentDraftIDs[0] != oldID || got.AttachmentDraftIDs[1] != newID {
		t.Fatalf("draft ids = %v, want [%s %s]", got.AttachmentDraftIDs, oldID, newID)
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if drafts, _ := body["attachmentDraftIds"].([]any); len(drafts) != 2 {
		t.Fatalf("replay body drafts = %v, want 2", body["attachmentDraftIds"])
	}

	// A rejected update leaves the entry intact.
	intact := func(t *testing.T) {
		t.Helper()
		got, _ := rt.Get(ctx, "a1", "d-1")
		if got.Text != "edited" || len(got.Attachments) != 2 || len(got.AttachmentDraftIDs) != 2 {
			t.Fatalf("entry changed by a rejected update: %+v", got)
		}
	}
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", []string{oldID, oldID}, nil); err == nil {
		t.Error("duplicate keep ids: want an error")
	} else if code, _ := rpcErrCode(t, err); code != "invalid_request" {
		t.Errorf("duplicate keep code = %q, want invalid_request", code)
	}
	intact(t)
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", nil, []string{newID, newID}); err == nil {
		t.Error("duplicate draft ids: want an error")
	} else if code, _ := rpcErrCode(t, err); code != "invalid_request" {
		t.Errorf("duplicate drafts code = %q, want invalid_request", code)
	}
	intact(t)
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", []string{"nope"}, nil); err == nil {
		t.Error("unknown keep id: want an error")
	} else if code, _ := rpcErrCode(t, err); code != "invalid_request" {
		t.Errorf("unknown keep code = %q, want invalid_request", code)
	}
	intact(t)
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", nil, []string{"nope"}); err == nil {
		t.Error("unknown draft: want an error")
	} else if code, status := rpcErrCode(t, err); code != "attachment_not_found" || status != 404 {
		t.Errorf("unknown draft = %q/%d, want attachment_not_found/404", code, status)
	}
	intact(t)

	// A tampered draft file fails the hash check and changes nothing.
	// stageDraft already saved the upload as an attachment, so the
	// staged upload is gone — tamper through the saved attachment.
	badID := stageDraft(t, f, "u3", "bad.txt", "text/plain", []byte("good file"))
	staged, ok := f.Attachment(badID)
	if !ok {
		t.Fatal("saved draft missing")
	}
	if err := os.WriteFile(staged.Path, []byte("tampered"), 0644); err != nil {
		t.Fatalf("tamper file: %v", err)
	}
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", nil, []string{badID}); err == nil {
		t.Error("hash mismatch: want an error")
	} else if code, status := rpcErrCode(t, err); code != "hash_mismatch" || status != 400 {
		t.Errorf("hash mismatch = %q/%d, want hash_mismatch/400", code, status)
	}
	intact(t)

	// Empty text with no attachments is invalid.
	empty := queue.NewEntry("d-empty", "m-empty", "was", nil)
	rt.Enqueue(ctx, "a1", empty)
	if err := d.QueueUpdate(ctx, "a1", "d-empty", "   ", []string{}, []string{}); err == nil {
		t.Error("empty text without attachments: want an error")
	} else if code, _ := rpcErrCode(t, err); code != "invalid_request" {
		t.Errorf("empty text code = %q, want invalid_request", code)
	}

	// Keep + drafts together cap at 10 (Bun attachLimit).
	capEntry := queue.NewEntry("d-cap", "m-cap", "cap", nil)
	keep := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		id := stageDraft(t, f, "c"+string(rune('a'+i)), "cap.txt", "text/plain", []byte("cap"))
		keep = append(keep, id)
		capEntry.Attachments = append(capEntry.Attachments, summaryJSON(t, f, id))
	}
	rt.Enqueue(ctx, "a1", capEntry)
	drafts := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		drafts = append(drafts, stageDraft(t, f, "d"+string(rune('a'+i)), "cap.txt", "text/plain", []byte("cap")))
	}
	if err := d.QueueUpdate(ctx, "a1", "d-cap", "x", keep, drafts); err == nil {
		t.Error("6 keep + 5 drafts: want an error")
	} else if code, _ := rpcErrCode(t, err); code != "invalid_request" {
		t.Errorf("combined cap code = %q, want invalid_request", code)
	}

	// An empty keep drops every attachment.
	if err := d.QueueUpdate(ctx, "a1", "d-1", "dropped", []string{}, []string{}); err != nil {
		t.Fatalf("drop update: %v", err)
	}
	got, _ = rt.Get(ctx, "a1", "d-1")
	if got.Text != "dropped" || len(got.Attachments) != 0 || len(got.AttachmentDraftIDs) != 0 {
		t.Fatalf("dropped entry = %+v, want empty attachments", got)
	}

	// An entry held by an open edit session is refused; an unknown
	// delivery is 404.
	editEntry := queue.NewEntry("d-edit", "m-edit", "held", nil)
	editEntry.Editing = true
	editEntry.EditID = strptr("edit-1")
	rt.Enqueue(ctx, "a1", editEntry)
	if err := d.QueueUpdate(ctx, "a1", "d-edit", "x", nil, nil); err == nil {
		t.Error("editing entry: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("editing entry = %q/%d, want conflict/409", code, status)
	}
	if err := d.QueueUpdate(ctx, "a1", "nope", "x", nil, nil); err == nil {
		t.Error("unknown delivery: want an error")
	} else if code, status := rpcErrCode(t, err); code != "not_found" || status != 404 {
		t.Errorf("unknown delivery = %q/%d, want not_found/404", code, status)
	}

	// Without a queue runtime the update is unsupported.
	d2, _ := newTestDriverFiles(t, s, f, "reply")
	if err := d2.QueueUpdate(ctx, "a1", "d-1", "x", nil, nil); err == nil {
		t.Error("no queue runtime: want an error")
	} else if code, status := rpcErrCode(t, err); code != "unsupported" || status != 400 {
		t.Errorf("no queue runtime = %q/%d, want unsupported/400", code, status)
	}

	// Without a file store, drafts cannot resolve — but a keep-only
	// update still works.
	d3, _ := newTestDriver(t, s, "reply")
	rt3 := queue.NewRuntime(queue.NewMirror(nil))
	d3.AttachQueue(rt3, nil)
	rt3.Enqueue(ctx, "a1", queue.NewEntry("d-3", "m-3", "keep me", nil))
	if err := d3.QueueUpdate(ctx, "a1", "d-3", "x", nil, []string{newID}); err == nil {
		t.Error("drafts without a file store: want an error")
	} else if code, status := rpcErrCode(t, err); code != "unsupported" || status != 400 {
		t.Errorf("drafts without a file store = %q/%d, want unsupported/400", code, status)
	}
	if err := d3.QueueUpdate(ctx, "a1", "d-3", "kept", []string{}, []string{}); err != nil {
		t.Errorf("keep-only update without a file store: %v", err)
	}
}

// TestQueueUpdateRefusesDraftOfAnotherEdit covers the Bun
// attachmentInOtherEdit rule on the direct update path: a draft
// claimed by an open edit session (on any delivery) may not be
// taken by a direct queue/update, and ending the session frees it.
func TestQueueUpdateRefusesDraftOfAnotherEdit(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	editReq := func(action teamapi.QueueEditAction, deliveryID, editID, text string, keep, drafts []string) teamapi.QueueEditRequest {
		return teamapi.QueueEditRequest{Action: action, DeliveryID: deliveryID, EditID: editID, Text: text, KeepAttachmentIDs: keep, AttachmentDraftIDs: drafts}
	}

	sharedID := stageDraft(t, f, "u1", "shared.txt", "text/plain", []byte("shared file"))
	plainID := stageDraft(t, f, "u2", "plain.txt", "text/plain", []byte("plain file"))
	rt.Enqueue(ctx, "a1", queue.NewEntry("d-1", "m-1", "original", nil))
	rt.Enqueue(ctx, "a1", queue.NewEntry("d-2", "m-2", "other", nil))

	// An open edit session on d-2 claims the shared draft. A direct
	// update of d-1 with it is refused and leaves d-1 intact.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-2", "e1", "", nil, nil)); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditRetain, "d-2", "e1", "", nil, []string{sharedID})); err != nil {
		t.Fatalf("retain: %v", err)
	}
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", nil, []string{sharedID}); err == nil {
		t.Error("update with a draft of another edit: want an error")
	} else if code, status := rpcErrCode(t, err); code != "invalid_request" || status != 400 {
		t.Errorf("update with a draft of another edit = %q/%d, want invalid_request/400", code, status)
	}
	got, _ := rt.Get(ctx, "a1", "d-1")
	if got.Text != "original" || len(got.Attachments) != 0 || len(got.AttachmentDraftIDs) != 0 {
		t.Fatalf("entry changed by a refused update: %+v", got)
	}

	// A draft with no owner is still accepted.
	if err := d.QueueUpdate(ctx, "a1", "d-1", "with plain", nil, []string{plainID}); err != nil {
		t.Fatalf("update with an unowned draft: %v", err)
	}

	// Ending the session (cancel) frees the draft: the update
	// accepts it now, keeping the plain attachment.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e1", "", nil, nil)); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := d.QueueUpdate(ctx, "a1", "d-1", "with shared", []string{plainID}, []string{sharedID}); err != nil {
		t.Fatalf("update after the session ended: %v", err)
	}
	got, _ = rt.Get(ctx, "a1", "d-1")
	if len(got.AttachmentDraftIDs) != 2 || got.AttachmentDraftIDs[0] != plainID || got.AttachmentDraftIDs[1] != sharedID {
		t.Fatalf("draft ids = %v, want [%s %s]", got.AttachmentDraftIDs, plainID, sharedID)
	}
}

func TestQueueEdit(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	editReq := func(action teamapi.QueueEditAction, deliveryID, editID, text string, keep, drafts []string) teamapi.QueueEditRequest {
		return teamapi.QueueEditRequest{Action: action, DeliveryID: deliveryID, EditID: editID, Text: text, KeepAttachmentIDs: keep, AttachmentDraftIDs: drafts}
	}
	snapshot := func(t *testing.T, out any) queue.Snapshot {
		t.Helper()
		snap, ok := out.(queue.Snapshot)
		if !ok {
			t.Fatalf("snapshot = %T, want queue.Snapshot", out)
		}
		return snap
	}
	// The begin answer carries the delivery, so the app can check the
	// hold landed (composer-actions.ts).
	assertHeld := func(t *testing.T, out any) {
		t.Helper()
		snap := snapshot(t, out)
		if len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d-1" || !snap.Deliveries[0].Editing {
			t.Fatalf("snapshot after begin = %+v, want d-1 editing", snap.Deliveries)
		}
	}

	oldID := stageDraft(t, f, "u1", "old.txt", "text/plain", []byte("old file"))
	newID := stageDraft(t, f, "u2", "new.txt", "text/plain", []byte("new file"))
	entry := queue.NewEntry("d-1", "m-1", "original", nil)
	entry.Attachments = []json.RawMessage{summaryJSON(t, f, oldID)}
	entry.AttachmentDraftIDs = []string{oldID}
	rt.Enqueue(ctx, "a1", entry)

	// begin opens the session and holds the delivery; a re-begin with
	// the same edit id is idempotent, another edit id is 409.
	out, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "", nil, nil))
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	assertHeld(t, out)
	if out, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "", nil, nil)); err != nil {
		t.Fatalf("re-begin: %v", err)
	} else {
		assertHeld(t, out)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e2", "", nil, nil)); err == nil {
		t.Error("begin under another edit id: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("begin under another id = %q/%d, want conflict/409", code, status)
	}

	// A direct update during the edit is 409 (Bun editedOnOtherDevice).
	if err := d.QueueUpdate(ctx, "a1", "d-1", "x", nil, nil); err == nil {
		t.Error("update during edit: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("update during edit = %q/%d, want conflict/409", code, status)
	}

	// Retain claims the new draft without touching the entry's
	// attachments (Bun parity); an unknown draft is 404, a stale edit
	// id is 409.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditRetain, "d-1", "e1", "", nil, []string{"nope"})); err == nil {
		t.Error("retain unknown draft: want an error")
	} else if code, status := rpcErrCode(t, err); code != "attachment_not_found" || status != 404 {
		t.Errorf("retain unknown draft = %q/%d, want attachment_not_found/404", code, status)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditRetain, "d-1", "other", "", nil, []string{newID})); err == nil {
		t.Error("retain with a stale edit id: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("retain stale id = %q/%d, want conflict/409", code, status)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditRetain, "d-1", "e1", "", nil, []string{newID})); err != nil {
		t.Fatalf("retain: %v", err)
	}
	got, _ := rt.Get(ctx, "a1", "d-1")
	if len(got.Attachments) != 1 || attachmentIDs(t, got)[0] != oldID {
		t.Fatalf("retain must not touch the entry: %+v", got)
	}

	// A tampered draft fails the save and leaves the entry intact.
	badID := stageDraft(t, f, "u3", "bad.txt", "text/plain", []byte("good file"))
	staged, ok := f.Attachment(badID)
	if !ok {
		t.Fatal("saved draft missing")
	}
	if err := os.WriteFile(staged.Path, []byte("tampered"), 0644); err != nil {
		t.Fatalf("tamper file: %v", err)
	}
	intact := func(t *testing.T) {
		t.Helper()
		got, _ := rt.Get(ctx, "a1", "d-1")
		if got.Text != "original" || len(got.Attachments) != 1 || !got.Editing {
			t.Fatalf("entry changed by a rejected save: %+v", got)
		}
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "x", []string{oldID}, []string{badID})); err == nil {
		t.Error("hash mismatch: want an error")
	} else if code, status := rpcErrCode(t, err); code != "hash_mismatch" || status != 400 {
		t.Errorf("hash mismatch = %q/%d, want hash_mismatch/400", code, status)
	}
	intact(t)

	// Save applies text + attachments, closes the session and returns
	// the snapshot with the delivery no longer editing.
	out, err = d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "edited", []string{oldID}, []string{newID}))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	snap := snapshot(t, out)
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].Editing {
		t.Fatalf("snapshot after save = %+v, want d-1 not editing", snap.Deliveries)
	}
	got, _ = rt.Get(ctx, "a1", "d-1")
	if got.Text != "edited" || len(got.Attachments) != 2 || len(got.AttachmentDraftIDs) != 2 {
		t.Fatalf("saved entry = %+v, want edited with 2 attachments", got)
	}
	if ids := attachmentIDs(t, got); ids[0] != oldID || ids[1] != newID {
		t.Fatalf("attachment ids = %v, want [%s %s]", ids, oldID, newID)
	}

	// Retrying the same save is an idempotent replay (the app resends
	// its pendingSave when the first response was lost); the same
	// action with different content is 409.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "edited", []string{oldID}, []string{newID})); err != nil {
		t.Errorf("replayed save: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "other", []string{oldID}, []string{newID})); err == nil {
		t.Error("replayed save with different text: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("replayed save different = %q/%d, want conflict/409", code, status)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "", nil, nil)); err == nil {
		t.Error("begin after finished edit: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("begin after finish = %q/%d, want conflict/409", code, status)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-1", "e1", "", nil, nil)); err == nil {
		t.Error("cancel after save: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("cancel after save = %q/%d, want conflict/409", code, status)
	}

	// Cancel closes a session without saving; a retried cancel is an
	// idempotent replay, and a save after it is 409.
	entry2 := queue.NewEntry("d-2", "m-2", "second", nil)
	rt.Enqueue(ctx, "a1", entry2)
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-2", "e2", "", nil, nil)); err != nil {
		t.Fatalf("begin d-2: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e2", "", nil, nil)); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	got, _ = rt.Get(ctx, "a1", "d-2")
	if got.Editing || got.Text != "second" {
		t.Fatalf("cancel must leave the entry untouched: %+v", got)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e2", "", nil, nil)); err != nil {
		t.Errorf("replayed cancel: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-2", "e2", "x", nil, nil)); err == nil {
		t.Error("save after cancel: want an error")
	} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
		t.Errorf("save after cancel = %q/%d, want conflict/409", code, status)
	}

	// Unknown delivery is 404; without a queue runtime the edit is
	// unsupported.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "nope", "e9", "", nil, nil)); err == nil {
		t.Error("unknown delivery: want an error")
	} else if code, status := rpcErrCode(t, err); code != "not_found" || status != 404 {
		t.Errorf("unknown delivery = %q/%d, want not_found/404", code, status)
	}
	d2, _ := newTestDriverFiles(t, s, f, "reply")
	if _, err := d2.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "", nil, nil)); err == nil {
		t.Error("no queue runtime: want an error")
	} else if code, status := rpcErrCode(t, err); code != "unsupported" || status != 400 {
		t.Errorf("no queue runtime = %q/%d, want unsupported/400", code, status)
	}
}

// TestQueueEditReplaySurvivesRestart: a finished edit is mirrored to
// disk with its delivery (Bun parity: the outcome lives on the
// persisted delivery record), so after a host restart — a fresh
// runtime over the same mirror, the daemon's boot shape — a retried
// save/cancel still replays, a conflicting one is still 409, and a
// retry after the delivery left the line is 404, not a stale replay.
func TestQueueEditReplaySurvivesRestart(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open mirror store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	m := queue.NewMirror(db)
	rt := queue.NewRuntime(m)
	d.AttachQueue(rt, nil)

	editReq := func(action teamapi.QueueEditAction, deliveryID, editID, text string) teamapi.QueueEditRequest {
		return teamapi.QueueEditRequest{Action: action, DeliveryID: deliveryID, EditID: editID, Text: text}
	}
	replayErr := func(action teamapi.QueueEditAction, deliveryID, editID, text string) error {
		_, err := d.QueueEdit(ctx, "a1", editReq(action, deliveryID, editID, text))
		return err
	}
	wantConflict := func(t *testing.T, err error, what string) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: want an error", what)
		} else if code, status := rpcErrCode(t, err); code != "conflict" || status != 409 {
			t.Errorf("%s = %q/%d, want conflict/409", what, code, status)
		}
	}

	rt.Enqueue(ctx, "a1", queue.NewEntry("d-1", "m-1", "original", nil))
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "")); err != nil {
		t.Fatalf("begin d-1: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "edited")); err != nil {
		t.Fatalf("save d-1: %v", err)
	}
	rt.Enqueue(ctx, "a1", queue.NewEntry("d-2", "m-2", "second", nil))
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-2", "e2", "")); err != nil {
		t.Fatalf("begin d-2: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e2", "")); err != nil {
		t.Fatalf("cancel d-2: %v", err)
	}

	// Restart: a fresh runtime over the same mirror, like the daemon
	// builds at boot. The old runtime's memory is gone; only the
	// mirror answers the retries.
	d.AttachQueue(queue.NewRuntime(m), nil)
	if err := replayErr(teamapi.QueueEditSave, "d-1", "e1", "edited"); err != nil {
		t.Errorf("replayed save after restart: %v", err)
	}
	wantConflict(t, replayErr(teamapi.QueueEditSave, "d-1", "e1", "other"), "replayed save with different text after restart")
	wantConflict(t, replayErr(teamapi.QueueEditCancel, "d-1", "e1", ""), "cancel after save after restart")
	if err := replayErr(teamapi.QueueEditCancel, "d-2", "e2", ""); err != nil {
		t.Errorf("replayed cancel after restart: %v", err)
	}
	wantConflict(t, replayErr(teamapi.QueueEditSave, "d-2", "e2", "x"), "save after cancel after restart")

	// Once the delivery leaves the line, the outcome is pruned with
	// it: a retry after another restart is 404, not a stale replay.
	rt2 := queue.NewRuntime(m)
	d.AttachQueue(rt2, nil)
	rt2.Finish(ctx, "a1", "d-1")
	d.AttachQueue(queue.NewRuntime(m), nil)
	if err := replayErr(teamapi.QueueEditSave, "d-1", "e1", "edited"); err == nil {
		t.Error("replayed save after finish: want an error")
	} else if code, status := rpcErrCode(t, err); code != "not_found" || status != 404 {
		t.Errorf("replayed save after finish = %q/%d, want not_found/404", code, status)
	}
}

// TestQueueEditAfterHoldExpiry: the hold expired and the wake
// cleared the Editing flag, but the session id is still set — a late
// save/cancel with the same edit id still validates, a begin under
// another id is still refused, and a direct update is still a
// conflict. The entries below model the post-wake state (flag
// cleared, edit id set, start 11 minutes back).
func TestQueueEditAfterHoldExpiry(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	expired := func(id string) queue.Entry {
		entry := queue.NewEntry(id, "m-"+id, "original "+id, nil)
		editID := "e1"
		entry.EditID = &editID
		entry.EditStartedAt = time.Now().Add(-11 * time.Minute)
		return entry
	}
	editReq := func(action teamapi.QueueEditAction, deliveryID, editID, text string) teamapi.QueueEditRequest {
		return teamapi.QueueEditRequest{Action: action, DeliveryID: deliveryID, EditID: editID, Text: text}
	}

	// A late save with the session's edit id still validates.
	rt.Enqueue(ctx, "a1", expired("d-1"))
	out, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "late save"))
	if err != nil {
		t.Fatalf("late save: %v", err)
	}
	snap, ok := out.(queue.Snapshot)
	if !ok || len(snap.Deliveries) != 1 || snap.Deliveries[0].Text != "late save" || snap.Deliveries[0].Editing {
		t.Fatalf("snapshot after late save = %+v, want d-1 saved without editing", snap.Deliveries)
	}

	// A late cancel with the session's edit id still validates.
	rt.Enqueue(ctx, "a1", expired("d-2"))
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e1", "")); err != nil {
		t.Fatalf("late cancel: %v", err)
	}

	// A begin under another edit id is still refused: the session is
	// open even though the hold expired and the flag is gone.
	rt.Enqueue(ctx, "a1", expired("d-3"))
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-3", "e2", "")); err == nil {
		t.Fatal("begin under another edit id after expiry must fail")
	}

	// A re-begin with the same edit id re-opens the hold.
	rt.Enqueue(ctx, "a1", expired("d-4"))
	out, err = d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-4", "e1", ""))
	if err != nil {
		t.Fatalf("re-begin with the same edit id: %v", err)
	}
	snap, ok = out.(queue.Snapshot)
	if !ok {
		t.Fatalf("re-begin snapshot = %T, want queue.Snapshot", out)
	}
	// The snapshot is per-agent, so the earlier entries are still
	// there — find d-4 instead of assuming it is alone or first.
	var d4 *queue.Delivery
	for i := range snap.Deliveries {
		if snap.Deliveries[i].ID == "d-4" {
			d4 = &snap.Deliveries[i]
		}
	}
	if d4 == nil || !d4.Editing {
		t.Fatalf("snapshot after re-begin = %+v, want d-4 editing", snap.Deliveries)
	}

	// A direct update under the open session is still a conflict.
	rt.Enqueue(ctx, "a1", expired("d-5"))
	if err := d.QueueUpdate(ctx, "a1", "d-5", "x", nil, nil); err == nil {
		t.Fatal("direct update under an open session must fail")
	} else if code, _ := rpcErrCode(t, err); code != "conflict" {
		t.Errorf("direct update code = %q, want conflict", code)
	}
}

func TestRunTurnWithAttachments(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	draftID := stageDraft(t, f, "r1", "note.txt", "text/plain", []byte("queued file"))
	entry := queue.NewEntry("d-rt", "m-rt", "queued with file", nil)
	entry.AttachmentDraftIDs = []string{draftID}
	result := d.RunTurn(ctx, "a1", entry)
	if result.Err != nil {
		t.Fatalf("RunTurn: %v", result.Err)
	}
	if result.TurnID == "" {
		t.Fatal("RunTurn returned an empty turn id")
	}
	// The persisted user message carries the attachment.
	msg := persistedUserMessage(t, s, result.TurnID)
	atts, _ := msg["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
	// The stub echoes the prompt, so the assistant answer shows the
	// attached-files list rode along with the turn.
	rows, err := s.ListMessages(ctx, "th1", nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Author == "assistant" && strings.Contains(row.MessageJSON, "Attached local files:") &&
			strings.Contains(row.MessageJSON, "note.txt") {
			found = true
		}
	}
	if !found {
		t.Fatalf("assistant answer with the attached-files list missing in %+v", rows)
	}
}

func TestPromoteQueuedAttachments(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	draftID := stageDraft(t, f, "p1", "note.txt", "text/plain", []byte("promoted file"))
	entry := queue.NewEntry("d-p1", "m-p1", "promote with file", nil)
	entry.AttachmentDraftIDs = []string{draftID}
	rt.Enqueue(ctx, "a1", entry)

	task, err := d.PromoteQueued(ctx, "a1", "d-p1")
	if err != nil {
		t.Fatalf("PromoteQueued: %v", err)
	}
	if task.Title != "promote with file" {
		t.Fatalf("promoted task title = %q, want the entry text", task.Title)
	}
	if _, ok := rt.Get(ctx, "a1", "d-p1"); ok {
		t.Fatal("promoted delivery still queued")
	}
	// The task thread's user message carries the attachment, like the
	// Bun moveToTask re-parenting the queued message into the task.
	rows, err := s.ListMessages(ctx, task.ThreadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var userMsg map[string]any
	var sawFiles bool
	for _, row := range rows {
		if row.Author == "user" {
			if err := json.Unmarshal([]byte(row.MessageJSON), &userMsg); err != nil {
				t.Fatalf("message JSON: %v", err)
			}
		}
		if row.Author == "assistant" && strings.Contains(row.MessageJSON, "Attached local files:") &&
			strings.Contains(row.MessageJSON, "note.txt") {
			sawFiles = true
		}
	}
	if userMsg == nil {
		t.Fatalf("no user message in the task thread %+v", rows)
	}
	atts, _ := userMsg["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", userMsg["attachments"])
	}
	if !sawFiles {
		t.Fatalf("assistant answer with the attached-files list missing in %+v", rows)
	}
}

func TestPromoteQueuedBadDraft(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	// Unknown draft: the promote fails and the entry stays queued.
	unknown := queue.NewEntry("d-p2", "m-p2", "promote unknown", nil)
	unknown.AttachmentDraftIDs = []string{"nope"}
	rt.Enqueue(ctx, "a1", unknown)
	if _, err := d.PromoteQueued(ctx, "a1", "d-p2"); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("unknown draft err = %v, want ErrAttachmentNotFound", err)
	}
	if _, ok := rt.Get(ctx, "a1", "d-p2"); !ok {
		t.Fatal("failed promote dropped the delivery from the queue")
	}

	// Tampered draft: the stored file changed under the host, so the
	// sha256 check fails and the entry stays queued.
	id := stageDraft(t, f, "p3", "x.bin", "application/octet-stream", []byte("abcd"))
	staged, ok := f.Attachment(id)
	if !ok {
		t.Fatal("attachment: draft not found")
	}
	if err := os.WriteFile(staged.Path, []byte("wxyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered := queue.NewEntry("d-p3", "m-p3", "promote tampered", nil)
	tampered.AttachmentDraftIDs = []string{id}
	rt.Enqueue(ctx, "a1", tampered)
	if _, err := d.PromoteQueued(ctx, "a1", "d-p3"); !errors.Is(err, ErrAttachmentHashMismatch) {
		t.Fatalf("tampered draft err = %v, want ErrAttachmentHashMismatch", err)
	}
	if _, ok := rt.Get(ctx, "a1", "d-p3"); !ok {
		t.Fatal("failed promote dropped the delivery from the queue")
	}
}

func TestQueueListAndPromote(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	entry := queue.NewEntry("d-9", "m-9", "promote me", nil)
	rt.Enqueue(ctx, "a1", entry)

	list, err := d.QueueList(ctx, "a1")
	if err != nil {
		t.Fatalf("QueueList: %v", err)
	}
	ql, ok := list.(queue.ThreadQueueList)
	if !ok {
		t.Fatalf("QueueList = %T, want ThreadQueueList", list)
	}
	if len(ql.Threads) != 1 || len(ql.Threads[0].Deliveries) != 1 {
		t.Fatalf("QueueList = %+v, want one thread with one delivery", ql)
	}

	task, err := d.PromoteQueued(ctx, "a1", "d-9")
	if err != nil {
		t.Fatalf("PromoteQueued: %v", err)
	}
	if task.Title != "promote me" {
		t.Fatalf("promoted task title = %q, want the entry text", task.Title)
	}
	if _, err := d.PromoteQueued(ctx, "a1", "d-9"); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("second PromoteQueued err = %v, want ErrDeliveryNotFound", err)
	}
	if _, err := d.PromoteQueued(ctx, "a1", "nope"); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("unknown delivery err = %v, want ErrDeliveryNotFound", err)
	}

	active, err := d.ActiveQueues(ctx, nil)
	if err != nil {
		t.Fatalf("ActiveQueues: %v", err)
	}
	al, ok := active.(queue.ActiveQueuesList)
	if !ok {
		t.Fatalf("ActiveQueues = %T, want ActiveQueuesList", active)
	}
	if len(al.Queues) != 0 {
		t.Fatalf("ActiveQueues = %+v, want empty after the promote", al)
	}
	if err := d.QueueReorder(ctx, "a1", "th1", []string{}); err != nil {
		t.Fatalf("QueueReorder: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Routines
// ---------------------------------------------------------------------------

func TestRoutinesExecutor(t *testing.T) {
	s := testStore(t)
	d, log := newTestDriver(t, s, "reply")
	ctx := context.Background()

	run := routines.RunContext{
		Routine: routines.Routine{ID: "r1", AgentID: strptr("a1"), Instruction: "routine work"},
		RunID:   "run-1",
		Kind:    "scheduled",
		Quiet:   true,
	}
	if err := d.Execute(ctx, run); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// A quiet run emits only turn-completed (with quiet:true): no
	// chunks, no turn-started, no live notification.
	if got := log.ofType("agent_message_chunk"); len(got) != 0 {
		t.Fatalf("quiet run emitted %d chunks, want none", len(got))
	}
	if got := log.ofType("turn-started"); len(got) != 0 {
		t.Fatalf("quiet run emitted turn-started, want none")
	}
	completed := log.ofType("turn-completed")
	if len(completed) != 1 || !completed[0].Quiet {
		t.Fatalf("turn-completed = %+v, want one quiet", completed)
	}

	run.Routine.Instruction = "   "
	if err := d.Execute(ctx, run); err == nil {
		t.Error("empty instruction: want an error")
	}
	run.Routine.Instruction = "x"
	run.Routine.AgentID = nil
	run.Routine.BotID = nil
	if err := d.Execute(ctx, run); err == nil {
		t.Error("routine without an agent: want an error")
	}
	run.Routine.BotID = strptr("a1")
	if err := d.Execute(ctx, run); err != nil {
		t.Fatalf("Execute with BotID fallback: %v", err)
	}
}

// TestSendMessageToThreadWithFiles is the per-thread
// SendMessageWithFiles (a messaging link thread, which is a plain
// projection_threads row): the drafts resolve and ride the prompt
// exactly like SendMessageWithFiles; only the thread selection
// differs.
func TestSendMessageToThreadWithFiles(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	link, err := s.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "dm", Title: "Deivi",
	})
	if err != nil {
		t.Fatalf("EnsureMessagingLink: %v", err)
	}

	textID := stageDraft(t, f, "t1", "nota.txt", "text/plain", []byte("hello attachment"))
	imgID := stageDraft(t, f, "t2", "photo.png", "image/png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})

	turnID, status, reply, err := d.SendMessageToThreadWithFiles(ctx, "a1", link.ThreadID, "look at these", []string{textID, imgID}, 0)
	if err != nil {
		t.Fatalf("SendMessageToThreadWithFiles: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	for _, want := range []string{
		"look at these",
		"Attached local files:",
		"- nota.txt: ",
		"- photo.png: ",
		"Attached local file: ",
		"[image:image/png]",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply = %q, want it to contain %q", reply, want)
		}
	}
	msg := persistedUserMessage(t, s, turnID)
	if msg["text"] != "look at these" {
		t.Fatalf("persisted text = %v, want the user text without the header", msg["text"])
	}
	atts, _ := msg["attachments"].([]any)
	if len(atts) != 2 {
		t.Fatalf("persisted attachments = %v, want 2", msg["attachments"])
	}
	// The turn ran on the link thread, not the first task thread.
	rows, err := s.ListMessages(ctx, link.ThreadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Author == "user" && strings.Contains(row.MessageJSON, "look at these") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no user message on link thread %s", link.ThreadID)
	}
}

// TestTaskTitleUTF16Cap pins the 120-unit (JS .length) title cap:
// astral runes count twice, and a rune that would straddle the cap
// is dropped whole rather than split.
func TestTaskTitleUTF16Cap(t *testing.T) {
	emoji := "\U0001F600"
	if got := taskTitle(strings.Repeat(emoji, 100)); got != strings.Repeat(emoji, 60) {
		t.Fatalf("taskTitle(100 emoji) = %q, want 60 emoji (120 UTF-16 units)", got)
	}
	// 119 ASCII units + one astral rune would reach 121: the emoji is cut.
	if got, want := taskTitle(strings.Repeat("a", 119)+emoji), strings.Repeat("a", 119); got != want {
		t.Fatalf("taskTitle(straddling emoji) = %q, want %q", got, want)
	}
	if got := taskTitle("  hello\nworld  "); got != "hello" {
		t.Fatalf("taskTitle(first line) = %q, want hello", got)
	}
}
