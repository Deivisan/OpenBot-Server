package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// fakeSideQuestioner records the ask and answers canned text/error.
type fakeSideQuestioner struct {
	answer string
	err    error
	calls  []SideQuestionInput
}

func (f *fakeSideQuestioner) AskSideQuestion(_ context.Context, in SideQuestionInput) (string, error) {
	f.calls = append(f.calls, in)
	return f.answer, f.err
}

// fakeSideQuestionHiddenStore is a HiddenAgentStore with a fixed set.
type fakeSideQuestionHiddenStore struct {
	set map[string]bool
}

func (f fakeSideQuestionHiddenStore) HiddenSet() map[string]bool { return f.set }
func (f fakeSideQuestionHiddenStore) Snapshot() []hidden.Entry   { return nil }
func (f fakeSideQuestionHiddenStore) Set(string, bool) ([]hidden.Entry, error) {
	return nil, nil
}

func sideQuestionRouter(t *testing.T, fake *fakeSideQuestioner) (*Router, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("agent-1", `{"id":"agent-1","name":"Ada"}`)
	router := NewRouter(store, "test")
	router.WithSideQuestions(fake, store)
	return router, store
}

func sideQuestionBody(t *testing.T, body map[string]any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func sideQuestionResultText(t *testing.T, result Result) string {
	t.Helper()
	encoded, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestSideQuestionSuccess(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "The --force flag."}
	router, _ := sideQuestionRouter(t, fake)

	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId":  "agent-1",
		"question": "  What does it do?  ",
		"earlier":  []any{map[string]any{"question": "Which flag?", "answer": "The --force flag."}},
	}))
	if result.Status != 200 {
		t.Fatalf("ask: status %d body %v, want 200", result.Status, result.Body)
	}
	if body := sideQuestionResultText(t, result); !strings.Contains(body, `"answer":"The --force flag."`) {
		t.Errorf("ask body = %s, want the fake answer", body)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("producer calls = %d, want 1", len(fake.calls))
	}
	call := fake.calls[0]
	if call.AgentID != "agent-1" || call.Question != "What does it do?" {
		t.Errorf("producer input = %+v, want trimmed question for agent-1", call)
	}
	if len(call.Earlier) != 1 || call.Earlier[0].Question != "Which flag?" || call.Earlier[0].Answer != "The --force flag." {
		t.Errorf("producer earlier = %+v, want the wire turn", call.Earlier)
	}
	if call.TaskID != nil {
		t.Errorf("producer TaskID = %v, want nil", *call.TaskID)
	}
}

func TestSideQuestionTaskIDPassesThrough(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "in thread"}
	router, _ := sideQuestionRouter(t, fake)

	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "What changed?", "earlier": []any{}, "taskId": "task-1",
	}))
	if result.Status != 200 {
		t.Fatalf("ask in thread: status %d body %v, want 200", result.Status, result.Body)
	}
	if len(fake.calls) != 1 || fake.calls[0].TaskID == nil || *fake.calls[0].TaskID != "task-1" {
		t.Errorf("producer input = %+v, want taskId task-1", fake.calls)
	}
}

func TestSideQuestionAnswerSlicedToContractLimit(t *testing.T) {
	fake := &fakeSideQuestioner{answer: strings.Repeat("a", SideQuestionTextLimit+5)}
	router, _ := sideQuestionRouter(t, fake)

	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "long?", "earlier": []any{},
	}))
	if result.Status != 200 {
		t.Fatalf("ask: status %d, want 200", result.Status)
	}
	body, ok := result.Body.(map[string]any)
	if !ok {
		t.Fatalf("body type %T, want map", result.Body)
	}
	answer, _ := body["answer"].(string)
	if utf16Len(answer) != SideQuestionTextLimit {
		t.Errorf("answer length = %d UTF-16 units, want %d", utf16Len(answer), SideQuestionTextLimit)
	}
}

func TestSideQuestionUnwiredIsHonest400(t *testing.T) {
	store := newFakeStore()
	store.addAgent("agent-1", `{"id":"agent-1"}`)
	router := NewRouter(store, "test")
	if announced := router.WithSideQuestions(nil, store); announced != nil {
		t.Fatalf("WithSideQuestions(nil) announced %v, want nil", announced)
	}
	for _, capability := range router.Capabilities() {
		if capability == SideQuestionCapability || capability == SideQuestionThreadsCapability {
			t.Fatalf("capabilities announce %q without a producer", capability)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil (unannounced routes need no handler)", err)
	}

	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "Hello?", "earlier": []any{},
	}))
	if result.Status != 400 {
		t.Fatalf("unwired ask: status %d, want 400", result.Status)
	}
	if body := sideQuestionResultText(t, result); !strings.Contains(body, sideQuestionUnsupportedText) {
		t.Errorf("unwired ask body = %s, want the unsupported text", body)
	}
}

func TestSideQuestionPeerWithoutCapabilityIs400(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "unused"}
	router, _ := sideQuestionRouter(t, fake)
	body := sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "Hello?", "earlier": []any{},
	})

	peer := PeerContext{MemberID: "member-1", Capabilities: []string{"some-other-v1"}}
	result := router.DispatchPeer(context.Background(), "POST", SideQuestionRoute, peer, body)
	if result.Status != 400 {
		t.Fatalf("ask without capability: status %d, want 400", result.Status)
	}
	if len(fake.calls) != 0 {
		t.Errorf("producer calls = %d, want 0", len(fake.calls))
	}

	peer.Capabilities = []string{SideQuestionCapability}
	result = router.DispatchPeer(context.Background(), "POST", SideQuestionRoute, peer, body)
	if result.Status != 200 {
		t.Fatalf("ask with capability: status %d body %v, want 200", result.Status, result.Body)
	}
}

