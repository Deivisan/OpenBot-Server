package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// discordTestSnowflake returns the snowflake of a fixed millisecond
// timestamp, so history tests can build messages in and out of the
// 15-minute window without depending on the wall clock.
func discordTestSnowflake(ms int64) string {
	return strconv.FormatInt(discordSnowflakeAt(ms), 10)
}

const discordTestBaseMS = 1795000000000 // a fixed 2026 timestamp

// discordHistoryFixtureMessage builds one relay history message.
// The author id is a real snowflake: decodeDiscordHistory is
// strict (Bun decodeDiscordHistory) and rejects a non-snowflake
// author id.
func discordHistoryFixtureMessage(id, authorName string, bot bool, content, replyToID string, attachments []any) map[string]any {
	if attachments == nil {
		// The relay never sends null: decodeDiscordHistory is
		// strict and rejects a null attachments list.
		attachments = []any{}
	}
	m := map[string]any{
		"id": id, "authorId": discordTestSnowflake(discordTestBaseMS), "authorName": authorName,
		"authorIsBot": bot, "content": content,
		"replyToId": replyToID, "sentAt": "2026-12-09T00:00:00Z",
		"attachments": attachments, "embeds": []any{}, "forwarded": false,
	}
	if replyToID == "" {
		m["replyToId"] = nil
	}
	return m
}

// discordHistoryAnswer builds one relay listMessages answer body
// from history messages, in the order given.
func discordHistoryAnswer(messages ...map[string]any) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"messages": messages})
	return raw
}

// discordHistoryFake answers listMessages calls from a fixed
// channel history, filtering by the `after` cursor the way the
// relay does (only messages with a greater id), and answers every
// other op with a created message id.
func discordHistoryFake(t *testing.T, history []map[string]any) func(request map[string]any) (json.RawMessage, error) {
	t.Helper()
	return func(request map[string]any) (json.RawMessage, error) {
		if request["op"] != "listMessages" {
			return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
		}
		after, _ := request["after"].(string)
		afterNum, _ := discordSnowflakeNum(after)
		var out []map[string]any
		for _, m := range history {
			id, _ := m["id"].(string)
			n, ok := discordSnowflakeNum(id)
			if ok && n > afterNum {
				out = append(out, m)
			}
		}
		if out == nil {
			out = []map[string]any{}
		}
		return discordHistoryAnswer(out...), nil
	}
}

func TestDiscordSnowflakeRoundTrip(t *testing.T) {
	for _, ms := range []int64{discordTestBaseMS, discordTestBaseMS + 60_000, discordEpochMS} {
		if got := discordSnowflakeTime(discordSnowflakeAt(ms)); got != ms {
			t.Errorf("snowflakeTime(snowflakeAt(%d)) = %d, want %d", ms, got, ms)
		}
	}
	if n, ok := discordSnowflakeNum("m1"); ok || n != 0 {
		t.Errorf("discordSnowflakeNum(m1) = %d, %v, want 0, false", n, ok)
	}
	if _, ok := dynSnowflake(123.0); ok {
		t.Errorf("dynSnowflake(123.0) accepted a number snowflake")
	}
}

func TestDecodeDiscordHistory(t *testing.T) {
	attachment := map[string]any{
		"id": discordTestSnowflake(discordTestBaseMS), "filename": "a.pdf",
		"contentType": "application/pdf", "size": float64(10),
		"url": "https://cdn.discordapp.com/attachments/1/a.pdf",
	}
	body := discordHistoryAnswer(discordHistoryFixtureMessage(
		discordTestSnowflake(discordTestBaseMS), "Deivi", false, "hi", "", []any{attachment},
	))
	messages, err := decodeDiscordHistory(body)
	if err != nil {
		t.Fatalf("decodeDiscordHistory: %v", err)
	}
	if len(messages) != 1 || len(messages[0].attachments) != 1 || messages[0].attachments[0].name != "a.pdf" {
		t.Fatalf("messages = %+v, want one message with one attachment", messages)
	}
	// Over the 100-message cap.
	var many []map[string]any
	for i := 0; i < 101; i++ {
		many = append(many, discordHistoryFixtureMessage(
			discordTestSnowflake(discordTestBaseMS+int64(i)), "Deivi", false, "hi", "", nil,
		))
	}
	if _, err := decodeDiscordHistory(discordHistoryAnswer(many...)); err == nil {
		t.Errorf("101 messages decoded without error")
	}
	// A non-snowflake id.
	bad := discordHistoryAnswer(discordHistoryFixtureMessage("m1", "Deivi", false, "hi", "", nil))
	if _, err := decodeDiscordHistory(bad); err == nil {
		t.Errorf("non-snowflake id decoded without error")
	}
	// A missing field.
	missing := map[string]any{"messages": []any{map[string]any{"id": discordTestSnowflake(discordTestBaseMS)}}}
	raw, _ := json.Marshal(missing)
	if _, err := decodeDiscordHistory(raw); err == nil {
		t.Errorf("missing fields decoded without error")
	}
}

