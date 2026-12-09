package turns

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

type uiBlockSinkRecorder struct{ surfaced []UiBlockSurfaced }

func (r *uiBlockSinkRecorder) sink(block UiBlockSurfaced) { r.surfaced = append(r.surfaced, block) }

func uiBlockTestProducer(rec *uiBlockSinkRecorder) *UiBlockProducer {
	fixed := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	seq := 0
	return NewUiBlockProducer(UiBlockProducerOptions{
		Sink: rec.sink,
		Now:  func() time.Time { return fixed },
		NewID: func() string {
			seq++
			return "block-" + string(rune('a'+seq-1)) + "-id"
		},
		VaultReady: func() bool { return true },
		PlanCard: func(agentID string) (bool, *time.Duration) {
			wait := 5 * time.Minute
			return true, &wait
		},
		GmailDraft: func(ctx context.Context, draftID string) (*GmailDraft, error) {
			return &GmailDraft{
				From: "Me <me@example.com>", To: "Ann <ann@example.com>",
				Subject: "Hello", Body: "Hi Ann", Attachments: []string{"a.pdf"},
			}, nil
		},
	})
}

func uiBlockObs(name string, input any) ToolCallObservation {
	return ToolCallObservation{ToolCallID: "tc-1", Name: name, Status: "pending", UpdateKind: "tool_call", RawInput: input}
}

func uiBlockDecode(t *testing.T, text string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return decoded
}

func TestProducerAskUiValid(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	args := uiBlockDecode(t, `{"blockId":"my-card","block":{"type":"confirm","title":"Send?","actions":[{"id":"send","label":"Send"},{"id":"cancel","label":"Cancel"}]}}`)
	out := p.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", uiBlockObs("ask_ui", args))
	if out.Refusal != "" || out.Block == nil {
		t.Fatalf("outcome: %+v", out)
	}
	if out.Block.BlockID != "my-card" || out.Block.State.Status != teamapi.UiBlockStatusPending {
		t.Fatalf("block: %+v", out.Block)
	}
	if len(rec.surfaced) != 1 || rec.surfaced[0].AgentID != "agent1" || rec.surfaced[0].ToolCallID != "tc-1" {
		t.Fatalf("sink: %+v", rec.surfaced)
	}
	if len(rec.surfaced[0].Questions) != 1 || rec.surfaced[0].Questions[0].ID != teamapi.UiConfirmActionQuestionID {
		t.Fatalf("fallback questions: %+v", rec.surfaced[0].Questions)
	}
}

func TestProducerAskUiNamespacedAndInvalid(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	args := uiBlockDecode(t, `{"block":{"type":"quick_replies","options":[{"id":"yes","label":"Yes"}]}}`)
	out := p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("openbot_ask_ui", args))
	if out.Block == nil || out.Block.BlockID == "" {
		t.Fatalf("namespaced ask_ui outcome: %+v", out)
	}
	bad := uiBlockDecode(t, `{"block":{"type":"confirm","title":"T","actions":[{"id":"a","label":"Go"},{"id":"b","label":"Go"}]}}`)
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("ask_ui", bad))
	if out.Block != nil || !strings.Contains(out.Refusal, "breaks a rule") {
		t.Fatalf("invalid ask_ui outcome: %+v", out)
	}
	if len(rec.surfaced) != 1 {
		t.Fatalf("sink must hold only the valid block: %d", len(rec.surfaced))
	}
}

