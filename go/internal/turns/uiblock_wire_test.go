package turns

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the daemon wiring helper (lane
// uiblock_wire): construction, Attach gating/idempotence,
// Close, the K3 binding wrapper, and one full B flow through
// the wired tools. Fakes only; no network, no real
// userData or keys. Fixture helpers are reused from the
// sibling lane tests in this package (uiblock_bridge_test.go,
// uiblocks_ext_test.go, uiblock_b_facets_test.go).

// uiBlockWireStore is the combined fake: persistent-sink
// insert/probe plus consumer-B freeze writes. Mutex-guarded:
// the persist sink runs on the tool-call goroutine while the
// test polls for the insert.
type uiBlockWireStore struct {
	mu      sync.Mutex
	inserts []fakeUiBlockInsert
	rows    map[string]*teamapi.MessageRow
	updates int
}

func newUiBlockWireStore() *uiBlockWireStore {
	return &uiBlockWireStore{rows: map[string]*teamapi.MessageRow{}}
}

func (f *uiBlockWireStore) InsertMessageWithUiBlock(_ context.Context, threadID, messageID, turnID, requestID, text string, block *teamapi.ConversationUiBlock, questions []teamapi.AgentPromptQuestion) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inserts = append(f.inserts, fakeUiBlockInsert{
		threadID: threadID, messageID: messageID, turnID: turnID,
		requestID: requestID, text: text, block: block, questions: questions,
	})
	f.rows[threadID+"\n"+messageID] = &teamapi.MessageRow{MessageID: messageID}
	return nil
}

func (f *uiBlockWireStore) MessageRow(_ context.Context, threadID, messageID string) (*teamapi.MessageRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[threadID+"\n"+messageID], nil
}

func (f *uiBlockWireStore) UpdateMessageUiBlock(_ context.Context, _, _ string, _ *teamapi.ConversationUiBlock, _ *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates++
	return nil
}

func (f *uiBlockWireStore) firstInsert() (fakeUiBlockInsert, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inserts) == 0 {
		return fakeUiBlockInsert{}, false
	}
	return f.inserts[0], true
}

func (f *uiBlockWireStore) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates
}

// uiBlockWireAnnouncer records announce calls.
type uiBlockWireAnnouncer struct {
	calls [][]string
}

func (a *uiBlockWireAnnouncer) AnnounceUiBlockCapabilities(names []string) {
	a.calls = append(a.calls, append([]string(nil), names...))
}

func uiBlockWireDeps(driver *Driver, store *uiBlockWireStore) UiBlockDaemonWiringDeps {
	return UiBlockDaemonWiringDeps{
		Driver:     driver,
		Store:      store,
		VaultReady: func() bool { return true },
		Now:        func() time.Time { return uiblockBridgeNow },
		NewID:      func() string { return "block-wire" },
		Logf:       func(string, ...any) {},
	}
}

func uiBlockWireBridge(extra ...mcp.Tool) *mcp.Server {
	return mcp.New("openbot", "test", extra, nil)
}

func TestUiBlockDaemonWiringConstruction(t *testing.T) {
	driver := &Driver{}
	store := newUiBlockWireStore()
	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, store))
	t.Cleanup(w.Close)

	if w.Hold == nil || w.Registry == nil || w.ConsumerA == nil || w.ConsumerB == nil || w.Producer == nil {
		t.Fatalf("incomplete wiring: %+v", w)
	}
	if w.Hold.Closed() {
		t.Fatal("hold born closed")
	}

	wantNames := []string{"ask_ui", "acknowledge_request", "request_location", "read_health", "write_health", "request_vault_item"}
	gotNames := w.ToolNames()
	if len(gotNames) != len(wantNames) {
		t.Fatalf("ToolNames=%v want %v", gotNames, wantNames)
	}
	for i, name := range wantNames {
		if gotNames[i] != name {
			t.Fatalf("ToolNames[%d]=%q want %q (all=%v)", i, gotNames[i], name, gotNames)
		}
	}
	for _, name := range gotNames {
		if name == "request_api_key" {
			t.Fatal("request_api_key must never be offered")
		}
	}
	if tools := w.MCPTools(); len(tools) != len(wantNames) {
		t.Fatalf("MCPTools=%d want %d", len(tools), len(wantNames))
	}

	// Driver-side attaches happened at construction.
	if got := driver.uiBlockAnswerConsumerNow(); got != w.ConsumerB {
		t.Fatalf("consumer B not driver-attached: %v", got)
	}
	if got := driver.uiBlocksExt().producerNow(); got != w.Producer {
		t.Fatalf("producer not driver-attached: %v", got)
	}
	if got := driver.uiBlockAFacetConsumerNow(); got != w.ConsumerA {
		t.Fatalf("consumer A not driver-attached: %v", got)
	}
	revoke := driver.applyUiBlockBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("registry not driver-attached (applyUiBlockBinding nil)")
	}
	revoke()
}

