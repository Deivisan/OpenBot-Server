package turns

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the ui-blocks sink wiring (lane uiblocks2):
// fakes plus one real-SQLite chain (synthetic ACP event -> producer
// -> teamapi persistence). No network, no real userData or keys.

// fakeUiBlockStore records inserts and answers existence probes
// from what was inserted (the sink's idempotency guard).
type fakeUiBlockStore struct {
	inserts []fakeUiBlockInsert
	rows    map[string]*teamapi.MessageRow
}

type fakeUiBlockInsert struct {
	threadID, messageID, turnID, requestID, text string
	block                                        *teamapi.ConversationUiBlock
	questions                                    []teamapi.AgentPromptQuestion
}

func newFakeUiBlockStore() *fakeUiBlockStore {
	return &fakeUiBlockStore{rows: map[string]*teamapi.MessageRow{}}
}

func (f *fakeUiBlockStore) InsertMessageWithUiBlock(_ context.Context, threadID, messageID, turnID, requestID, text string, block *teamapi.ConversationUiBlock, questions []teamapi.AgentPromptQuestion) error {
	f.inserts = append(f.inserts, fakeUiBlockInsert{
		threadID: threadID, messageID: messageID, turnID: turnID,
		requestID: requestID, text: text, block: block, questions: questions,
	})
	f.rows[threadID+"\n"+messageID] = &teamapi.MessageRow{MessageID: messageID}
	return nil
}

func (f *fakeUiBlockStore) MessageRow(_ context.Context, threadID, messageID string) (*teamapi.MessageRow, error) {
	return f.rows[threadID+"\n"+messageID], nil
}

func uiBlocksExtDriver() *Driver {
	return &Driver{}
}

func uiBlocksExtACPUpdate(obs ToolCallObservation) acp.ToolCallUpdate {
	kind := obs.UpdateKind
	if kind == "" {
		kind = acp.ToolCallSessionUpdate
	}
	return acp.ToolCallUpdate{
		UpdateKind: kind, ToolCallID: obs.ToolCallID, Name: obs.Name,
		Title: obs.Title, Kind: obs.Kind, Status: obs.Status,
		RawInput: obs.RawInput, RawOutput: obs.RawOutput,
	}
}

func TestUiBlocksExtMultiplexerPersistsAskUi(t *testing.T) {
	d := uiBlocksExtDriver()
	fake := newFakeUiBlockStore()
	hitHook := 0
	d.AttachUiBlockPromptHook(func(s UiBlockSurfaced) { hitHook++ })
	producer := d.NewPersistentUiBlockProducer(fake, UiBlockProducerOptions{
		NewID: func() string { return "block-fixed" },
	}, UiBlockPersistOptions{})
	if producer == nil {
		t.Fatal("producer nil")
	}
	rec := &turnRecord{id: "turn1", agentID: "agent1", threadID: "th1"}
	sink := d.uiBlockToolCallSink(rec)

	args := uiBlockDecode(t, `{"blockId":"my-card","block":{"type":"confirm","title":"Send?","actions":[{"id":"send","label":"Send"},{"id":"cancel","label":"Cancel"}]}}`)
	sink(uiBlocksExtACPUpdate(uiBlockObs("openbot_ask_ui", args)))
	if len(fake.inserts) != 1 {
		t.Fatalf("inserts %d, want 1", len(fake.inserts))
	}
	got := fake.inserts[0]
	if got.messageID != "question-prompt:turn1:tc-1" || got.requestID != "tc-1" || got.turnID != "turn1" {
		t.Fatalf("insert identity: %+v", got)
	}
	if got.block == nil || got.block.BlockID != "my-card" || got.block.Spec.Type != teamapi.UiBlockTypeConfirm {
		t.Fatalf("inserted block: %+v", got.block)
	}
	if !strings.HasPrefix(got.text, "Question: ") {
		t.Fatalf("inserted text %q, want Question: lines", got.text)
	}
	if hitHook != 1 {
		t.Fatalf("prompt hook hits %d, want 1", hitHook)
	}

	// Idempotent: the same tool call surfacing again (retry) must
	// not append a second card row (Bun existing-message check).
	sink(uiBlocksExtACPUpdate(uiBlockObs("openbot_ask_ui", args)))
	if len(fake.inserts) != 1 {
		t.Fatalf("inserts after duplicate %d, want 1", len(fake.inserts))
	}
}

