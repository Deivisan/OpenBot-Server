package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Hermetic tests for the ui-blocks producer persistence and read
// projection (lane uiblocks2): real SQLite in t.TempDir() via
// sqlStoreFixture, no network, no real userData or keys.

func uiBlocksExtBlock(t *testing.T, specJSON, extra string) *ConversationUiBlock {
	t.Helper()
	text := `{"version":1,"blockId":"b1","spec":` + specJSON + `,"state":{"status":"pending"}` + extra + `}`
	block, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, text))
	if !ok || block == nil {
		t.Fatalf("fixture block invalid: %s", text)
	}
	return block
}

func uiBlocksExtInsert(t *testing.T, s *SQLStore, ctx context.Context, threadID, turnID, requestID string, block *ConversationUiBlock) string {
	t.Helper()
	questions := UiBlockFallbackQuestions(&block.Spec)
	messageID := QuestionPromptMessageID(turnID, requestID)
	text := UiBlockQuestionPromptText(questions)
	if err := s.InsertMessageWithUiBlock(ctx, threadID, messageID, turnID, requestID, text, block, questions); err != nil {
		t.Fatalf("InsertMessageWithUiBlock: %v", err)
	}
	return messageID
}

func TestInsertMessageWithUiBlockRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	block := uiBlocksExtBlock(t, uiBlockFormSpecJSON,
		`,"vault":{"kind":"login"},"location":true,"health":{"action":"read","types":["steps"],"start":"2026-01-01T00:00:00.000Z","end":"2026-01-02T00:00:00.000Z","interval":"day"}`)
	messageID := uiBlocksExtInsert(t, sqlStore, ctx, "th1", "turn1", "tc1", block)

	row, err := sqlStore.MessageRow(ctx, "th1", messageID)
	if err != nil || row == nil {
		t.Fatalf("MessageRow: %v %v", row, err)
	}
	if row.Author != "assistant" || row.Status != "completed" {
		t.Fatalf("row author/status: %s/%s", row.Author, row.Status)
	}
	// item_type lives outside pageColumns: read it raw.
	rows, err := db.Query(ctx,
		"SELECT item_type FROM projection_thread_messages WHERE thread_id = 'th1' AND message_id = ?", messageID)
	if err != nil || len(rows) != 1 || rowString(rows[0], "item_type") != UiBlockQuestionPromptItemType {
		t.Fatalf("item_type rows=%v err=%v", rows, err)
	}
	got := UiBlockFromMessageJSON(row.MessageJSON)
	if got == nil {
		t.Fatalf("UiBlockFromMessageJSON nil for %s", row.MessageJSON)
	}
	if got.BlockID != "b1" || got.State.Status != UiBlockStatusPending ||
		got.Vault == nil || got.Vault.Kind != "login" || !got.Location ||
		got.Health == nil || got.Health.Action != "read" {
		t.Fatalf("round-tripped block: %+v", got)
	}
	record := uiBlockTestJSON(t, row.MessageJSON).(map[string]any)
	prompt, _ := record["questionPrompt"].(map[string]any)
	if prompt == nil || prompt["requestId"] != "tc1" || prompt["resolution"] != nil {
		t.Fatalf("questionPrompt record: %v", prompt)
	}
	if record["source"] != "assistant" {
		t.Fatalf("source: %v", record["source"])
	}
	text := record["text"].(string)
	if !strings.HasPrefix(text, "Question: ") {
		t.Fatalf("card text %q, want Question: lines", text)
	}
	// Malformed stored blocks read as absent, never as an error.
	if UiBlockFromMessageJSON(`{"uiBlock":{"version":9}}`) != nil {
		t.Fatal("malformed block must extract nil")
	}
	if UiBlockFromMessageJSON(`{"text":"hi"}`) != nil {
		t.Fatal("blockless row must extract nil")
	}
	// Nil block refuses instead of writing a card-less row.
	if err := sqlStore.InsertMessageWithUiBlock(ctx, "th1", "question-prompt:t:x", "t", "x", "Question: q", nil, nil); err == nil {
		t.Fatal("nil block insert must fail")
	}
}