func TestSideQuestionMalformedIs400AndNeverReachesProducer(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "unused"}
	router, _ := sideQuestionRouter(t, fake)

	cases := map[string]map[string]any{
		"blank question":      {"agentId": "agent-1", "question": "   ", "earlier": []any{}},
		"earlier not array":   {"agentId": "agent-1", "question": "Why?", "earlier": "none"},
		"earlier missing":     {"agentId": "agent-1", "question": "Why?"},
		"agentId missing":     {"question": "Why?", "earlier": []any{}},
		"empty taskId":        {"agentId": "agent-1", "question": "Why?", "earlier": []any{}, "taskId": ""},
		"taskId null":         {"agentId": "agent-1", "question": "Why?", "earlier": []any{}, "taskId": nil},
		"turn missing answer": {"agentId": "agent-1", "question": "Why?", "earlier": []any{map[string]any{"question": "q?"}}},
	}
	for name, body := range cases {
		result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, body))
		if result.Status != 400 {
			t.Errorf("%s: status %d, want 400", name, result.Status)
		}
		if text := sideQuestionResultText(t, result); !strings.Contains(text, sideQuestionRequestFailedText) {
			t.Errorf("%s: body = %s, want the fixed requestFailed text", name, text)
		}
	}
	// Over-limit earlier turns and answers.
	tooMany := make([]any, 0, 21)
	for i := 0; i < 21; i++ {
		tooMany = append(tooMany, map[string]any{"question": "q", "answer": "a"})
	}
	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "Why?", "earlier": tooMany,
	}))
	if result.Status != 400 {
		t.Errorf("21 earlier turns: status %d, want 400", result.Status)
	}
	result = router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "Why?",
		"earlier": []any{map[string]any{"question": "q", "answer": strings.Repeat("a", sideQuestionAnswerLimit+1)}},
	}))
	if result.Status != 400 {
		t.Errorf("over-limit earlier answer: status %d, want 400", result.Status)
	}
	if len(fake.calls) != 0 {
		t.Errorf("producer calls = %d, want 0 for every malformed ask", len(fake.calls))
	}
}

func TestSideQuestionUnknownAndHiddenAgentIs404(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "unused"}
	router, store := sideQuestionRouter(t, fake)
	store.addAgent("agent-hidden", `{"id":"agent-hidden"}`)
	router.WithHiddenAgents(fakeSideQuestionHiddenStore{set: map[string]bool{"agent-hidden": true}})

	for _, agentID := range []string{"agent-gone", "agent-hidden"} {
		result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, sideQuestionBody(t, map[string]any{
			"agentId": agentID, "question": "Hello?", "earlier": []any{},
		}))
		if result.Status != 404 {
			t.Errorf("ask to %s: status %d, want 404", agentID, result.Status)
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("producer calls = %d, want 0", len(fake.calls))
	}
}

func TestSideQuestionBusyAndFailureAre409(t *testing.T) {
	body := sideQuestionBody(t, map[string]any{
		"agentId": "agent-1", "question": "busy?", "earlier": []any{},
	})

	busyFake := &fakeSideQuestioner{err: ErrSideQuestionBusy}
	router, _ := sideQuestionRouter(t, busyFake)
	result := router.Dispatch(context.Background(), "POST", SideQuestionRoute, body)
	if result.Status != 409 {
		t.Fatalf("busy ask: status %d, want 409", result.Status)
	}
	if text := sideQuestionResultText(t, result); !strings.Contains(text, sideQuestionBusyText) {
		t.Errorf("busy ask body = %s, want the busy text", text)
	}

	failFake := &fakeSideQuestioner{err: errors.New("provider exploded")}
	router, _ = sideQuestionRouter(t, failFake)
	result = router.Dispatch(context.Background(), "POST", SideQuestionRoute, body)
	if result.Status != 409 {
		t.Fatalf("failed ask: status %d, want 409", result.Status)
	}
	if text := sideQuestionResultText(t, result); !strings.Contains(text, sideQuestionFailedText) {
		t.Errorf("failed ask body = %s, want the failed text (never a bare 500)", text)
	}

	wrappedFake := &fakeSideQuestioner{err: fmt.Errorf("turns: ask side question: %w", ErrSideQuestionBusy)}
	router, _ = sideQuestionRouter(t, wrappedFake)
	result = router.Dispatch(context.Background(), "POST", SideQuestionRoute, body)
	if result.Status != 409 {
		t.Fatalf("wrapped busy ask: status %d, want 409", result.Status)
	}
	if text := sideQuestionResultText(t, result); !strings.Contains(text, sideQuestionBusyText) {
		t.Errorf("wrapped busy ask body = %s, want the busy text (errors.Is)", text)
	}
}

func TestSideQuestionAnnouncesBothCapabilitiesWithProducer(t *testing.T) {
	fake := &fakeSideQuestioner{answer: "ok"}
	router, _ := sideQuestionRouter(t, fake)
	announced := map[string]bool{}
	for _, capability := range router.Capabilities() {
		announced[capability] = true
	}
	// The live driver resolves task threads, so the thread scope is
	// honoured: both entries announce with the producer attached.
	for _, want := range []string{SideQuestionCapability, SideQuestionThreadsCapability} {
		if !announced[want] {
			t.Errorf("capabilities %v do not announce %q with a producer attached", router.Capabilities(), want)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil with the producer attached", err)
	}
}
