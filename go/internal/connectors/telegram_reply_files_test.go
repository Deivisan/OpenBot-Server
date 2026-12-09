package connectors

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// telegramGroupPhotoMessage is a group message with one photo and
// no text.
func telegramGroupPhotoMessage(chatID string, messageID int, fileID string, size int64) map[string]any {
	msg := telegramMessage(chatID, "group", messageID, 555, "Deivi", "")
	msg["photo"] = []any{map[string]any{"file_id": fileID, "file_size": size}}
	return msg
}

// telegramGroupDocumentMessage is a group message with one
// document, optionally with a caption as text.
func telegramGroupDocumentMessage(chatID string, messageID int, fileID, name, mime string, size int64, caption string) map[string]any {
	msg := telegramMessage(chatID, "group", messageID, 555, "Deivi", caption)
	msg["document"] = map[string]any{
		"file_id":   fileID,
		"file_name": name,
		"mime_type": mime,
		"file_size": size,
	}
	return msg
}

// telegramGroupMentionMessage is a group message mentioning the bot
// (@testbot, 8 UTF-16 units at offset 0).
func telegramGroupMentionMessage(chatID string, messageID int, text string) map[string]any {
	msg := telegramMessage(chatID, "group", messageID, 555, "Deivi", text)
	msg["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 8}}
	return msg
}

func TestTelegramChatStateHistoryWindowAndThread(t *testing.T) {
	state := newTelegramChatState("Chat", "")
	remember := func(id, threadKey string, sentAt int64, files []telegramInboundFile) {
		state.rememberMessage(telegramRememberedMessage{
			id: id, threadKey: threadKey, authorID: "555", authorName: "Deivi", sentAt: sentAt, files: files,
		})
	}
	photo := []telegramInboundFile{{id: "photo-1", name: "photo.jpg", size: 11}}
	// A standalone group message (thread keyed by its own id) and
	// the message 20 minutes later that asks about it.
	remember("11", "11", 1700000000, photo)
	remember("12", "12", 1700000000+20*60, nil)
	if got := state.history("12", "", "12"); len(got) != 0 {
		t.Fatalf("history window after 20min = %d entries, want 0", len(got))
	}
	// Same window, 5 minutes later: both earlier messages are in
	// the window (Bun has no upper bound on sentAt, only the
	// 15-minute lower bound).
	remember("13", "13", 1700000000+5*60, nil)
	if got := state.history("13", "", "13"); len(got) != 2 || got[0].id != "11" || got[1].id != "12" {
		t.Fatalf("history window = %+v, want messages 11 and 12", got)
	}
	// The window returns at most 10, newest first in the caller.
	for i := 20; i < 32; i++ {
		remember(strconv.Itoa(i), strconv.Itoa(i), 1700000000+5*60, nil)
	}
	remember("40", "40", 1700000000+5*60, nil)
	if got := state.history("40", "", "40"); len(got) != 10 {
		t.Fatalf("history window = %d entries, want 10", len(got))
	}
	// Thread branch: messages of one reply chain, no window cap.
	thread := newTelegramChatState("Chat", "")
	thread.rememberMessage(telegramRememberedMessage{id: "11", threadKey: "11", authorID: "555", authorName: "Deivi", sentAt: 1700000000, files: photo})
	thread.rememberMessage(telegramRememberedMessage{id: "12", threadKey: "11", authorID: "555", authorName: "Deivi", sentAt: 1700000000})
	thread.rememberMessage(telegramRememberedMessage{id: "13", threadKey: "11", authorID: "555", authorName: "Deivi", sentAt: 1700000000})
	if got := thread.history("11", "", "13"); len(got) != 2 || got[0].id != "11" || got[1].id != "12" {
		t.Fatalf("history thread = %+v, want messages 11 and 12", got)
	}
	// afterID is the lower bound (Bun link historyCursor).
	if got := thread.history("11", "11", "13"); len(got) != 1 || got[0].id != "12" {
		t.Fatalf("history thread after 11 = %+v, want only message 12", got)
	}
	// Dedup by id: the first sighting wins.
	thread.rememberMessage(telegramRememberedMessage{id: "11", threadKey: "11", authorID: "555", authorName: "Other", sentAt: 1700000000})
	if got := thread.history("11", "", "13"); got[0].authorName != "Deivi" {
		t.Fatalf("remember dedup author = %q, want %q", got[0].authorName, "Deivi")
	}
	// markGiven covers only the listed ids.
	thread.markGiven("11")
	if got := thread.history("11", "", "13"); !got[0].given || got[1].given {
		t.Fatalf("markGiven = %+v, want only message 11 given", got)
	}
}

func TestTelegramReplyFilesEarlierViaHistory(t *testing.T) {
	r, fake, turns, _ := newFileTelegramRegistry(t, testTelegramGroup)
	// A photo with no mention: no turn, but remembered.
	deliverTelegramMessage(t, r, testTelegramGroup, 1,
		telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11))
	if len(turns.calls) != 0 {
		t.Fatalf("turns after photo = %d, want 0", len(turns.calls))
	}
	// A text message mentioning the bot: the earlier photo rides
	// this turn (Bun #receive earlierFiles), newest first.
	deliverTelegramMessage(t, r, testTelegramGroup, 2,
		telegramGroupMentionMessage(testTelegramGroup, 12, "@testbot what is in this photo?"))
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	call := turns.calls[0]
	if len(call.draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 (the earlier photo)", call.draftIDs)
	}
	if got := draftBytes(t, r, call.draftIDs[0]); string(got) != "telegram-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	if !strings.Contains(call.text, "(Files of earlier messages, given with this one: Deivi: photo.jpg)") {
		t.Fatalf("turn text = %q, want the Bun given note", call.text)
	}
	getFiles := fake.callsFor("getFile")
	if len(getFiles) != 1 {
		t.Fatalf("getFile calls = %d, want 1", len(getFiles))
	}
	var params map[string]any
	if err := json.Unmarshal(getFiles[0].params, &params); err != nil {
		t.Fatalf("unmarshal getFile params: %v", err)
	}
	if params["file_id"] != "photo-1" {
		t.Fatalf("getFile file_id = %v, want photo-1", params["file_id"])
	}
}