func TestUiBlocksExtMultiplexerSkipsNonUiAndTerminal(t *testing.T) {
	d := uiBlocksExtDriver()
	fake := newFakeUiBlockStore()
	d.NewPersistentUiBlockProducer(fake, UiBlockProducerOptions{}, UiBlockPersistOptions{})
	rec := &turnRecord{id: "turn1", agentID: "a", threadID: "th1"}
	sink := d.uiBlockToolCallSink(rec)

	sink(uiBlocksExtACPUpdate(uiBlockObs("bash", uiBlockDecode(t, `{"command":"ls"}`))))
	completed := uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Where?"}`))
	completed.Status = "completed"
	sink(uiBlocksExtACPUpdate(completed))
	if len(fake.inserts) != 0 {
		t.Fatalf("inserts %d, want 0 for non-ui/terminal updates", len(fake.inserts))
	}

	// Without an attached producer the multiplexer is fold-only:
	// deriving nothing, panicking nothing.
	d2 := uiBlocksExtDriver()
	d2.uiBlockToolCallSink(rec)(uiBlocksExtACPUpdate(uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Where?"}`))))
}

func TestUiBlocksExtPersistSkipGate(t *testing.T) {
	d := uiBlocksExtDriver()
	fake := newFakeUiBlockStore()
	d.NewPersistentUiBlockProducer(fake, UiBlockProducerOptions{},
		UiBlockPersistOptions{Skip: func(agentID, threadID string) bool { return threadID == "th-blocked" }})
	rec := &turnRecord{id: "turn1", agentID: "a", threadID: "th-blocked"}
	d.uiBlockToolCallSink(rec)(uiBlocksExtACPUpdate(
		uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Where?"}`))))
	if len(fake.inserts) != 0 {
		t.Fatalf("skipped thread inserted %d cards", len(fake.inserts))
	}
}

// TestUiBlocksExtSyntheticACPEventRealStore is the full producer
// chain on real SQLite: a raw ACP session/update frame is parsed
// by the acp seam, multiplexed by the driver sink, derived by the
// producer, persisted by the teamapi store in the Bun
// question_prompt shape, and projected back through
// WithConversationUiBlocks with the location facet stripped on
// the base projection.
func TestUiBlocksExtSyntheticACPEventRealStore(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	schema := `
CREATE TABLE projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
	message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT,
	status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT,
	group_first INTEGER, group_id TEXT, turn_rank INTEGER,
	message_json TEXT, item_type TEXT, last_event_sequence INTEGER,
	PRIMARY KEY (thread_id, message_id)
);`
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_threads (thread_id, agent_id, last_event_sequence) VALUES ('th1', 'a1', 0)`); err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	sqlStore := teamapi.NewSQLStore(db)

	d := uiBlocksExtDriver()
	fixed := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	d.NewPersistentUiBlockProducer(sqlStore, UiBlockProducerOptions{
		Now:   func() time.Time { return fixed },
		NewID: func() string { return "loc-block" },
	}, UiBlockPersistOptions{})
	rec := &turnRecord{id: "turn9", agentID: "a1", threadID: "th1"}

	raw := json.RawMessage(`{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"tc9","title":"openbot_request_location","kind":"other","status":"pending","rawInput":{"reason":"Weather where?"}}}`)
	upd, ok := acp.ParseToolCallUpdate(raw)
	if !ok {
		t.Fatalf("ParseToolCallUpdate rejected the synthetic frame: %s", raw)
	}
	d.uiBlockToolCallSink(rec)(upd)

	messageID := teamapi.QuestionPromptMessageID("turn9", "tc9")
	row, err := sqlStore.MessageRow(ctx, "th1", messageID)
	if err != nil || row == nil {
		t.Fatalf("persisted card row: %v %v", row, err)
	}
	block := teamapi.UiBlockFromMessageJSON(row.MessageJSON)
	if block == nil || !block.Location || block.Spec.Type != teamapi.UiBlockTypeForm {
		t.Fatalf("persisted block: %+v (json %s)", block, row.MessageJSON)
	}

	// Project onto a wire-shaped message: base strips location.
	projected := map[string]any{"messages": []any{map[string]any{"id": messageID, "text": "x"}}}
	source := map[string]any{"messages": []any{map[string]any{"id": messageID, "uiBlock": mustDecodeAny(t, row.MessageJSON)["uiBlock"]}}}
	out, err := teamapi.WithConversationUiBlocks(projected, source)
	if err != nil {
		t.Fatalf("WithConversationUiBlocks: %v", err)
	}
	messages := out.(map[string]any)["messages"].([]any)
	wireBlock, _ := messages[0].(map[string]any)["uiBlock"].(map[string]any)
	if wireBlock == nil {
		t.Fatalf("projected uiBlock missing: %v", messages[0])
	}
	if _, present := wireBlock["location"]; present {
		t.Fatalf("base projection must strip location: %v", wireBlock)
	}
	if wireBlock["blockId"] != "loc-block" {
		t.Fatalf("projected blockId: %v", wireBlock["blockId"])
	}
}

func mustDecodeAny(t *testing.T, text string) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return decoded
}