func TestUiBlockDaemonWiringAttachAnnouncesIdempotent(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	announcer := &uiBlockWireAnnouncer{}
	bridge := uiBlockWireBridge(mcp.Tool{
		Name: "ping_tool",
		Call: func(context.Context, map[string]any) (any, error) { return "pong", nil },
	})

	want := []string{
		mcp.UiBlockVaultCapability,
		mcp.UiBlockHealthCapability,
		mcp.UiBlockLocationCapability,
		mcp.UiBlockAutoAnswerCapability,
		mcp.UiBlockPreviewEditCapability,
	}
	got := w.Attach(announcer, bridge)
	if len(got) != len(want) {
		t.Fatalf("announced=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("announced[%d]=%q want %q (all=%v)", i, got[i], want[i], got)
		}
	}
	if len(announcer.calls) != 1 {
		t.Fatalf("announcer calls=%d want 1", len(announcer.calls))
	}

	// Idempotent: second Attach announces nothing new and
	// returns the same set.
	again := w.Attach(announcer, bridge)
	if len(again) != len(want) || len(announcer.calls) != 1 {
		t.Fatalf("second Attach=%v calls=%d", again, len(announcer.calls))
	}
	if got := w.Announced(); len(got) != len(want) {
		t.Fatalf("Announced()=%v", got)
	}
}

func TestUiBlockDaemonWiringAttachGates(t *testing.T) {
	t.Run("nil bridge stays dark until a bridge arrives", func(t *testing.T) {
		w := NewUiBlockDaemonWiring(uiBlockWireDeps(&Driver{}, newUiBlockWireStore()))
		t.Cleanup(w.Close)
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, nil); got != nil {
			t.Fatalf("nil-bridge Attach announced=%v", got)
		}
		if len(announcer.calls) != 0 {
			t.Fatalf("announcer called %d times on nil bridge", len(announcer.calls))
		}
		got := w.Attach(announcer, uiBlockWireBridge())
		if len(got) != 5 || len(announcer.calls) != 1 {
			t.Fatalf("retry Attach=%v calls=%d", got, len(announcer.calls))
		}
	})

	t.Run("closed hold announces nothing", func(t *testing.T) {
		w := NewUiBlockDaemonWiring(uiBlockWireDeps(&Driver{}, newUiBlockWireStore()))
		t.Cleanup(w.Close)
		w.Hold.Close()
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, uiBlockWireBridge()); got != nil {
			t.Fatalf("closed-hold Attach announced=%v", got)
		}
		if len(announcer.calls) != 0 {
			t.Fatalf("announcer called %d times with closed hold", len(announcer.calls))
		}
	})

	t.Run("nil announcer registers but announces nothing", func(t *testing.T) {
		w := NewUiBlockDaemonWiring(uiBlockWireDeps(&Driver{}, newUiBlockWireStore()))
		t.Cleanup(w.Close)
		if got := w.Attach(nil, uiBlockWireBridge()); got != nil {
			t.Fatalf("nil-announcer Attach announced=%v", got)
		}
		announcer := &uiBlockWireAnnouncer{}
		// Registration cached from the first call: the
		// retry announces without re-registering.
		got := w.Attach(announcer, uiBlockWireBridge())
		if len(got) != 5 || len(announcer.calls) != 1 {
			t.Fatalf("retry with announcer=%v calls=%d", got, len(announcer.calls))
		}
	})

	t.Run("nil driver is inert", func(t *testing.T) {
		w := NewUiBlockDaemonWiring(UiBlockDaemonWiringDeps{})
		t.Cleanup(w.Close)
		if w.ConsumerA != nil || w.ConsumerB != nil || w.Producer != nil {
			t.Fatalf("inert wiring built consumers: %+v", w)
		}
		if len(w.ToolNames()) != 6 {
			t.Fatalf("inert ToolNames=%v", w.ToolNames())
		}
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, uiBlockWireBridge()); got != nil {
			t.Fatalf("inert Attach announced=%v", got)
		}
		if len(announcer.calls) != 0 {
			t.Fatalf("announcer called %d times for inert wiring", len(announcer.calls))
		}
		// The tools exist but refuse at Surface (no
		// producer) instead of hanging a call.
		tool := w.MCPTools()[0]
		ctx := mcp.WithAgentIdentity(context.Background(), "agent1")
		_, err := tool.Call(ctx, map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "no producer") {
			t.Fatalf("inert tool err=%v", err)
		}
	})
}

func TestUiBlockDaemonWiringBindTurnWrapper(t *testing.T) {
	driver := &Driver{}
	// No wiring: the K3 wrapper is a no-op (turn inalterado).
	if revoke := driver.ApplyUiBlockDaemonBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("wrapper without wiring must be nil")
	}

	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	revoke := driver.ApplyUiBlockDaemonBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("wrapper with wiring returned nil revoke")
	}
	binding, err := w.Registry.ResolveForAgent("agent1")
	if err != nil || binding.ThreadID != "thread1" || binding.TurnID != "turn1" {
		t.Fatalf("bound=%+v err=%v", binding, err)
	}
	revoke()
	if _, err := w.Registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("after revoke err=%v", err)
	}

	// Invalid binding (title-ask shape) binds nothing.
	if revoke := w.BindTurn("agent1", "", ""); revoke != nil {
		t.Fatal("invalid BindTurn must be nil")
	}
	if revoke := w.BindTurn("", "thread1", "turn1"); revoke != nil {
		t.Fatal("agentless BindTurn must be nil")
	}

	// Token seam (K7 shape): bind/resolve/revoke by token.
	tokenBinding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread9", TurnID: "turn9"}
	if err := w.BindToken("tok-wire", tokenBinding); err != nil {
		t.Fatalf("BindToken: %v", err)
	}
	if got, ok := w.Registry.ResolveToken("tok-wire"); !ok || got != tokenBinding {
		t.Fatalf("ResolveToken=%+v ok=%v", got, ok)
	}
	if err := w.BindToken("", tokenBinding); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("empty token err=%v", err)
	}
	w.Registry.RevokeToken("tok-wire")
}

