package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// fakeTurnInterrupt records interrupt calls and answers whether a
// turn was running. It stands in for the turn driver
// (Registry.TurnInterrupt), which the daemon wires to
// turns.Driver.Interrupt.
type fakeTurnInterrupt struct {
	calls []string
	stop  bool
}

func (f *fakeTurnInterrupt) interrupt(_ context.Context, agentID string) bool {
	f.calls = append(f.calls, agentID)
	return f.stop
}

// blockingTurnRunner blocks inside run until release closes, so a
// test can tap Stop mid-turn. It signals started on entry.
type blockingTurnRunner struct {
	started chan struct{}
	release chan struct{}
	reply   string
}

func (f *blockingTurnRunner) run(_ context.Context, agentID, text string, draftIDs []string) (string, string, string, error) {
	close(f.started)
	<-f.release
	return "turn-1", f.reply, "completed", nil
}

// workingStopToken reads the Stop token off a working status post
// (first sendMessage call): text "Working on it…" and one button
// with the s: prefix.
func workingStopToken(t *testing.T, call telegramCallRecord) string {
	t.Helper()
	params := sendMessageParams(t, call)
	if params["text"] != telegramWorkingText {
		t.Fatalf("working text = %v, want %q", params["text"], telegramWorkingText)
	}
	markup, _ := params["reply_markup"].(map[string]any)
	keyboard, _ := markup["inline_keyboard"].([]any)
	if len(keyboard) != 1 {
		t.Fatalf("inline_keyboard = %#v, want one row", markup["inline_keyboard"])
	}
	row, _ := keyboard[0].([]any)
	if len(row) != 1 {
		t.Fatalf("keyboard row = %#v, want one Stop button", row)
	}
	button, _ := row[0].(map[string]any)
	if button["text"] != telegramStopText {
		t.Fatalf("button text = %v, want %q", button["text"], telegramStopText)
	}
	data, _ := button["callback_data"].(string)
	if !strings.HasPrefix(data, "s:") {
		t.Fatalf("callback data = %q, want s: prefix", data)
	}
	return strings.TrimPrefix(data, "s:")
}

// tapStop delivers a stop callback tap for the token.
func tapStop(t *testing.T, r *Registry, updateID int, actorID int, token string) {
	t.Helper()
	body := telegramUpdateJSON(t, updateID, map[string]any{
		"callback_query": map[string]any{
			"id":      fmt.Sprintf("cb-%d", updateID),
			"from":    map[string]any{"id": actorID, "is_bot": false, "first_name": "Deivi"},
			"message": telegramMessage(testTelegramChatID, "private", 15, 555, "Deivi", "working?"),
			"data":    "s:" + token,
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
}

// deleteParams decodes the recorded deleteMessage calls' params.
func deleteParams(t *testing.T, fake *fakeTelegramCall) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, call := range fake.callsFor("deleteMessage") {
		var params map[string]any
		if err := json.Unmarshal(call.params, &params); err != nil {
			t.Fatalf("unmarshal delete params: %v", err)
		}
		out = append(out, params)
	}
	return out
}

func TestTelegramWorkingPostAndReplyEditsIt(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello bot"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// One working status post, then the reply edits it into the
	// answer (Bun postAnswer): no second send, no delete.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(sends))
	}
	token := workingStopToken(t, sends[0])
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (reply edits the working post)", len(edits))
	}
	if edits[0]["text"] != "ok" {
		t.Fatalf("edit text = %v, want %q", edits[0]["text"], "ok")
	}
	if edits[0]["message_id"] != float64(1) {
		t.Fatalf("edit message_id = %v, want 1 (the working post)", edits[0]["message_id"])
	}
	if len(fake.callsFor("deleteMessage")) != 0 {
		t.Fatalf("deleteMessage calls = %d, want 0", len(fake.callsFor("deleteMessage")))
	}
	// The turn settled, so the token is forgotten: a late tap is
	// ignored, with no interrupt and no edit.
	interrupt := &fakeTurnInterrupt{stop: true}
	r.TurnInterrupt = interrupt.interrupt
	tapStop(t, r, 2, 555, token)
	if len(interrupt.calls) != 0 {
		t.Fatalf("interrupt calls = %v, want none (token forgotten after settle)", interrupt.calls)
	}
	if len(editParams(t, fake)) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (late tap edits nothing)", len(editParams(t, fake)))
	}
}

