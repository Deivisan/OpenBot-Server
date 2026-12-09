package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

type fakeApprovalResponder struct {
	calls []approvalCall
	err   error
}

type approvalCall struct {
	requestID string
	decision  string
}

func (f *fakeApprovalResponder) respond(_ context.Context, requestID json.RawMessage, decision string) error {
	f.calls = append(f.calls, approvalCall{requestID: string(requestID), decision: decision})
	return f.err
}

func testPendingApprovalRequest() *acp.PendingRequest {
	return &acp.PendingRequest{
		ID:       json.RawMessage("1"),
		AgentID:  "agent-1",
		ThreadID: "thread-1",
		TurnID:   "turn-1",
		Cwd:      "/tmp",
		ToolKind: "execute",
		RawInput: "rm -rf /tmp/x",
		Options: []acp.PendingOption{
			{OptionID: "o1", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "o2", Name: "Deny", Kind: "reject_once"},
		},
	}
}

func newApprovalRegistry(t *testing.T) (*Registry, *fakeTelegramCall, *fakeApprovalResponder) {
	t.Helper()
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	responder := &fakeApprovalResponder{}
	r.ApprovalResponder = responder.respond
	r.recordTelegramTurnOrigin("agent-1", "thread-1", testTelegramChatID, "dm", "555")
	return r, fake, responder
}

// postApprovalCard mints a card and returns the accept/decline tokens.
func postApprovalCard(t *testing.T, r *Registry, fake *fakeTelegramCall) (accept, decline string) {
	t.Helper()
	r.HandlePendingApproval(testPendingApprovalRequest())
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (approval card)", len(sends))
	}
	params := sendMessageParams(t, sends[0])
	text, _ := params["text"].(string)
	if !strings.Contains(text, "Run a command") || !strings.Contains(text, "rm -rf /tmp/x") {
		t.Fatalf("card text = %q, want the kind and the command", text)
	}
	markup, _ := params["reply_markup"].(map[string]any)
	keyboard, _ := markup["inline_keyboard"].([]any)
	if len(keyboard) != 1 {
		t.Fatalf("inline_keyboard = %#v, want one row", markup["inline_keyboard"])
	}
	row, _ := keyboard[0].([]any)
	if len(row) != 2 {
		t.Fatalf("keyboard row = %#v, want Approve + Deny", row)
	}
	acceptData, _ := row[0].(map[string]any)["callback_data"].(string)
	declineData, _ := row[1].(map[string]any)["callback_data"].(string)
	if !strings.HasPrefix(acceptData, "a:") || !strings.HasPrefix(declineData, "d:") {
		t.Fatalf("callback data = %q / %q, want a: / d: prefixes", acceptData, declineData)
	}
	return strings.TrimPrefix(acceptData, "a:"), strings.TrimPrefix(declineData, "d:")
}

