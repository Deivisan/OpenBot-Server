package connectors

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// insertHistoryCursorAgent inserts the orchestrator agent the
// messaging links belong to (EnsureMessagingLink requires it).
// The table is the real projection_agents shape (same columns as
// the teamapi fixture); the links table is created by
// EnsureMessagingLink itself.
func insertHistoryCursorAgent(t *testing.T, ctx context.Context, db *store.DB) {
	t.Helper()
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS projection_agents (
		agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
		updated_at TEXT, agent_json TEXT, sort_order INTEGER
	)`); err != nil {
		t.Fatalf("create agents table: %v", err)
	}
	// EnsureMessagingLink refuses to create a link thread without
	// the threads table (it inserts the fresh thread row there).
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS projection_threads (
		thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
		active_turn_id TEXT, created_at TEXT, updated_at TEXT,
		last_event_sequence INTEGER
	)`); err != nil {
		t.Fatalf("create threads table: %v", err)
	}
	if _, err := db.Exec(ctx, `INSERT OR IGNORE INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES (?, ?, ?, ?, ?, ?)`, "agent-1", "", "opencode", "2026-12-09T00:00:00Z", `{"id":"agent-1","name":"Agent 1"}`, 1); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
}

// TestTelegramHistoryCursorSurvivesRestart is the restart proof for
// the persisted HistoryCursor (Bun MessagingStore.touch): a photo
// given by the first turn must not ride again after the host
// restarts, when the in-memory given set is gone and only the
// cursor on the link can stop it.
func TestTelegramHistoryCursorSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db1, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	sql1 := teamapi.NewSQLStore(db1)
	insertHistoryCursorAgent(t, ctx, db1)
	r1, _, _, _ := newFileTelegramRegistry(t, testTelegramGroup)
	threadRunner1 := &fakeThreadRunner{reply: "ok", status: "completed"}
	r1.MessagingThreads = sql1
	r1.TurnRunnerToThread = threadRunner1.run

	// A photo with no turn, then a mention: the photo rides the
	// turn and the cursor advances to the mention.
	deliverTelegramMessage(t, r1, testTelegramGroup, 1,
		telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11))
	deliverTelegramMessage(t, r1, testTelegramGroup, 2,
		telegramGroupMentionMessage(testTelegramGroup, 12, "@testbot what is in this photo?"))
	if len(threadRunner1.calls) != 1 {
		t.Fatalf("turn 1 calls = %d, want 1", len(threadRunner1.calls))
	}
	if len(threadRunner1.calls[0].draftIDs) != 1 {
		t.Fatalf("turn 1 drafts = %v, want 1 (the earlier photo)", threadRunner1.calls[0].draftIDs)
	}
	link, err := sql1.MessagingLinkByKey(ctx, "telegram:"+testTelegramGroup, testTelegramGroup, "12")
	if err != nil {
		t.Fatalf("MessagingLinkByKey: %v", err)
	}
	if link == nil || link.HistoryCursor == nil || *link.HistoryCursor != "12" {
		t.Fatalf("link cursor = %+v, want 12", link)
	}

	// Restart: a fresh registry over the reopened store has an
	// empty in-memory given set, so only the persisted cursor
	// can stop the photo from riding again.
	if err := sql1.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sql2 := teamapi.NewSQLStore(db2)
	r2, _, _, _ := newFileTelegramRegistry(t, testTelegramGroup)
	threadRunner2 := &fakeThreadRunner{reply: "ok", status: "completed"}
	r2.MessagingThreads = sql2
	r2.TurnRunnerToThread = threadRunner2.run
	deliverTelegramMessage(t, r2, testTelegramGroup, 21,
		telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11))
	deliverTelegramMessage(t, r2, testTelegramGroup, 22,
		telegramGroupMentionMessage(testTelegramGroup, 12, "@testbot what is in this photo?"))
	if len(threadRunner2.calls) != 1 {
		t.Fatalf("turn 2 calls = %d, want 1", len(threadRunner2.calls))
	}
	if len(threadRunner2.calls[0].draftIDs) != 0 {
		t.Fatalf("turn 2 drafts = %v, want 0 (cursor 12 skips the photo)", threadRunner2.calls[0].draftIDs)
	}
	if strings.Contains(threadRunner2.calls[0].text, "photo.jpg") {
		t.Fatalf("turn 2 text = %q, want no photo note", threadRunner2.calls[0].text)
	}
	if !strings.Contains(threadRunner2.calls[0].text, "what is in this photo?") {
		t.Fatalf("turn 2 text = %q, want the bare message", threadRunner2.calls[0].text)
	}
	if err := sql2.Close(); err != nil {
		t.Fatalf("close store 2: %v", err)
	}
}

