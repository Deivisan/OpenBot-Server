package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the ui-block bridge (lane uiblock_bridge):
// exported persist-sink wrapper, thread/turn binding registry
// + Surface hook, the A/B respond bridge (legacy + responder
// info), status mapping, the ACP/fanout transport adapters,
// and two full producer->consumer->hold->agent flows through
// the real mcp transport. Fakes and TempDir-free state only;
// no network, no real userData or keys. Fixture helpers are
// reused from the sibling lane tests in this package
// (uiblocks_test.go, uiblocks_ext_test.go, uiblock_a/b_facets_test.go).

var uiblockBridgeNow = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

// --- exported persist sink (C2) ------------------------------------------

func TestUiBlockBridgePersistSinkWrapper(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-bridge-sink", "ask_ui", uiblockBConfirmPreviewArgs)

	driver := &Driver{}
	store := newFakeUiBlockStore()
	sink := driver.UiBlockPersistSink(store, UiBlockPersistOptions{})
	sink(surfaced)
	if len(store.inserts) != 1 {
		t.Fatalf("inserts=%d want 1", len(store.inserts))
	}
	insert := store.inserts[0]
	if insert.threadID != "thread1" || insert.turnID != "turn1" || insert.requestID != "tc-bridge-sink" {
		t.Fatalf("insert routing: %+v", insert)
	}

	// Threadless blocks are dropped (the sink's documented
	// guard — the reason the identity binding exists).
	threadless := surfaced
	threadless.ThreadID = ""
	sink(threadless)
	if len(store.inserts) != 1 {
		t.Fatalf("threadless block inserted: %d inserts", len(store.inserts))
	}

	// Skip seam drops without persisting.
	skipStore := newFakeUiBlockStore()
	skipSink := driver.UiBlockPersistSink(skipStore, UiBlockPersistOptions{
		Skip: func(agentID, threadID string) bool { return true },
	})
	skipSink(surfaced)
	if len(skipStore.inserts) != 0 {
		t.Fatalf("skipped block inserted: %d", len(skipStore.inserts))
	}
}

// --- binding registry + context ------------------------------------------

func TestUiBlockBridgeBindingRegistryTokenAndAgent(t *testing.T) {
	registry := NewUiBlockBindingRegistry()
	binding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"}

	if err := registry.BindToken("tok-1", binding); err != nil {
		t.Fatalf("BindToken: %v", err)
	}
	resolved, ok := registry.ResolveToken("tok-1")
	if !ok || resolved != binding {
		t.Fatalf("ResolveToken=%+v ok=%v", resolved, ok)
	}
	if _, ok := registry.ResolveToken("tok-other"); ok {
		t.Fatal("unknown token resolved")
	}
	if err := registry.BindToken("", binding); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("empty token err=%v", err)
	}
	if err := registry.BindToken("tok-2", UiBlockTurnBinding{AgentID: "agent1"}); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("invalid binding err=%v", err)
	}
	registry.RevokeToken("tok-1")
	if _, ok := registry.ResolveToken("tok-1"); ok {
		t.Fatal("revoked token still resolves")
	}

	// Agent-keyed: exactly one live binding resolves; two are
	// ambiguous (fail closed); revoke restores uniqueness.
	revoke1 := registry.BindAgent(binding)
	other := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread2", TurnID: "turn2"}
	revoke2 := registry.BindAgent(other)
	if _, err := registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeAmbiguousBinding) {
		t.Fatalf("ambiguous err=%v", err)
	}
	revoke2()
	resolved, err := registry.ResolveForAgent("agent1")
	if err != nil || resolved != binding {
		t.Fatalf("ResolveForAgent=%+v err=%v", resolved, err)
	}
	revoke1()
	if _, err := registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("after revoke err=%v", err)
	}
	if registry.Len() != 0 {
		t.Fatalf("Len=%d want 0", registry.Len())
	}
}