func TestUpdateMessageUiBlockState(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	block := uiBlocksExtBlock(t, uiBlockConfirmSpecJSON, "")
	messageID := uiBlocksExtInsert(t, sqlStore, ctx, "th1", "turn2", "tc2", block)

	answeredJSON := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"answered","response":{"actionId":"send","values":{"tone":"Warm"}},"respondedBy":{"id":"u1","name":"Ann"},"respondedAt":"2026-01-01T00:05:00.000Z"}}`
	answered, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, answeredJSON))
	if !ok {
		t.Fatalf("answered fixture invalid: %s", answeredJSON)
	}
	newText := "Question: Send this?\nAnswer: Send"
	if err := sqlStore.UpdateMessageUiBlock(ctx, "th1", messageID, answered, &newText); err != nil {
		t.Fatalf("UpdateMessageUiBlock: %v", err)
	}
	row, err := sqlStore.MessageRow(ctx, "th1", messageID)
	if err != nil || row == nil {
		t.Fatalf("MessageRow: %v %v", row, err)
	}
	got := UiBlockFromMessageJSON(row.MessageJSON)
	if got == nil || got.State.Status != UiBlockStatusAnswered || got.State.Response == nil ||
		got.State.Response.ActionID != "send" {
		t.Fatalf("updated block: %+v", got)
	}
	record := uiBlockTestJSON(t, row.MessageJSON).(map[string]any)
	if record["text"] != newText {
		t.Fatalf("text not rewritten: %v", record["text"])
	}
	if _, present := record["questionPrompt"]; !present {
		t.Fatal("questionPrompt record must survive the update")
	}
	// Unknown message: silent no-op (subagents-attach precedent).
	if err := sqlStore.UpdateMessageUiBlock(ctx, "th1", "missing", answered, nil); err != nil {
		t.Fatalf("missing-row update: %v", err)
	}
}

func uiBlocksExtReadMessage(t *testing.T, router *Router, peer PeerContext, messageID string) map[string]any {
	t.Helper()
	result := router.DispatchPeer(context.Background(), "POST", AgentTasksReadRoute, peer,
		json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
	if result.Status != 200 {
		t.Fatalf("read status %d body %v", result.Status, result.Body)
	}
	encoded, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]any
	if err := json.Unmarshal(encoded, &page); err != nil {
		t.Fatal(err)
	}
	messages, _ := page["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["id"] == messageID {
			return message
		}
	}
	t.Fatalf("card message %s not on read page: %v", messageID, messages)
	return nil
}

func TestUiBlocksExtReadProjectionGating(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	if attached := router.WithUiBlocksExt(sqlStore, UiBlocksExtDeps{}); len(attached) != 2 {
		t.Fatalf("attached %v, want the 2 base capabilities", attached)
	}
	block := uiBlocksExtBlock(t, uiBlockFormSpecJSON,
		`,"vault":{"kind":"login"},"apiKey":true,"location":true,"health":{"action":"read","types":["steps"],"start":"2026-01-01T00:00:00.000Z","end":"2026-01-02T00:00:00.000Z","interval":"day"}`)
	messageID := uiBlocksExtInsert(t, sqlStore, ctx, "th1", "turn1", "tc1", block)

	peer := func(caps ...string) PeerContext {
		return PeerContext{MemberID: "m1", Capabilities: append([]string{}, caps...)}
	}
	// apiKey is host-only: the v1 base strips it and no sibling
	// capability re-attaches it (the pin has no apiKey projection).
	facets := []string{"vault", "location", "health"}

	// Local (nil capability list): everything passes, facets ride.
	local := uiBlocksExtReadMessage(t, router, PeerContext{MemberID: "m1"}, messageID)
	localBlock, _ := local["uiBlock"].(map[string]any)
	if localBlock == nil {
		t.Fatalf("local read missing uiBlock: %v", local)
	}
	for _, facet := range facets {
		if _, present := localBlock[facet]; !present {
			t.Fatalf("local block must carry %s: %v", facet, localBlock)
		}
	}

	// Base claim only: block present, host-only facets stripped.
	base := uiBlocksExtReadMessage(t, router, peer(UiBlocksCapability), messageID)
	baseBlock, _ := base["uiBlock"].(map[string]any)
	if baseBlock == nil || baseBlock["blockId"] != "b1" {
		t.Fatalf("base block: %v", base)
	}
	for _, facet := range facets {
		if _, present := baseBlock[facet]; present {
			t.Fatalf("base block must strip %s: %v", facet, baseBlock)
		}
	}

	// Base + sibling claims: the claimed facets ride, others strip.
	full := uiBlocksExtReadMessage(t, router,
		peer(UiBlocksCapability, UiBlockVaultCapability, UiBlockLocationCapability, UiBlockHealthCapability), messageID)
	fullBlock, _ := full["uiBlock"].(map[string]any)
	for _, facet := range []string{"vault", "location", "health"} {
		if _, present := fullBlock[facet]; !present {
			t.Fatalf("claimed facet %s missing: %v", facet, fullBlock)
		}
	}

	// Facet claim without base claim: no block at all (facets attach
	// after the base projection in Bun, never instead of it).
	noBase := uiBlocksExtReadMessage(t, router, peer(UiBlockVaultCapability), messageID)
	if _, present := noBase["uiBlock"]; present {
		t.Fatalf("facet-only claim leaked a block: %v", noBase)
	}

	// Remote peer claiming nothing: no uiBlock key.
	none := uiBlocksExtReadMessage(t, router, peer(), messageID)
	if _, present := none["uiBlock"]; present {
		t.Fatalf("unclaimed read leaked uiBlock: %v", none)
	}
	// The card text itself (Question: lines) still projects.
	if !strings.HasPrefix(none["text"].(string), "Question: ") {
		t.Fatalf("card text: %v", none["text"])
	}
}

func TestWithUiBlocksExtAnnouncementGating(t *testing.T) {
	// Nil source: manifest entries only, nothing announced.
	bare := NewRouter(newFakeStore(), "test")
	if attached := bare.WithUiBlocksExt(nil, UiBlocksExtDeps{}); len(attached) != 0 {
		t.Fatalf("nil-source attach announced %v", attached)
	}
	announced := func(r *Router, name string) bool {
		for _, candidate := range r.Capabilities() {
			if candidate == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{
		UiBlocksCapability, AgentTaskUiBlocksCapability, UiBlockVaultCapability,
		UiBlockHealthCapability, UiBlockLocationCapability,
		UiBlockAutoAnswerCapability, UiBlockPreviewEditCapability,
	} {
		if announced(bare, name) {
			t.Fatalf("bare router announced %s", name)
		}
	}

	// Real store + installed handler: exactly the two base
	// capabilities announce; siblings stay unannounced (their
	// answer consumers do not exist yet — file header).
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	attached := router.WithUiBlocksExt(sqlStore, UiBlocksExtDeps{})
	want := []string{UiBlocksCapability, AgentTaskUiBlocksCapability}
	if len(attached) != len(want) || attached[0] != want[0] || attached[1] != want[1] {
		t.Fatalf("attached %v, want %v", attached, want)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
	for _, name := range []string{
		UiBlockVaultCapability, UiBlockHealthCapability, UiBlockLocationCapability,
		UiBlockAutoAnswerCapability, UiBlockPreviewEditCapability,
	} {
		if announced(router, name) {
			t.Fatalf("%s announced without its answer consumer", name)
		}
	}
}