func TestProducerAcknowledgeRequest(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	args := uiBlockDecode(t, `{"message":"On it. Fixing the 502.","steps":[{"label":"First","step":"Read the logs"},{"label":"Then","step":"Patch and test"}],"startLabel":"Start","cancelLabel":"Cancel"}`)
	out := p.ObserveToolCall(context.Background(), "agent1", "t", "turn", uiBlockObs("acknowledge_request", args))
	if out.Block == nil {
		t.Fatalf("outcome: %+v", out)
	}
	if out.Block.Spec.Confirm == nil || len(out.Block.Spec.Confirm.Actions) != 2 {
		t.Fatalf("spec: %+v", out.Block.Spec.Confirm)
	}
	auto := out.Block.State.AutoAnswer
	if auto == nil || auto.ActionID != "start" || auto.At != "2026-01-01T10:05:00.000Z" {
		t.Fatalf("autoAnswer: %+v", auto)
	}
	// Disabled plan card refuses with the Bun gate text.
	p2 := NewUiBlockProducer(UiBlockProducerOptions{
		PlanCard: func(agentID string) (bool, *time.Duration) { return false, nil },
	})
	out = p2.ObserveToolCall(context.Background(), "agent1", "t", "turn", uiBlockObs("acknowledge_request", args))
	if out.Block != nil || !strings.Contains(out.Refusal, "plan card") {
		t.Fatalf("disabled outcome: %+v", out)
	}
}

func TestProducerLocationAndAPIKey(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	out := p.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Weather near you?"}`)))
	if out.Block == nil || !out.Block.Location || out.Block.Spec.Form == nil {
		t.Fatalf("location outcome: %+v", out)
	}
	field := out.Block.Spec.Form.Fields[0]
	if field.ID != teamapi.UiLocationFieldID || field.Secret == nil || !*field.Secret {
		t.Fatalf("location field: %+v", field)
	}
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("request_api_key", uiBlockDecode(t, `{"name":"OPENAI_API_KEY","title":"OpenAI API key for the script"}`)))
	if out.Block == nil || !out.Block.APIKey || out.Block.Spec.Form == nil || len(out.Block.Spec.Form.Fields) != 2 {
		t.Fatalf("api key outcome (vault ready): %+v", out.Block)
	}
	if out.Block.Spec.Form.Fields[1].ID != teamapi.UiAPIKeyScopeFieldID {
		t.Fatalf("scope field: %+v", out.Block.Spec.Form.Fields[1])
	}
	// Vault not ready: no scope field, no apiKey marker.
	p2 := NewUiBlockProducer(UiBlockProducerOptions{VaultReady: func() bool { return false }})
	out = p2.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("request_api_key", uiBlockDecode(t, `{"name":"OPENAI_API_KEY","title":"OpenAI API key"}`)))
	if out.Block == nil || out.Block.APIKey || len(out.Block.Spec.Form.Fields) != 1 {
		t.Fatalf("api key outcome (vault closed): %+v", out.Block)
	}
	// Bad env-var name refuses.
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("request_api_key", uiBlockDecode(t, `{"name":"openai","title":"Key"}`)))
	if out.Block != nil || out.Refusal == "" {
		t.Fatalf("bad name outcome: %+v", out)
	}
}

func TestProducerVaultItem(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	args := uiBlockDecode(t, `{"kind":"card","title":"Card for the flight","label":"Work card","nameOnCard":"Ann Example","expMonth":3,"expYear":2031}`)
	out := p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("request_vault_item", args))
	if out.Block == nil || out.Block.Vault == nil || out.Block.Vault.Kind != "card" {
		t.Fatalf("vault outcome: %+v", out)
	}
	fields := out.Block.Spec.Form.Fields
	byID := map[string]teamapi.UiFormField{}
	for _, field := range fields {
		byID[field.ID] = field
	}
	if byID["expiry"].Value == nil || *byID["expiry"].Value != "03/31" {
		t.Fatalf("expiry prefill: %+v", byID["expiry"])
	}
	if byID["number"].Secret == nil || !*byID["number"].Secret || byID["number"].Value != nil {
		t.Fatalf("number field must be secret and unprefilled: %+v", byID["number"])
	}
	// Misplaced field for the kind refuses naming the field.
	args = uiBlockDecode(t, `{"kind":"login","title":"Site login","number":"4111"}`)
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("request_vault_item", args))
	if out.Block != nil || !strings.Contains(out.Refusal, "number is not a field of a login") {
		t.Fatalf("misplaced outcome: %+v", out)
	}
}