func tapApproval(t *testing.T, r *Registry, updateID int, actorID int, data string) {
	t.Helper()
	body := telegramUpdateJSON(t, updateID, map[string]any{
		"callback_query": map[string]any{
			"id":      fmt.Sprintf("cb-%d", updateID),
			"from":    map[string]any{"id": actorID, "is_bot": false, "first_name": "Deivi"},
			"message": telegramMessage(testTelegramChatID, "private", 15, 555, "Deivi", "approve?"),
			"data":    data,
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
}

func editParams(t *testing.T, fake *fakeTelegramCall) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, call := range fake.callsFor("editMessageText") {
		var params map[string]any
		if err := json.Unmarshal(call.params, &params); err != nil {
			t.Fatalf("unmarshal edit params: %v", err)
		}
		out = append(out, params)
	}
	return out
}

func TestTelegramApprovalCardAndAccept(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	accept, _ := postApprovalCard(t, r, fake)

	tapApproval(t, r, 21, 555, "a:"+accept)

	if len(responder.calls) != 1 || responder.calls[0].requestID != "1" || responder.calls[0].decision != "accept" {
		t.Fatalf("responder calls = %+v, want one accept of request 1", responder.calls)
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1", len(edits))
	}
	text, _ := edits[0]["text"].(string)
	if !strings.Contains(text, "Approved by @555") {
		t.Fatalf("edit text = %q, want the approved outcome", text)
	}
	if edits[0]["message_id"] != float64(1) {
		t.Fatalf("edit message_id = %v, want the posted card id", edits[0]["message_id"])
	}
}

func TestTelegramApprovalDecline(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	_, decline := postApprovalCard(t, r, fake)

	tapApproval(t, r, 22, 555, "d:"+decline)

	if len(responder.calls) != 1 || responder.calls[0].decision != "decline" {
		t.Fatalf("responder calls = %+v, want one decline", responder.calls)
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1", len(edits))
	}
	text, _ := edits[0]["text"].(string)
	if !strings.Contains(text, "Denied by @555") {
		t.Fatalf("edit text = %q, want the denied outcome", text)
	}
}

func TestTelegramApprovalDoubleTap(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	accept, _ := postApprovalCard(t, r, fake)

	tapApproval(t, r, 23, 555, "a:"+accept)
	tapApproval(t, r, 24, 555, "a:"+accept)

	if len(responder.calls) != 1 {
		t.Fatalf("responder calls = %d, want 1 (second tap finds nothing)", len(responder.calls))
	}
	edits := editParams(t, fake)
	if len(edits) != 2 {
		t.Fatalf("editMessageText calls = %d, want 2 (outcome + inactive)", len(edits))
	}
	text, _ := edits[1]["text"].(string)
	if !strings.Contains(text, "This request is no longer active.") {
		t.Fatalf("second edit text = %q, want the inactive text", text)
	}
}

func TestTelegramApprovalUnknownToken(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)

	tapApproval(t, r, 25, 555, "a:no-such-token")

	if len(responder.calls) != 0 {
		t.Fatalf("responder calls = %d, want 0", len(responder.calls))
	}
	answers := fake.callsFor("answerCallbackQuery")
	if len(answers) != 1 {
		t.Fatalf("answerCallbackQuery calls = %d, want 1 (spinner still stops)", len(answers))
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (inactive)", len(edits))
	}
	text, _ := edits[0]["text"].(string)
	if !strings.Contains(text, "This request is no longer active.") {
		t.Fatalf("edit text = %q, want the inactive text", text)
	}
}

func TestTelegramApprovalWrongUser(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	accept, _ := postApprovalCard(t, r, fake)

	// 777 did not start the turn: the tap is dropped, the card stays.
	tapApproval(t, r, 26, 777, "a:"+accept)

	if len(responder.calls) != 0 {
		t.Fatalf("responder calls = %d, want 0", len(responder.calls))
	}
	if len(editParams(t, fake)) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 (card stays for the requester)", len(editParams(t, fake)))
	}
}