func TestUiBlockDaemonWiringCloseIdempotent(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, newUiBlockWireStore()))
	revoke := w.BindTurn("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("BindTurn nil before close")
	}

	w.Close()
	w.Close() // idempotent: no panic, no double effects

	if !w.Hold.Closed() {
		t.Fatal("hold not closed")
	}
	if err := w.Hold.Register("x"); !errors.Is(err, mcp.ErrUiBlockTransportClosed) {
		t.Fatalf("Register after Close err=%v", err)
	}
	if w.Registry.Len() != 0 {
		t.Fatalf("registry Len=%d after Close", w.Registry.Len())
	}
	if got := driver.uiBlockAnswerConsumerNow(); got != nil {
		t.Fatalf("consumer B still attached: %v", got)
	}
	if revoke := driver.applyUiBlockBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("registry still attached after Close")
	}
	if revoke := driver.ApplyUiBlockDaemonBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("wiring slot still installed after Close")
	}
	if got := w.Attach(&uiBlockWireAnnouncer{}, uiBlockWireBridge()); got != nil {
		t.Fatalf("Attach after Close announced=%v", got)
	}
	revoke() // the pre-close revoke stays safe to call
}

func TestUiBlockDaemonWiringSurfaceRefusesWithoutBinding(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	tool := w.MCPTools()[0] // ask_ui
	ctx := mcp.WithAgentIdentity(context.Background(), "agent1")
	_, err := tool.Call(ctx, map[string]any{"blockId": "x"})
	if !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("unbound Surface err=%v want ErrUiBlockBridgeNoBinding", err)
	}
}

// Full B flow through the wired tools: bridge tool call ->
// Surface (producer via consumer A sink chain) -> persist ->
// consumer B pending -> route bridge answer -> tool returns
// the edited answer to the agent.
func TestUiBlockDaemonWiringFlowBThroughTools(t *testing.T) {
	driver := &Driver{}
	store := newUiBlockWireStore()
	w := NewUiBlockDaemonWiring(uiBlockWireDeps(driver, store))
	t.Cleanup(w.Close)

	announcer := &uiBlockWireAnnouncer{}
	if got := w.Attach(announcer, uiBlockWireBridge()); len(got) != 5 {
		t.Fatalf("Attach announced=%v", got)
	}

	revoke := driver.ApplyUiBlockDaemonBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("K3 wrapper returned nil")
	}
	defer revoke()

	var tool mcp.Tool
	for _, candidate := range w.MCPTools() {
		if candidate.Name == "ask_ui" {
			tool = candidate
		}
	}
	if tool.Name == "" {
		t.Fatal("ask_ui tool missing")
	}

	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	args := uiBlockDecode(t, uiblockBConfirmPreviewArgs).(map[string]any)
	ctx := mcp.WithAgentIdentity(context.Background(), "agent1")
	go func() {
		value, err := tool.Call(ctx, args)
		done <- outcome{value, err}
	}()

	// The persisted insert carries the request id the
	// hold/producer keyed the pending by.
	requestID := ""
	var insert fakeUiBlockInsert
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if first, ok := store.firstInsert(); ok {
			requestID = first.requestID
			insert = first
			break
		}
		time.Sleep(time.Millisecond)
	}
	if requestID == "" {
		t.Fatal("no card persisted (Surface/persist chain broken)")
	}
	if insert.threadID != "thread1" || insert.turnID != "turn1" {
		t.Fatalf("persist routing: %+v", insert)
	}
	uiblockBridgeWaitPending(t, func() bool {
		_, ok := w.ConsumerB.Pending(requestID)
		return ok
	}, "consumer B pending")

	handled, err := driver.RespondUiBlockBridgePromptWithInfo(context.Background(),
		json.RawMessage(strconv.Quote(requestID)),
		map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — edited via wiring"}},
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
		if value["preview"] != "Hi Ann — edited via wiring" {
			t.Fatalf("tool preview=%v", value["preview"])
		}
		answers, _ := value["answers"].(map[string][]string)
		if len(answers["action"]) != 1 || answers["action"][0] != "Send" {
			t.Fatalf("tool answers=%v", answers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tool Call never returned")
	}

	if got := store.updateCount(); got != 1 {
		t.Fatalf("frozen updates=%d want 1", got)
	}
}