func TestUiBlockBridgeBindingContext(t *testing.T) {
	binding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"}
	ctx := WithUiBlockTurnBinding(context.Background(), binding)
	got, ok := UiBlockTurnBindingFromContext(ctx)
	if !ok || got != binding {
		t.Fatalf("FromContext=%+v ok=%v", got, ok)
	}
	// Invalid bindings never land; nil ctx never panics.
	if _, ok := UiBlockTurnBindingFromContext(WithUiBlockTurnBinding(context.Background(), UiBlockTurnBinding{AgentID: "a"})); ok {
		t.Fatal("invalid binding landed in ctx")
	}
	if _, ok := UiBlockTurnBindingFromContext(nil); ok {
		t.Fatal("nil ctx resolved a binding")
	}
	_ = WithUiBlockTurnBinding(nil, binding)
}

func TestUiBlockBridgeAttachAndApplyBinding(t *testing.T) {
	driver := &Driver{}
	// No registry attached: apply is a no-op (turn unchanged).
	if revoke := driver.applyUiBlockBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("apply without registry must be nil")
	}
	registry := NewUiBlockBindingRegistry()
	driver.AttachUiBlockBindingRegistry(registry)
	revoke := driver.applyUiBlockBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("apply with registry returned nil revoke")
	}
	binding, err := registry.ResolveForAgent("agent1")
	if err != nil || binding.ThreadID != "thread1" || binding.TurnID != "turn1" {
		t.Fatalf("bound=%+v err=%v", binding, err)
	}
	// Invalid binding (title-ask shape: no thread/turn) is nil.
	if revoke := driver.applyUiBlockBinding("agent1", "", ""); revoke != nil {
		t.Fatal("invalid binding must be nil")
	}
	revoke()
	if _, err := registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("after revoke err=%v", err)
	}
	driver.AttachUiBlockBindingRegistry(nil)
	if revoke := driver.applyUiBlockBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("detached registry must make apply nil")
	}
}

// --- Surface hook ---------------------------------------------------------

type uiBlockBridgeFakeProducer struct {
	outcome UiBlockOutcome
	calls   []struct {
		agentID, threadID, turnID string
		obs                       ToolCallObservation
	}
}

func (f *uiBlockBridgeFakeProducer) ObserveToolCall(_ context.Context, agentID, threadID, turnID string, obs ToolCallObservation) UiBlockOutcome {
	f.calls = append(f.calls, struct {
		agentID, threadID, turnID string
		obs                       ToolCallObservation
	}{agentID, threadID, turnID, obs})
	return f.outcome
}

func TestUiBlockBridgeSurfaceHookResolvesAndRefuses(t *testing.T) {
	registry := NewUiBlockBindingRegistry()
	binding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"}
	revoke := registry.BindAgent(binding)
	defer revoke()
	resolveAgent := func(context.Context) string { return "agent1" }

	fake := &uiBlockBridgeFakeProducer{outcome: UiBlockOutcome{Block: &teamapi.ConversationUiBlock{}}}
	hook := UiBlockBridgeSurfaceHookForTool("ask_ui", fake, registry, resolveAgent)
	args := map[string]any{"blockId": "b1"}
	if err := hook(context.Background(), "req-1", args); err != nil {
		t.Fatalf("Surface: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("producer calls=%d", len(fake.calls))
	}
	call := fake.calls[0]
	if call.agentID != "agent1" || call.threadID != "thread1" || call.turnID != "turn1" {
		t.Fatalf("binding routing: %+v", call)
	}
	if call.obs.ToolCallID != "req-1" || call.obs.Name != "ask_ui" || call.obs.Status != "pending" || call.obs.UpdateKind != "tool_call" {
		t.Fatalf("observation: %+v", call.obs)
	}
	if got, _ := call.obs.RawInput.(map[string]any); got["blockId"] != "b1" {
		t.Fatalf("RawInput=%+v", call.obs.RawInput)
	}

	// Context binding wins over the registry (and a mismatched
	// context agent refuses).
	ctxBinding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread-ctx", TurnID: "turn-ctx"}
	ctx := WithUiBlockTurnBinding(context.Background(), ctxBinding)
	if err := hook(ctx, "req-2", args); err != nil {
		t.Fatalf("Surface ctx binding: %v", err)
	}
	if last := fake.calls[len(fake.calls)-1]; last.threadID != "thread-ctx" {
		t.Fatalf("ctx binding not preferred: %+v", last)
	}
	mismatch := UiBlockBridgeSurfaceHookForTool("ask_ui", fake, registry, func(context.Context) string { return "agent-other" })
	if err := mismatch(ctx, "req-3", args); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("mismatched agent err=%v", err)
	}

	// Producer refusal surfaces as an error (the hold settles
	// cancelled; the agent reads the refusal, never hangs).
	refusing := &uiBlockBridgeFakeProducer{outcome: UiBlockOutcome{Refusal: "no plan card"}}
	refuseHook := UiBlockBridgeSurfaceHookForTool("acknowledge_request", refusing, registry, resolveAgent)
	err := refuseHook(context.Background(), "req-4", args)
	if err == nil || !strings.Contains(err.Error(), "no plan card") {
		t.Fatalf("refusal err=%v", err)
	}

	// No binding -> refusal; nil producer -> refusal.
	empty := NewUiBlockBindingRegistry()
	if err := UiBlockBridgeSurfaceHookForTool("ask_ui", fake, empty, resolveAgent)(context.Background(), "req-5", args); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("unbound err=%v", err)
	}
	if err := UiBlockBridgeSurfaceHookForTool("ask_ui", nil, registry, resolveAgent)(context.Background(), "req-6", args); err == nil {
		t.Fatal("nil producer surfaced a card")
	}
}