func TestTelegramApprovalWrongConnection(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	accept, _ := postApprovalCard(t, r, fake)

	// The same token tapped in another chat: the token names a
	// pending of a different connection, so the card there goes
	// inactive and nothing resolves.
	other := testTelegramChatID + "9"
	if err := r.LinkTelegramChat(context.Background(), testTelegramBotID, other, "Other"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	body := telegramUpdateJSON(t, 27, map[string]any{
		"callback_query": map[string]any{
			"id":      "cb-27",
			"from":    map[string]any{"id": 555, "is_bot": false, "first_name": "Deivi"},
			"message": telegramMessage(other, "private", 15, 555, "Deivi", "approve?"),
			"data":    "a:" + accept,
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(other, body))

	if len(responder.calls) != 0 {
		t.Fatalf("responder calls = %d, want 0", len(responder.calls))
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (inactive)", len(edits))
	}
}

func TestTelegramApprovalExpired(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	now := time.Now()
	r.Now = func() time.Time { return now }
	accept, _ := postApprovalCard(t, r, fake)

	// Past the 600s TTL the token is gone.
	r.Now = func() time.Time { return now.Add(601 * time.Second) }
	tapApproval(t, r, 28, 555, "a:"+accept)

	if len(responder.calls) != 0 {
		t.Fatalf("responder calls = %d, want 0", len(responder.calls))
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (inactive)", len(edits))
	}
}

func TestTelegramApprovalQuestionSkipped(t *testing.T) {
	r, fake, _ := newApprovalRegistry(t)
	req := testPendingApprovalRequest()
	req.Options = []acp.PendingOption{{OptionID: "o1", Name: "Yes", Kind: "answer"}}

	r.HandlePendingApproval(req)

	if len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("sendMessage calls = %d, want 0 (questions never get a card)", len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramApprovalNoTelegramTurn(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	// No turn origin recorded: the turn was not started from
	// Telegram, so the approval belongs to the app UI.
	r.HandlePendingApproval(testPendingApprovalRequest())

	if len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("sendMessage calls = %d, want 0", len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramApprovalNoResponder(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	r.recordTelegramTurnOrigin("agent-1", "thread-1", testTelegramChatID, "dm", "555")
	accept, _ := postApprovalCard(t, r, fake)

	// No ApprovalResponder wired: the tap cannot release the turn,
	// so the card goes inactive.
	tapApproval(t, r, 29, 555, "a:"+accept)

	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (inactive)", len(edits))
	}
	text, _ := edits[0]["text"].(string)
	if !strings.Contains(text, "This request is no longer active.") {
		t.Fatalf("edit text = %q, want the inactive text", text)
	}
}

func TestTelegramApprovalResponderError(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)
	responder.err = fmt.Errorf("boom")
	accept, _ := postApprovalCard(t, r, fake)

	tapApproval(t, r, 30, 555, "a:"+accept)

	if len(responder.calls) != 1 {
		t.Fatalf("responder calls = %d, want 1", len(responder.calls))
	}
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (inactive)", len(edits))
	}
	text, _ := edits[0]["text"].(string)
	if !strings.Contains(text, "This request is no longer active.") {
		t.Fatalf("edit text = %q, want the inactive text", text)
	}
}

func TestTelegramApprovalStopDropped(t *testing.T) {
	r, fake, responder := newApprovalRegistry(t)

	// The stop button has no producer in Go (no working post), so
	// a stop tap is answered and dropped like before.
	tapApproval(t, r, 31, 555, "s:anything")

	if len(responder.calls) != 0 {
		t.Fatalf("responder calls = %d, want 0", len(responder.calls))
	}
	if len(editParams(t, fake)) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0", len(editParams(t, fake)))
	}
	answers := fake.callsFor("answerCallbackQuery")
	if len(answers) != 1 {
		t.Fatalf("answerCallbackQuery calls = %d, want 1", len(answers))
	}
}

func TestTelegramApprovalText(t *testing.T) {
	req := testPendingApprovalRequest()
	text := telegramApprovalText(req)
	if !strings.Contains(text, "OpenBot asks for approval to continue.") {
		t.Fatalf("text = %q, want the title", text)
	}
	if !strings.Contains(text, "**Run a command**") {
		t.Fatalf("text = %q, want the command kind", text)
	}
	req.ToolKind = "edit"
	if !strings.Contains(telegramApprovalText(req), "**Change files**") {
		t.Fatalf("edit text = %q, want the file-change kind", telegramApprovalText(req))
	}
	req.ToolKind = "bash"
	if !strings.Contains(telegramApprovalText(req), "**Get more permissions**") {
		t.Fatalf("other text = %q, want the permissions kind", telegramApprovalText(req))
	}
}

func TestTelegramDriverEdit(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	conn := r.telegramConnectionForAgent("agent-1")
	if conn == nil {
		t.Fatal("no Telegram connection for agent-1")
	}
	driver := r.telegramDriverFor(conn)
	if err := driver.Edit(context.Background(), testTelegramChatID, "42", "hello **world**"); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	edits := fake.callsFor("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1", len(edits))
	}
	var params map[string]any
	if err := json.Unmarshal(edits[0].params, &params); err != nil {
		t.Fatalf("unmarshal edit params: %v", err)
	}
	if params["parse_mode"] != "HTML" {
		t.Fatalf("parse_mode = %v, want HTML", params["parse_mode"])
	}
	text, _ := params["text"].(string)
	if !strings.Contains(text, "<b>world</b>") {
		t.Fatalf("text = %q, want the rendered bold", text)
	}
	if params["message_id"] != float64(42) {
		t.Fatalf("message_id = %v, want 42", params["message_id"])
	}
}