func TestDiscordHistoryPreceding(t *testing.T) {
	before := discordTestSnowflake(discordTestBaseMS)
	attachment := func(name string) []any {
		return []any{map[string]any{
			"id": discordTestSnowflake(discordTestBaseMS), "filename": name,
			"contentType": "application/pdf", "size": float64(10),
			"url": "https://cdn.discordapp.com/attachments/1/" + name,
		}}
	}
	history := []map[string]any{
		// 20 minutes before: outside the window.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-20*60_000), "Old", false, "old", "", attachment("old.pdf")),
		// 10 and 5 minutes before: inside the window.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-10*60_000), "Ana", false, "ten", "", attachment("ten.pdf")),
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-5*60_000), "Bia", false, "five", "", attachment("five.pdf")),
		// Bot post inside the window: filtered by #entries.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-2*60_000), "Bot", true, "beep", "", attachment("bot.pdf")),
		// No content at all: filtered by hasContent.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-60_000), "Empty", false, "", "", nil),
	}
	fake := &fakeDiscordCall{answer: discordHistoryFake(t, history)}
	driver := newDiscordTestDriver(fake)
	entries, err := driver.History(context.Background(), "c1", before, "", before)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (ten, five)", len(entries))
	}
	if entries[0].authorName != "Ana" || entries[1].authorName != "Bia" {
		t.Fatalf("entries = %+v, want Ana then Bia", entries)
	}
	if entries[0].files[0].name != "ten.pdf" || entries[1].files[0].name != "five.pdf" {
		t.Fatalf("entries files = %+v, want ten.pdf and five.pdf", entries)
	}
	// The after lower bound filters the older entry.
	entries, err = driver.History(context.Background(), "c1", before, discordTestSnowflake(discordTestBaseMS-10*60_000), before)
	if err != nil {
		t.Fatalf("History with after: %v", err)
	}
	if len(entries) != 1 || entries[0].authorName != "Bia" {
		t.Fatalf("entries with after = %+v, want only Bia", entries)
	}
	// A non-snowflake before id is an error, not a panic.
	if _, err := driver.History(context.Background(), "c1", "m1", "", "m1"); err == nil {
		t.Errorf("History with id m1 succeeded, want an error")
	}
}