func TestTelegramReplyFilesQuotedMessage(t *testing.T) {
	r, _, turns, _ := newFileTelegramRegistry(t, testTelegramGroup)
	photo := telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11)
	deliverTelegramMessage(t, r, testTelegramGroup, 1, photo)
	// A reply to the photo: the quoted message's files arrive
	// through the remembered history (Bun's quote path is dead
	// for Telegram — the parser never sets replyTo.messageId).
	reply := telegramMessage(testTelegramGroup, "group", 12, 555, "Deivi", "what is this?")
	reply["reply_to_message"] = photo
	deliverTelegramMessage(t, r, testTelegramGroup, 2, reply)
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	call := turns.calls[0]
	if len(call.draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 (the quoted photo)", call.draftIDs)
	}
	// The quote rides the Bun reply block now (the old "> author:
	// text" prefix was removed by the turn-context lane).
	if !strings.Contains(call.text, "--- the message this one replies to (context) ---") || !strings.Contains(call.text, "Deivi: photo.jpg") {
		t.Fatalf("turn text = %q, want the Bun reply block with the quoted photo", call.text)
	}
	if !strings.Contains(call.text, "(Files of earlier messages, given with this one: Deivi: photo.jpg)") {
		t.Fatalf("turn text = %q, want the Bun given note", call.text)
	}
}

func TestTelegramReplyFilesOwnFilesSkipEarlier(t *testing.T) {
	r, fake, turns, _ := newFileTelegramRegistry(t, testTelegramGroup)
	deliverTelegramMessage(t, r, testTelegramGroup, 1,
		telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11))
	// A reply with its own document: Bun hasOwnFiles skips the
	// earlier files entirely — only the own document rides.
	reply := telegramGroupDocumentMessage(testTelegramGroup, 12, "doc-1", "doc.pdf", "application/pdf", 7, "and this one?")
	reply["reply_to_message"] = telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11)
	deliverTelegramMessage(t, r, testTelegramGroup, 2, reply)
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	call := turns.calls[0]
	if len(call.draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 (only the own document)", call.draftIDs)
	}
	if strings.Contains(call.text, "Files of earlier messages") {
		t.Fatalf("turn text = %q, want no earlier-files note", call.text)
	}
	getFiles := fake.callsFor("getFile")
	if len(getFiles) != 1 {
		t.Fatalf("getFile calls = %d, want 1", len(getFiles))
	}
	var params map[string]any
	if err := json.Unmarshal(getFiles[0].params, &params); err != nil {
		t.Fatalf("unmarshal getFile params: %v", err)
	}
	if params["file_id"] != "doc-1" {
		t.Fatalf("getFile file_id = %v, want doc-1", params["file_id"])
	}
}

func TestTelegramReplyFilesAlreadyGivenNotRepeated(t *testing.T) {
	r, _, turns, _ := newFileTelegramRegistry(t, testTelegramGroup)
	// The photo's own turn runs (mention): its files are covered.
	photo := telegramGroupPhotoMessage(testTelegramGroup, 11, "photo-1", 11)
	photo["text"] = "@testbot look at this"
	photo["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 8}}
	deliverTelegramMessage(t, r, testTelegramGroup, 1, photo)
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 (the own photo)", turns.calls[0].draftIDs)
	}
	// A later message: the photo is not given again (Bun advances
	// the link historyCursor past it; Go marks it given).
	deliverTelegramMessage(t, r, testTelegramGroup, 2,
		telegramGroupMentionMessage(testTelegramGroup, 12, "@testbot and now?"))
	if len(turns.calls) != 2 {
		t.Fatalf("turns = %d, want 2", len(turns.calls))
	}
	if len(turns.calls[1].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none (already given)", turns.calls[1].draftIDs)
	}
	if strings.Contains(turns.calls[1].text, "Files of earlier messages") {
		t.Fatalf("turn text = %q, want no earlier-files note", turns.calls[1].text)
	}
}