// TestTelegramHistoryCursorAdvancesWithoutHistory proves the Bun
// rule that the cursor passes even when history returned nothing
// (MessagingThreads.prepare touches with the current message id
// unconditionally): a file history never returned is skipped
// forever, not retried.
func TestTelegramHistoryCursorAdvancesWithoutHistory(t *testing.T) {
	r, _, _, threads, threadRunner := newThreadedTelegramRegistry(t, testTelegramGroup)
	deliverTelegramMessage(t, r, testTelegramGroup, 1,
		telegramGroupMentionMessage(testTelegramGroup, 12, "@testbot hello"))
	if len(threadRunner.calls) != 1 {
		t.Fatalf("turn calls = %d, want 1", len(threadRunner.calls))
	}
	link := threads.links["telegram:"+testTelegramGroup+"|"+testTelegramGroup+"|12"]
	if link.HistoryCursor == nil || *link.HistoryCursor != "12" {
		t.Fatalf("link cursor = %v, want 12 (no history at all)", link.HistoryCursor)
	}
}

// TestDiscordHistoryCursorSurvivesRestart is the Discord restart
// proof: msg1 carries its own file and rides turn 1; after a
// restart the reply turn in the same chain must not re-give it,
// because the persisted cursor (not the empty in-memory given set)
// filters msg1 out of the chain history.
func TestDiscordHistoryCursorSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db1, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	sql1 := teamapi.NewSQLStore(db1)
	insertHistoryCursorAgent(t, ctx, db1)

	before := discordTestSnowflake(discordTestBaseMS)
	// The scripted live history contains msg1 itself (with its
	// file): turn 2's chain fetch returns it, and only the
	// persisted cursor can keep it out of the turn.
	history := []map[string]any{
		discordHistoryFixtureMessage(before, "Deivi", false, "see this", "", []any{
			map[string]any{
				"id":       discordTestSnowflake(discordTestBaseMS - 1000),
				"filename": "own.pdf", "contentType": "application/pdf",
				"size": 16, "url": "",
			},
		}),
	}
	r1, _, cdn1, threadRunner1 := discordHistoryRegistry(t, []byte("discord-bytes"), history)
	history[0]["attachments"].([]any)[0].(map[string]any)["url"] = cdn1.url("/attachments/1/own.pdf")
	r1.MessagingThreads = sql1

	msg1 := discordFileMessage(cdn1.url("/attachments/1/own.pdf"), "own.pdf", "application/pdf", 16, "see this")
	deliverDiscordFileMessage(t, r1, msg1)
	waitFor(t, func() bool { return len(threadRunner1.calls) == 1 })
	if len(threadRunner1.calls[0].draftIDs) != 1 {
		t.Fatalf("turn 1 drafts = %v, want 1 (the own file)", threadRunner1.calls[0].draftIDs)
	}
	link, err := sql1.MessagingLinkByKey(ctx, "discord:"+testDiscordGuildID, testDiscordChannelID, before)
	if err != nil {
		t.Fatalf("MessagingLinkByKey: %v", err)
	}
	if link == nil || link.HistoryCursor == nil || *link.HistoryCursor != before {
		t.Fatalf("link cursor = %+v, want %s", link, before)
	}

	// Restart over the reopened store: the in-memory given set
	// is empty, so only the persisted cursor stops msg1's file
	// from riding the reply turn.
	if err := sql1.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sql2 := teamapi.NewSQLStore(db2)
	r2, _, _, threadRunner2 := discordHistoryRegistry(t, []byte("discord-bytes"), history)
	r2.MessagingThreads = sql2
	msg2 := map[string]any{
		"id":        discordTestSnowflake(discordTestBaseMS + 60_000),
		"channelId": testDiscordChannelID,
		"authorId":  "u1", "authorName": "Deivi",
		"content": "again", "sentAt": "2026-12-09T00:01:00Z",
		"replyTo": map[string]any{
			"messageId":   discordTestSnowflake(discordTestBaseMS + 30_000),
			"authorIsBot": true, "rootId": before,
			"quote": map[string]any{
				"authorId": "u2", "authorName": "Bot", "content": "the answer",
				"sentAt":      "2026-12-09T00:01:00Z",
				"attachments": []any{}, "embeds": []any{}, "forwarded": false,
			},
		},
	}
	r2.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, msg2))
	waitFor(t, func() bool { return len(threadRunner2.calls) == 1 })
	if len(threadRunner2.calls[0].draftIDs) != 0 {
		t.Fatalf("turn 2 drafts = %v, want 0 (cursor skips msg1)", threadRunner2.calls[0].draftIDs)
	}
	text := threadRunner2.calls[0].text
	if strings.Contains(text, "see this") || strings.Contains(text, "own.pdf") {
		t.Fatalf("turn 2 text = %q, want msg1 out of the context", text)
	}
	if !strings.Contains(text, "Bot: the answer") || !strings.Contains(text, "again") {
		t.Fatalf("turn 2 text = %q, want the reply context and the message", text)
	}
	if err := sql2.Close(); err != nil {
		t.Fatalf("close store 2: %v", err)
	}
}