func TestProducerHealth(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	args := uiBlockDecode(t, `{"reason":"How active were you?","types":["steps"],"start":"2025-12-25T10:00:00Z","interval":"day"}`)
	out := p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("read_health", args))
	if out.Block == nil || out.Block.Health == nil || out.Block.Health.Action != "read" {
		t.Fatalf("read outcome: %+v", out)
	}
	if out.Block.Health.End != "2026-01-01T10:00:00.000Z" {
		t.Fatalf("default end must be now: %s", out.Block.Health.End)
	}
	args = uiBlockDecode(t, `{"reason":"Log it","entries":[{"type":"steps","value":5000}]}`)
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("write_health", args))
	if out.Block == nil || out.Block.Health == nil || out.Block.Health.Action != "write" {
		t.Fatalf("write outcome: %+v", out)
	}
	if out.Block.Health.Entries[0].Start != "2026-01-01T10:00:00.000Z" {
		t.Fatalf("default start must be now: %+v", out.Block.Health.Entries[0])
	}
	args = uiBlockDecode(t, `{"reason":"Log it","entries":[{"type":"heartRate","value":10}]}`)
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", uiBlockObs("write_health", args))
	if out.Block != nil || out.Refusal == "" {
		t.Fatalf("out-of-range write must refuse: %+v", out)
	}
}

func TestProducerGmailDraftAndSkips(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	out := p.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("send_gmail_draft", uiBlockDecode(t, `{"draftId":"r123"}`)))
	if out.Block == nil || out.Block.Spec.Confirm == nil {
		t.Fatalf("gmail outcome: %+v", out)
	}
	preview := out.Block.Spec.Confirm.Preview
	if preview == nil || !strings.Contains(*preview, "```text\nHi Ann\n```") {
		t.Fatalf("gmail preview: %v", preview)
	}
	if len(out.Block.Spec.Confirm.Fields) != 4 {
		t.Fatalf("gmail fields (from/to/subject/attachments): %+v", out.Block.Spec.Confirm.Fields)
	}
	// No fetcher wired: honest refusal.
	p2 := NewUiBlockProducer(UiBlockProducerOptions{})
	out = p2.ObserveToolCall(context.Background(), "a", "t", "turn",
		uiBlockObs("send_gmail_draft", uiBlockDecode(t, `{"draftId":"r123"}`)))
	if out.Block != nil || !strings.Contains(out.Refusal, "cannot show Gmail drafts") {
		t.Fatalf("no-fetcher outcome: %+v", out)
	}
	// Non-ui tools and completed updates never derive.
	obs := uiBlockObs("bash", uiBlockDecode(t, `{"command":"ls"}`))
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", obs)
	if out.Block != nil || out.Refusal != "" {
		t.Fatalf("bash outcome: %+v", out)
	}
	obs = uiBlockObs("ask_ui", uiBlockDecode(t, `{"block":{"type":"quick_replies","options":[{"id":"y","label":"Y"}]}}`))
	obs.Status = "completed"
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", obs)
	if out.Block != nil {
		t.Fatal("completed tool call must not derive")
	}
	obs.Status = "pending"
	obs.UpdateKind = "tool_call_update"
	out = p.ObserveToolCall(context.Background(), "a", "t", "turn", obs)
	if out.Block != nil {
		t.Fatal("tool_call_update must not derive")
	}
	if len(rec.surfaced) != 1 {
		t.Fatalf("sink count: %d", len(rec.surfaced))
	}
}

func TestProducerSinkClosure(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	sink := p.ToolCallSink("agent9", "thread9", "turn9")
	sink(uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Where?"}`)))
	if len(rec.surfaced) != 1 || rec.surfaced[0].TurnID != "turn9" {
		t.Fatalf("closure sink: %+v", rec.surfaced)
	}
}