// --- respond bridge: routing, legacy asymmetry, status --------------------

func uiblockBridgeDriver(t *testing.T) (*Driver, *uiblockBTransport) {
	t.Helper()
	driver := &Driver{}
	transport := &uiblockBTransport{}
	consumerB := NewUiBlockAnswerConsumer(UiBlockAnswerConsumerOptions{
		Transport: transport,
		Store:     &uiblockBStore{},
		Now:       func() time.Time { return uiblockBridgeNow },
	})
	driver.AttachUiBlockAnswerConsumer(consumerB)
	return driver, transport
}

func TestUiBlockBridgeRespondUnknownAndLegacyB(t *testing.T) {
	driver, transport := uiblockBridgeDriver(t)
	// Unknown id: nobody owns it (ACP path runs).
	handled, err := driver.RespondUiBlockBridgePrompt(json.RawMessage(`"nope"`), map[string][]string{"action": {"Send"}})
	if handled || err != nil {
		t.Fatalf("unknown handled=%v err=%v", handled, err)
	}

	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-legacy", "ask_ui", uiblockBConfirmPreviewArgs)
	driver.uiBlockAnswerConsumerNow().Observe(surfaced)

	// Legacy seam (no info): a non-privileged card answers
	// fail-closed-style (Privileged=false suffices here).
	handled, err = driver.RespondUiBlockBridgePrompt(json.RawMessage(`"tc-legacy"`),
		map[string][]string{"action": {"Send"}})
	if !handled || err != nil {
		t.Fatalf("legacy answer handled=%v err=%v", handled, err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("transport calls=%d", transport.callCount())
	}
}

func TestUiBlockBridgeRespondPrivilegedGate(t *testing.T) {
	driver, transport := uiblockBridgeDriver(t)
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-danger", "ask_ui",
		`{"blockId":"danger-card","block":{"type":"confirm","title":"Delete it?","danger":true,"actions":[{"id":"delete","label":"Delete","style":"primary"},{"id":"cancel","label":"Cancel"}]}}`)
	driver.uiBlockAnswerConsumerNow().Observe(surfaced)
	id := json.RawMessage(`"tc-danger"`)
	answers := map[string][]string{"action": {"Delete"}}

	// Legacy seam: fail-closed -> 403, card stays pending.
	handled, err := driver.RespondUiBlockBridgePrompt(id, answers)
	if !handled || !errors.Is(err, ErrUiBlockBForbidden) {
		t.Fatalf("legacy danger handled=%v err=%v", handled, err)
	}
	if got := UiBlockBridgeHTTPStatus(err); got != http.StatusForbidden {
		t.Fatalf("legacy danger status=%d want 403", got)
	}
	if got := teamapi.UiBlockBridgeErrorStatus(err); got != http.StatusForbidden {
		t.Fatalf("teamapi carrier status=%d want 403", got)
	}
	if _, ok := driver.uiBlockAnswerConsumerNow().Pending("tc-danger"); !ok {
		t.Fatal("refused privileged answer consumed the card")
	}

	// Route seam with a privileged responder resolves it.
	handled, err = driver.RespondUiBlockBridgePromptWithInfo(context.Background(), id, answers,
		teamapi.UiBlockBridgeResponderInfo{PeerID: "phone-1", Privileged: true, HasInfo: true})
	if !handled || err != nil {
		t.Fatalf("privileged answer handled=%v err=%v", handled, err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("transport calls=%d", transport.callCount())
	}
}

func TestUiBlockBridgeRespondInvalidStaysHandled(t *testing.T) {
	driver, _ := uiblockBridgeDriver(t)
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-invalid", "ask_ui", uiblockBConfirmPreviewArgs)
	driver.uiBlockAnswerConsumerNow().Observe(surfaced)

	handled, err := driver.RespondUiBlockBridgePromptWithInfo(context.Background(),
		json.RawMessage(`"tc-invalid"`), map[string][]string{"nope": {"x"}},
		teamapi.UiBlockBridgeResponderInfo{Privileged: true, HasInfo: true})
	if !handled {
		t.Fatal("invalid answer must be handled (no ACP fallthrough)")
	}
	if !errors.Is(err, ErrUiBlockBInvalidAnswer) {
		t.Fatalf("err=%v want ErrUiBlockBInvalidAnswer", err)
	}
	if got := UiBlockBridgeHTTPStatus(err); got != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", got)
	}
	if _, ok := driver.uiBlockAnswerConsumerNow().Pending("tc-invalid"); !ok {
		t.Fatal("invalid answer consumed the card")
	}
}

func TestUiBlockBridgeHTTPStatusMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, http.StatusNoContent},
		{"A unknown", ErrUiBlockAUnknownPending, http.StatusConflict},
		{"A busy", ErrUiBlockABusy, http.StatusConflict},
		{"A invalid", ErrUiBlockAInvalidAnswer, http.StatusBadRequest},
		{"A not privileged", ErrUiBlockANotPrivileged, http.StatusForbidden},
		{"B not pending", ErrUiBlockBNotPending, http.StatusConflict},
		{"B claimed", ErrUiBlockBClaimed, http.StatusConflict},
		{"B invalid", ErrUiBlockBInvalidAnswer, http.StatusBadRequest},
		{"B forbidden", ErrUiBlockBForbidden, http.StatusForbidden},
		{"B closed", ErrUiBlockBClosed, http.StatusConflict},
		{"ACP unknown held", acp.ErrUnknownHeld, http.StatusConflict},
		{"transport unknown", mcp.ErrUiBlockTransportUnknownPending, http.StatusConflict},
		{"transport timeout", fmt.Errorf("%w: %w", mcp.ErrUiBlockTransportTimeout, context.DeadlineExceeded), http.StatusConflict},
		{"transport invalid id", mcp.ErrUiBlockTransportInvalidID, http.StatusBadRequest},
		{"wrapped sentinel", fmt.Errorf("route: %w", ErrUiBlockBClaimed), http.StatusConflict},
		{"unmapped", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UiBlockBridgeHTTPStatus(tt.err); got != tt.want {
				t.Fatalf("status(%v)=%d want %d", tt.err, got, tt.want)
			}
		})
	}
	// A pre-wrapped bridge error keeps its status.
	wrapped := uiBlockBridgeWrap(ErrUiBlockBForbidden)
	var carrier *UiBlockBridgeError
	if !errors.As(wrapped, &carrier) || carrier.HTTPStatus() != http.StatusForbidden {
		t.Fatalf("wrapped carrier=%v", wrapped)
	}
}