func TestTelegramWorkingStopByAuthorInterrupts(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	runner := &blockingTurnRunner{started: make(chan struct{}), release: make(chan struct{}), reply: "done later"}
	r.TurnRunner = runner.run
	interrupt := &fakeTurnInterrupt{stop: true}
	r.TurnInterrupt = interrupt.interrupt
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "long task"),
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
	}()
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start within 2s")
	}
	// The working post went out before the turn started.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(sends))
	}
	token := workingStopToken(t, sends[0])
	tapStop(t, r, 2, 555, token)
	if len(interrupt.calls) != 1 || interrupt.calls[0] != "agent-1" {
		t.Fatalf("interrupt calls = %v, want [agent-1]", interrupt.calls)
	}
	// A second tap finds nothing: the token was claimed.
	tapStop(t, r, 3, 555, token)
	if len(interrupt.calls) != 1 {
		t.Fatalf("interrupt calls = %v, want 1 (second tap finds nothing)", interrupt.calls)
	}
	close(runner.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish within 2s")
	}
	// The reply edits the working post into the answer.
	edits := editParams(t, fake)
	if len(edits) != 1 || edits[0]["text"] != "done later" {
		t.Fatalf("edits = %+v, want one edit to %q", edits, "done later")
	}
}

func TestTelegramWorkingStopByOtherUserIgnored(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	runner := &blockingTurnRunner{started: make(chan struct{}), release: make(chan struct{}), reply: "ok"}
	r.TurnRunner = runner.run
	interrupt := &fakeTurnInterrupt{stop: true}
	r.TurnInterrupt = interrupt.interrupt
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "long task"),
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
	}()
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start within 2s")
	}
	token := workingStopToken(t, fake.callsFor("sendMessage")[0])
	// Anyone but the author is dropped (Bun posts a private
	// "only the requester" note — this host has no private-message
	// path yet) and the token stays live.
	tapStop(t, r, 2, 777, token)
	if len(interrupt.calls) != 0 {
		t.Fatalf("interrupt calls = %v, want none (wrong user)", interrupt.calls)
	}
	tapStop(t, r, 3, 555, token)
	if len(interrupt.calls) != 1 || interrupt.calls[0] != "agent-1" {
		t.Fatalf("interrupt calls = %v, want [agent-1] (author tap still works)", interrupt.calls)
	}
	close(runner.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish within 2s")
	}
}

func TestTelegramWorkingStopUnknownTokenIgnored(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	interrupt := &fakeTurnInterrupt{stop: true}
	r.TurnInterrupt = interrupt.interrupt
	tapStop(t, r, 1, 555, strings.Repeat("a", 32))
	if len(interrupt.calls) != 0 {
		t.Fatalf("interrupt calls = %v, want none (unknown token)", interrupt.calls)
	}
	if len(fake.callsFor("editMessageText")) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 (unknown stop edits nothing)", len(fake.callsFor("editMessageText")))
	}
}

func TestTelegramWorkingBusyRemovesIt(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.err = teamapi.ErrTurnBusy
	body := telegramUpdateJSON(t, 10, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 14, 555, "Deivi", "are you busy?"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// The turn never started: the working post is deleted and the
	// busy text goes out as a fresh message, as before.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working + busy)", len(sends))
	}
	if !strings.Contains(fmt.Sprint(sendMessageParams(t, sends[1])["text"]), "Too many requests are waiting") {
		t.Fatalf("second text = %v, want the busy text", sendMessageParams(t, sends[1])["text"])
	}
	deletes := deleteParams(t, fake)
	if len(deletes) != 1 || deletes[0]["message_id"] != float64(1) {
		t.Fatalf("deletes = %+v, want one delete of the working post", deletes)
	}
}