func TestDiscordHistoryChain(t *testing.T) {
	root := discordTestSnowflake(discordTestBaseMS)
	before := discordTestSnowflake(discordTestBaseMS + 60_000)
	attachment := func(name string) []any {
		return []any{map[string]any{
			"id": discordTestSnowflake(discordTestBaseMS), "filename": name,
			"contentType": "application/pdf", "size": float64(10),
			"url": "https://cdn.discordapp.com/attachments/1/" + name,
		}}
	}
	botPost := discordTestSnowflake(discordTestBaseMS + 10_000)
	other := discordTestSnowflake(discordTestBaseMS + 20_000)
	history := []map[string]any{
		discordHistoryFixtureMessage(root, "Ana", false, "root", "", attachment("root.pdf")),
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS+5_000), "Bia", false, "reply", root, attachment("reply.pdf")),
		// The bot's own post in the chain: kept by #chain, dropped by #entries.
		discordHistoryFixtureMessage(botPost, "Bot", true, "working", root, nil),
		// A reply to the bot's post: in the chain.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS+15_000), "Cid", false, "again", botPost, attachment("again.pdf")),
		// A reply to another message: not in the chain.
		discordHistoryFixtureMessage(other, "Dan", false, "other", discordTestSnowflake(discordTestBaseMS+30_000), attachment("other.pdf")),
		// A bot post that does not reply to the root: not in the chain.
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS+25_000), "Bot", true, "noise", other, nil),
	}
	fake := &fakeDiscordCall{answer: discordHistoryFake(t, history)}
	driver := newDiscordTestDriver(fake)
	entries, err := driver.History(context.Background(), "c1", root, "", before)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3 (root, reply, again)", len(entries))
	}
	names := []string{entries[0].files[0].name, entries[1].files[0].name, entries[2].files[0].name}
	if names[0] != "root.pdf" || names[1] != "reply.pdf" || names[2] != "again.pdf" {
		t.Fatalf("entries files = %v, want root/reply/again", names)
	}
	// The listMessages pages start just before the root.
	calls := fake.callsFor("listMessages")
	if len(calls) != 1 {
		t.Fatalf("listMessages calls = %d, want 1", len(calls))
	}
	if calls[0]["limit"] != float64(100) {
		t.Errorf("limit = %v, want 100", calls[0]["limit"])
	}
	rootNum, _ := discordSnowflakeNum(root)
	if after, _ := calls[0]["after"].(string); after != strconv.FormatInt(rootNum-1, 10) {
		t.Errorf("after = %v, want root-1", calls[0]["after"])
	}
}

// discordHistoryRegistry builds a Discord transport registry whose
// fake relay answers listMessages from history and whose fake CDN
// serves fileBody bytes, so a full receive can be driven.
func discordHistoryRegistry(t *testing.T, fileBody []byte, history []map[string]any) (*Registry, *fakeDiscordCall, *discordCDNFixture, *fakeThreadRunner) {
	t.Helper()
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	f := newDiscordCDNFixture(t, fileBody, false)
	r.Files = files.New(t.TempDir())
	r.DiscordDownloadClient = f.client()
	r.DiscordDownloadBaseURL = f.srv.URL
	fake.answer = discordHistoryFake(t, history)
	return r, fake, f, threadRunner
}

func TestDiscordReplyFilesMergedIntoOwn(t *testing.T) {
	r, fake, cdn, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), nil)
	msg := discordFileMessage(cdn.url("/attachments/1/own.pdf"), "own.pdf", "application/pdf", 16, "see this")
	msg["replyTo"] = map[string]any{
		"messageId": "m0", "authorIsBot": false, "rootId": nil,
		"quote": map[string]any{
			"authorId": "u2", "authorName": "Ana", "content": "the file",
			"sentAt": "2026-12-09T00:00:00Z",
			"attachments": []any{map[string]any{
				"id": "a0", "filename": "quoted.pdf", "contentType": "application/pdf",
				"size": float64(16), "url": cdn.url("/attachments/1/quoted.pdf"),
			}},
			"embeds": []any{}, "forwarded": false,
		},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 2 {
		t.Fatalf("drafts = %d, want 2 (own + quoted)", len(threadRunner.calls[0].draftIDs))
	}
	if got := len(fake.callsFor("listMessages")); got != 1 {
		t.Fatalf("listMessages calls = %d, want 1: the history is still read for the prompt context (Bun #promptContext), even though own files suppress the earlier FILES", got)
	}
}

func TestDiscordEarlierFilesGiven(t *testing.T) {
	before := discordTestSnowflake(discordTestBaseMS)
	earlier := []map[string]any{
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-5*60_000), "Ana", false, "earlier", "", []any{map[string]any{
			"id": discordTestSnowflake(discordTestBaseMS), "filename": "earlier.pdf", "contentType": "application/pdf",
			"size": float64(16), "url": "",
		}}),
	}
	r, fake, f, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), earlier)
	// The history attachment URL must point at the fake CDN.
	earlier[0]["attachments"].([]any)[0].(map[string]any)["url"] = f.url("/attachments/1/earlier.pdf")
	msg := map[string]any{
		"id": before, "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "hello", "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %d, want 1 (the earlier file)", len(threadRunner.calls[0].draftIDs))
	}
	if !strings.Contains(threadRunner.calls[0].text, "(Files of earlier messages, given with this one: Ana: earlier.pdf)") {
		t.Fatalf("turn text = %q, want the given note", threadRunner.calls[0].text)
	}
	if got := len(fake.callsFor("listMessages")); got != 1 {
		t.Fatalf("listMessages calls = %d, want 1", got)
	}
}