// --- transport adapters ----------------------------------------------------

func TestUiBlockBridgeTransportAdapters(t *testing.T) {
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	defer hold.Close()
	// Structural proofs (consumer seams x transport seams).
	var _ UiBlockAnswerTransport = hold
	var _ UiBlockExpireTransport = hold
	var _ UiBlockAResponder = NewUiBlockAResponder(hold)
	var _ UiBlockAResponder = NewUiBlockAResponder(nil)

	driver := &Driver{}
	fanout := driver.UiBlockFanoutTransport(hold)
	var _ mcp.UiBlockAnswerTransport = fanout
	var _ UiBlockAnswerTransport = fanout

	// A responder settles the hold with the exact payload.
	if err := hold.Register("tc-a"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	go func() {
		NewUiBlockAResponder(hold).RespondTool("tc-a", UiBlockAToolResult{Success: true, Text: `{"ok":true}`})
	}()
	result, err := hold.Wait(context.Background(), "tc-a")
	if err != nil || !result.Success || result.Text != `{"ok":true}` {
		t.Fatalf("hold result=%+v err=%v", result, err)
	}

	// ACP adapter with no live clients refuses as NotPending
	// (fanout then reports the inactive conflict, not 500).
	adapter := driver.UiBlockACPAnswerTransport()
	err = adapter.Answer(context.Background(), "nope", map[string][]string{"action": {"Send"}}, nil)
	if !errors.Is(err, ErrUiBlockBNotPending) {
		t.Fatalf("ACP adapter err=%v want ErrUiBlockBNotPending", err)
	}
	if got := UiBlockBridgeHTTPStatus(err); got != http.StatusConflict {
		t.Fatalf("adapter status=%d want 409", got)
	}
	// Cancelled ctx refuses before touching clients.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := adapter.Answer(ctx, "nope", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err=%v", err)
	}
}

// --- full flows: producer -> consumer -> hold -> agent ---------------------

func uiblockBridgeWaitPending(t *testing.T, pending func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pending() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestUiBlockBridgeFlowBThroughHold(t *testing.T) {
	driver := &Driver{}
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{Logf: t.Logf})
	defer hold.Close()
	store := &uiblockBStore{}
	consumerB := NewUiBlockAnswerConsumer(UiBlockAnswerConsumerOptions{
		Transport: driver.UiBlockFanoutTransport(hold),
		Store:     store,
		Now:       func() time.Time { return uiblockBridgeNow },
	})
	driver.AttachUiBlockAnswerConsumer(consumerB)

	persistStore := newFakeUiBlockStore()
	producer := NewUiBlockProducer(UiBlockProducerOptions{
		Sink: ChainUiBlockSinks(
			driver.UiBlockPersistSink(persistStore, UiBlockPersistOptions{}),
			consumerB.Sink(),
		),
		Now: func() time.Time { return uiblockBridgeNow },
		NewID: func() string {
			return "block-bridge-b"
		},
		VaultReady: func() bool { return true },
	})

	registry := NewUiBlockBindingRegistry()
	revoke := registry.BindAgent(UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"})
	defer revoke()

	captured := make(chan string, 1)
	surface := UiBlockBridgeSurfaceHookForTool("ask_ui", producer, registry,
		func(context.Context) string { return "agent1" })
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name: "ask_ui",
		Surface: func(ctx context.Context, requestID string, args map[string]any) error {
			captured <- requestID
			return surface(ctx, requestID, args)
		},
	})

	type outcome struct {
		value any
		err   error
	}
	askUIArgs := uiBlockDecode(t, uiblockBConfirmPreviewArgs).(map[string]any)
	done := make(chan outcome, 1)
	go func() {
		value, err := tool.Call(context.Background(), askUIArgs)
		done <- outcome{value, err}
	}()

	requestID := <-captured
	uiblockBridgeWaitPending(t, func() bool {
		_, ok := consumerB.Pending(requestID)
		return ok
	}, "consumer B pending")

	handled, err := driver.RespondUiBlockBridgePromptWithInfo(context.Background(),
		json.RawMessage(strconv.Quote(requestID)),
		map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — edited via bridge"}},
		teamapi.UiBlockBridgeResponderInfo{PeerID: "phone-1", PeerName: "Deivi", Privileged: true, HasInfo: true})
	if !handled || err != nil {
		t.Fatalf("bridge answer handled=%v err=%v", handled, err)
	}

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("tool Call: %v", out.err)
		}
		value, ok := out.value.(map[string]any)
		if !ok {
			t.Fatalf("tool value type %T", out.value)
		}
		if value["preview"] != "Hi Ann — edited via bridge" {
			t.Fatalf("tool preview=%v", value["preview"])
		}
		answers, _ := value["answers"].(map[string][]string)
		if len(answers["action"]) != 1 || answers["action"][0] != "Send" {
			t.Fatalf("tool answers=%v", answers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tool Call never returned")
	}

	if len(persistStore.inserts) != 1 || persistStore.inserts[0].threadID != "thread1" {
		t.Fatalf("persist inserts=%+v", persistStore.inserts)
	}
	if store.count() != 1 {
		t.Fatalf("frozen updates=%d", store.count())
	}
}