func TestTelegramWorkingEmptyReplyRemovesIt(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = ""
	body := telegramUpdateJSON(t, 17, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 32, 555, "Deivi", "say nothing"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// An empty reply deletes the working post and posts nothing.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post only)", len(fake.callsFor("sendMessage")))
	}
	deletes := deleteParams(t, fake)
	if len(deletes) != 1 || deletes[0]["message_id"] != float64(1) {
		t.Fatalf("deletes = %+v, want one delete of the working post", deletes)
	}
}

func TestTelegramWorkingFailureRemovesIt(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.err = errors.New("boom")
	body := telegramUpdateJSON(t, 18, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 33, 555, "Deivi", "break it"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// A failed turn deletes the working post and posts nothing.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post only)", len(fake.callsFor("sendMessage")))
	}
	deletes := deleteParams(t, fake)
	if len(deletes) != 1 || deletes[0]["message_id"] != float64(1) {
		t.Fatalf("deletes = %+v, want one delete of the working post", deletes)
	}
	reactions := fake.callsFor("setMessageReaction")
	if len(reactions) != 2 {
		t.Fatalf("reactions = %d, want 2 (received + failed)", len(reactions))
	}
}

func TestTelegramWorkingInterruptedEditsStopped(t *testing.T) {
	r, fake, runner := newLinkedTelegramRegistry(t, testTelegramChatID)
	runner.err = turns.ErrInterrupted
	body := telegramUpdateJSON(t, 19, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 34, 555, "Deivi", "stop me"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// An interrupted turn edits the working post to "Stopped."
	// (Bun finalPost for a cancelled turn) instead of deleting it.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post only)", len(fake.callsFor("sendMessage")))
	}
	edits := editParams(t, fake)
	if len(edits) != 1 || edits[0]["text"] != telegramStoppedText {
		t.Fatalf("edits = %+v, want one edit to %q", edits, telegramStoppedText)
	}
	if len(fake.callsFor("deleteMessage")) != 0 {
		t.Fatalf("deleteMessage calls = %d, want 0", len(fake.callsFor("deleteMessage")))
	}
	reactions := fake.callsFor("setMessageReaction")
	if len(reactions) != 2 {
		t.Fatalf("reactions = %d, want 2 (received + stopped)", len(reactions))
	}
	var second map[string]any
	if err := json.Unmarshal(reactions[1].params, &second); err != nil {
		t.Fatalf("unmarshal reaction params: %v", err)
	}
	list, _ := second["reaction"].([]any)
	if len(list) != 1 {
		t.Fatalf("second reaction = %#v, want one emoji", second["reaction"])
	}
	emoji, _ := list[0].(map[string]any)["emoji"].(string)
	if emoji != "🫡" {
		t.Fatalf("second reaction emoji = %q, want the stopped emoji", emoji)
	}
}

func TestTelegramWorkingMentionReplyPostsNew(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = "@123456789 hello"
	body := telegramUpdateJSON(t, 20, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 35, 555, "Deivi", "mention someone"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// A reply whose first chunk mentions a user is posted as a new
	// message and the working post is deleted (Bun postAnswer
	// skips the edit when the first chunk has a mention).
	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working + new reply)", len(sends))
	}
	if len(fake.callsFor("editMessageText")) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 (mention replies are not edited in)", len(fake.callsFor("editMessageText")))
	}
	deletes := deleteParams(t, fake)
	if len(deletes) != 1 || deletes[0]["message_id"] != float64(1) {
		t.Fatalf("deletes = %+v, want one delete of the working post", deletes)
	}
}