func TestDiscordEarlierFilesNotGivenTwice(t *testing.T) {
	before := discordTestSnowflake(discordTestBaseMS)
	earlier := []map[string]any{
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-5*60_000), "Ana", false, "earlier", "", []any{map[string]any{
			"id": discordTestSnowflake(discordTestBaseMS), "filename": "earlier.pdf", "contentType": "application/pdf",
			"size": float64(16), "url": "",
		}}),
	}
	r, _, f, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), earlier)
	earlier[0]["attachments"].([]any)[0].(map[string]any)["url"] = f.url("/attachments/1/earlier.pdf")
	msg := map[string]any{
		"id": before, "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "hello", "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// A second message with no files of its own: the earlier file
	// already rode a turn and is not given again.
	msg2 := map[string]any{
		"id": discordTestSnowflake(discordTestBaseMS + 60_000), "channelId": testDiscordChannelID,
		"authorId": "u1", "authorName": "Deivi", "content": "again",
		"sentAt": "2026-12-09T00:01:00Z", "attachments": []any{},
	}
	deliverDiscordFileMessage(t, r, msg2)
	waitFor(t, func() bool { return len(threadRunner.calls) == 2 })
	if len(threadRunner.calls[1].draftIDs) != 0 {
		t.Fatalf("second turn drafts = %d, want 0: the earlier file was already given", len(threadRunner.calls[1].draftIDs))
	}
	if strings.Contains(threadRunner.calls[1].text, "(Files of earlier messages, given with this one:") {
		t.Fatalf("second turn text = %q, want no given note for the earlier file", threadRunner.calls[1].text)
	}
}

func TestDiscordEarlierFilesSharedCap(t *testing.T) {
	before := discordTestSnowflake(discordTestBaseMS)
	// Two earlier messages with six files each: 12 files reach
	// the download, so the 10-file cap leaves two not given.
	mkFiles := func(from int) []any {
		var out []any
		for i := 0; i < 6; i++ {
			out = append(out, map[string]any{
				"id": discordTestSnowflake(discordTestBaseMS + int64(from+i)), "filename": fmt.Sprintf("f%02d.pdf", from+i),
				"contentType": "application/pdf", "size": float64(16), "url": "",
			})
		}
		return out
	}
	earlier := []map[string]any{
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-5*60_000), "Ana", false, "earlier", "", mkFiles(0)),
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-4*60_000), "Ana", false, "earlier", "", mkFiles(6)),
	}
	r, _, f, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), earlier)
	for _, m := range earlier {
		for _, raw := range m["attachments"].([]any) {
			raw.(map[string]any)["url"] = f.url("/attachments/1/x.pdf")
		}
	}
	msg := map[string]any{
		"id": before, "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "hello", "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 10 {
		t.Fatalf("drafts = %d, want 10", len(threadRunner.calls[0].draftIDs))
	}
	// The newest files ride first (Bun toReversed): the second
	// message's files first, then the first message's; the last
	// two of the first message are the ones not given.
	if !strings.Contains(threadRunner.calls[0].text, "(Files of earlier messages that were not given: Ana: f04.pdf, Ana: f05.pdf)") {
		t.Fatalf("turn text = %q, want the not-given note for f04/f05", threadRunner.calls[0].text)
	}
}

func TestDiscordHistoryFailureKeepsTurn(t *testing.T) {
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		if request["op"] == "listMessages" {
			return nil, fmt.Errorf("relay down")
		}
		return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
	}
	msg := map[string]any{
		"id": discordTestSnowflake(discordTestBaseMS), "channelId": testDiscordChannelID,
		"authorId": "u1", "authorName": "Deivi", "content": "hello",
		"sentAt": "2026-12-09T00:00:00Z", "attachments": []any{},
	}
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, msg))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %d, want 0: history failed, the turn still runs", len(threadRunner.calls[0].draftIDs))
	}
	if threadRunner.calls[0].text != "hello" {
		t.Fatalf("turn text = %q, want hello without notes", threadRunner.calls[0].text)
	}
}