// TestSlackHistoryCursorFiltersContext proves the cursor also
// covers Slack (Bun #promptContext passes link.historyCursor for
// every platform): the second turn in one thread no longer sees
// the message the first turn already covered.
func TestSlackHistoryCursorFiltersContext(t *testing.T) {
	replies := []map[string]any{
		{"user": "U2", "ts": "1700000001.050", "text": "before"},
	}
	r, _, _ := newSlackTransportRegistryWithReplies(t, replies, true)
	threads := &fakeMessagingThreads{}
	threadRunner := &fakeThreadRunner{reply: "ok", status: "completed"}
	r.MessagingThreads = threads
	r.TurnRunnerToThread = threadRunner.run
	ctx := context.Background()
	deliver := func(eventID string, event map[string]any) {
		body := slackEventsBody(testSlackTeamID, event)
		body["event_id"] = eventID
		raw, _ := json.Marshal(body)
		ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", raw))
		if ans.Status != 200 {
			t.Fatalf("delivery status = %d, want 200", ans.Status)
		}
	}
	key := "slack:" + testSlackTeamID + "|" + testSlackChannelID + "|1700000001.000"

	// First turn in the thread: the earlier message is in
	// context and the cursor advances to this message.
	first := slackMessageEvent(testSlackChannelID, "U1", "hello <@Ubot>")
	first["type"] = "app_mention"
	first["ts"] = "1700000001.100"
	first["thread_ts"] = "1700000001.000"
	deliver("Ev01", first)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if !strings.Contains(threadRunner.calls[0].text, "before") {
		t.Fatalf("turn 1 text = %q, want the earlier message in context", threadRunner.calls[0].text)
	}
	link := threads.links[key]
	if link.HistoryCursor == nil || *link.HistoryCursor != "1700000001.100" {
		t.Fatalf("link cursor = %v, want 1700000001.100", link.HistoryCursor)
	}

	// Second turn in the same thread: the cursor filters the
	// covered message out of the context.
	second := slackMessageEvent(testSlackChannelID, "U1", "second")
	second["ts"] = "1700000001.200"
	second["thread_ts"] = "1700000001.000"
	deliver("Ev02", second)
	waitFor(t, func() bool { return len(threadRunner.calls) == 2 })
	if threadRunner.calls[1].text != "second" {
		t.Fatalf("turn 2 text = %q, want the bare message (cursor filtered the context)", threadRunner.calls[1].text)
	}
	link = threads.links[key]
	if link.HistoryCursor == nil || *link.HistoryCursor != "1700000001.200" {
		t.Fatalf("link cursor = %v, want 1700000001.200", link.HistoryCursor)
	}
}