func TestUiBlockBridgeFlowAThroughHold(t *testing.T) {
	driver := &Driver{}
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{Logf: t.Logf})
	defer hold.Close()

	timers := &uiBlockAFakeTimers{}
	consumerA := NewUiBlockAFacetConsumer(UiBlockAFacetConsumerOptions{
		Responder: NewUiBlockAResponder(hold),
		Next:      driver.UiBlockPersistSink(newFakeUiBlockStore(), UiBlockPersistOptions{}),
		Now:       func() time.Time { return uiblockBridgeNow },
		AfterFunc: timers.afterFunc,
	})
	driver.AttachUiBlockAFacetConsumer(consumerA)

	producer := NewUiBlockProducer(UiBlockProducerOptions{
		Sink:       consumerA.Sink(),
		Now:        func() time.Time { return uiblockBridgeNow },
		NewID:      func() string { return "block-bridge-a" },
		VaultReady: func() bool { return true },
	})

	registry := NewUiBlockBindingRegistry()
	revoke := registry.BindAgent(UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"})
	defer revoke()

	captured := make(chan string, 1)
	surface := UiBlockBridgeSurfaceHookForTool("request_location", producer, registry,
		func(context.Context) string { return "agent1" })
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name: "request_location",
		Surface: func(ctx context.Context, requestID string, args map[string]any) error {
			captured <- requestID
			return surface(ctx, requestID, args)
		},
	})

	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := tool.Call(context.Background(), map[string]any{"reason": "Weather near you?"})
		done <- outcome{value, err}
	}()

	requestID := <-captured
	uiblockBridgeWaitPending(t, func() bool {
		_, ok := consumerA.Pending(requestID)
		return ok
	}, "consumer A pending")

	encoded := teamapi.EncodeSharedLocationAnswer(teamapi.SharedLocation{
		Latitude: -23.55, Longitude: -46.63, CapturedAt: "2026-01-01T09:59:00.000Z",
	})
	handled, err := driver.RespondUiBlockBridgePromptWithInfo(context.Background(),
		json.RawMessage(strconv.Quote(requestID)),
		map[string][]string{"location": {encoded}},
		teamapi.UiBlockBridgeResponderInfo{PeerID: "phone-1", Privileged: true, HasInfo: true})
	if !handled || err != nil {
		t.Fatalf("bridge answer handled=%v err=%v", handled, err)
	}

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("tool Call: %v", out.err)
		}
		raw, err := json.Marshal(out.value)
		if err != nil {
			t.Fatalf("marshal tool value: %v", err)
		}
		if !strings.Contains(string(raw), "-23.55") || !strings.Contains(string(raw), `"shared"`) {
			t.Fatalf("tool value=%s", raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tool Call never returned")
	}
	if consumerA.Len() != 0 {
		t.Fatalf("consumer A left %d pendings", consumerA.Len())
	}
}