func TestTelegramReplyFilesDirectSkipsEarlier(t *testing.T) {
	r, _, turns, _ := newFileTelegramRegistry(t, testTelegramChatID)
	// A direct message always turns, but Bun history is only for
	// non-direct chats: the earlier photo does not ride the next
	// direct message.
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 11, "photo-1", 11))
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	deliverTelegramMessage(t, r, testTelegramChatID, 2,
		telegramMessage(testTelegramChatID, "private", 12, 555, "Deivi", "and now?"))
	if len(turns.calls) != 2 {
		t.Fatalf("turns = %d, want 2", len(turns.calls))
	}
	if len(turns.calls[1].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none (DM has no earlier files)", turns.calls[1].draftIDs)
	}
	if strings.Contains(turns.calls[1].text, "Files of earlier messages") {
		t.Fatalf("turn text = %q, want no earlier-files note", turns.calls[1].text)
	}
}

func TestTelegramReplyFilesWindowCap(t *testing.T) {
	r, _, turns, _ := newFileTelegramRegistry(t, testTelegramGroup)
	// Ten earlier documents, all inside the 15-minute window:
	// all ten ride the next turn, newest first.
	for i := 11; i <= 20; i++ {
		deliverTelegramMessage(t, r, testTelegramGroup, i-10,
			telegramGroupDocumentMessage(testTelegramGroup, i, "doc-"+strconv.Itoa(i), "doc-"+strconv.Itoa(i)+".pdf", "application/pdf", 1, ""))
	}
	if len(turns.calls) != 0 {
		t.Fatalf("turns after documents = %d, want 0", len(turns.calls))
	}
	deliverTelegramMessage(t, r, testTelegramGroup, 11,
		telegramGroupMentionMessage(testTelegramGroup, 21, "@testbot all of these?"))
	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 10 {
		t.Fatalf("drafts = %d, want 10", len(turns.calls[0].draftIDs))
	}
	if !strings.Contains(turns.calls[0].text, "Files of earlier messages, given with this one:") {
		t.Fatalf("turn text = %q, want the Bun given note", turns.calls[0].text)
	}
	if strings.Contains(turns.calls[0].text, "not given") {
		t.Fatalf("turn text = %q, want no not-given note", turns.calls[0].text)
	}
}

func TestTelegramDownloadFilesSharedBudget(t *testing.T) {
	r, _, _, _ := newFileTelegramRegistry(t, testTelegramChatID)
	ctx := context.Background()
	conn := &MessagingConnection{WorkspaceID: testTelegramChatID}
	mk := func(prefix string, n int, size int64) []telegramInboundFile {
		out := make([]telegramInboundFile, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, telegramInboundFile{id: prefix + strconv.Itoa(i), name: prefix + strconv.Itoa(i) + ".pdf", size: size})
		}
		return out
	}
	// The 10-file cap is shared across the own and earlier
	// groups: 6 own + 6 earlier = 10 drafts, 2 skipped.
	budget := &telegramDownloadBudget{}
	own, skipped := r.telegramDownloadFiles(ctx, conn, mk("own-", 6, 1), budget)
	if len(own) != 6 || len(skipped) != 0 {
		t.Fatalf("own = %d drafts %d skipped, want 6/0", len(own), len(skipped))
	}
	earlier, skipped := r.telegramDownloadFiles(ctx, conn, mk("earlier-", 6, 1), budget)
	if len(earlier) != 4 || len(skipped) != 2 {
		t.Fatalf("earlier = %d drafts %d skipped, want 4/2", len(earlier), len(skipped))
	}
	if skipped[0].reason != "more than 10 files" {
		t.Fatalf("skip reason = %q, want %q", skipped[0].reason, "more than 10 files")
	}
	// The 250 MiB total cap is shared too: two 100 MiB own files
	// leave 50 MiB, so a third 100 MiB earlier file is too large.
	budget = &telegramDownloadBudget{}
	own, _ = r.telegramDownloadFiles(ctx, conn, []telegramInboundFile{
		{id: "big-1", name: "big.pdf", size: 100 * 1024 * 1024},
		{id: "big-2", name: "big2.pdf", size: 100 * 1024 * 1024},
	}, budget)
	if len(own) != 2 {
		t.Fatalf("own big = %d drafts, want 2", len(own))
	}
	earlier, skipped = r.telegramDownloadFiles(ctx, conn, []telegramInboundFile{{id: "big-3", name: "big3.pdf", size: 100 * 1024 * 1024}}, budget)
	if len(earlier) != 0 || len(skipped) != 1 || skipped[0].reason != "too large" {
		t.Fatalf("earlier big = %d drafts %+v, want 0 + too large", len(earlier), skipped)
	}
}
