package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Hermetic tests for the final ui-block wiring (lane
// uiblock_final): construction + announce gate, binding
// (agent/token/identity), the dynamic vault saver (K8), the
// respond bridge (K4 shape), and full A/B flows through the
// final tools. Fakes and temp state only; no network, no real
// userData or keys. Fixture helpers are reused from the
// sibling lane tests in this package (uiblock_wire_test.go
// store/announcer/bridge, uiblock_bridge_test.go waits).

func uiBlockFinalDeps(driver *Driver, store *uiBlockWireStore) UiBlockFinalWiringDeps {
	var seq atomic.Int64
	return UiBlockFinalWiringDeps{
		Driver:     driver,
		Store:      store,
		VaultReady: func() bool { return true },
		Now:        func() time.Time { return uiblockBridgeNow },
		NewID:      func() string { return fmt.Sprintf("block-final-%d", seq.Add(1)) },
		Logf:       func(string, ...any) {},
	}
}

func uiBlockFinalTool(t *testing.T, w *UiBlockFinalWiring, name string) mcp.Tool {
	t.Helper()
	for _, tool := range w.MCPTools() {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q missing from %v", name, w.ToolNames())
	return mcp.Tool{}
}

func TestUiBlockFinalWiringConstructionAndAttach(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	if w.Hold == nil || w.Registry == nil || w.ConsumerA == nil || w.ConsumerB == nil || w.Producer == nil {
		t.Fatalf("incomplete final wiring: %+v", w)
	}
	if w.DaemonWiring() == nil || w.DaemonWiring().Hold != w.Hold || w.DaemonWiring().Registry != w.Registry {
		t.Fatal("inner wiring mirrors must be the same objects")
	}
	// No vault source supplied: saver stays nil (honest vault
	// failure), never a fabricated one.
	if w.VaultSaver() != nil {
		t.Fatal("saver without a vault source must be nil")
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

	if ready, missing := w.Ready(); !ready || len(missing) != 0 {
		t.Fatalf("Ready=%v missing=%v want ready", ready, missing)
	}
	if got := driver.uiBlockFinalWiringNow(); got != w {
		t.Fatalf("final slot=%v want the wiring", got)
	}
	if got := driver.uiBlockAnswerConsumerNow(); got != w.ConsumerB {
		t.Fatalf("consumer B not driver-attached: %v", got)
	}
	if got := driver.uiBlockBindingRegistryNow(); got != w.Registry {
		t.Fatalf("registry not driver-attached: %v", got)
	}

	announcer := &uiBlockWireAnnouncer{}
	got := w.Attach(announcer, uiBlockWireBridge())
	want := []string{
		mcp.UiBlockVaultCapability,
		mcp.UiBlockHealthCapability,
		mcp.UiBlockLocationCapability,
		mcp.UiBlockAutoAnswerCapability,
		mcp.UiBlockPreviewEditCapability,
	}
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
	again := w.Attach(announcer, uiBlockWireBridge())
	if len(again) != len(want) || len(announcer.calls) != 1 {
		t.Fatalf("second Attach=%v calls=%d", again, len(announcer.calls))
	}
	if got := w.Announced(); len(got) != len(want) {
		t.Fatalf("Announced()=%v", got)
	}
}

func TestUiBlockFinalWiringAttachGates(t *testing.T) {
	t.Run("nil bridge stays dark until a bridge arrives", func(t *testing.T) {
		w := NewUiBlockFinalWiring(uiBlockFinalDeps(&Driver{}, newUiBlockWireStore()))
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

	t.Run("closed hold announces nothing and is not ready", func(t *testing.T) {
		w := NewUiBlockFinalWiring(uiBlockFinalDeps(&Driver{}, newUiBlockWireStore()))
		t.Cleanup(w.Close)
		w.Hold.Close()
		if ready, missing := w.Ready(); ready || len(missing) == 0 {
			t.Fatalf("Ready=%v missing=%v want not-ready with reasons", ready, missing)
		}
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, uiBlockWireBridge()); got != nil {
			t.Fatalf("closed-hold Attach announced=%v", got)
		}
		if len(announcer.calls) != 0 {
			t.Fatalf("announcer called %d times with closed hold", len(announcer.calls))
		}
	})

	t.Run("listening bridge refuses registration and announces nothing", func(t *testing.T) {
		w := NewUiBlockFinalWiring(uiBlockFinalDeps(&Driver{}, newUiBlockWireStore()))
		t.Cleanup(w.Close)
		bridge := uiBlockWireBridge()
		if err := bridge.Listen(); err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = bridge.Close() })
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, bridge); got != nil {
			t.Fatalf("listening-bridge Attach announced=%v", got)
		}
		if len(announcer.calls) != 0 {
			t.Fatalf("announcer called %d times with refusing bridge", len(announcer.calls))
		}
	})

	t.Run("nil driver is inert", func(t *testing.T) {
		w := NewUiBlockFinalWiring(UiBlockFinalWiringDeps{})
		t.Cleanup(w.Close)
		if w.ConsumerA != nil || w.ConsumerB != nil || w.Producer != nil {
			t.Fatalf("inert wiring built consumers: %+v", w)
		}
		if ready, _ := w.Ready(); ready {
			t.Fatal("inert wiring must not be ready")
		}
		announcer := &uiBlockWireAnnouncer{}
		if got := w.Attach(announcer, uiBlockWireBridge()); got != nil {
			t.Fatalf("inert Attach announced=%v", got)
		}
		tool := w.MCPTools()[0]
		ctx := mcp.WithAgentIdentity(context.Background(), "agent1")
		if _, err := tool.Call(ctx, map[string]any{}); err == nil || !strings.Contains(err.Error(), "no producer") {
			t.Fatalf("inert tool err=%v", err)
		}
	})
}

func TestUiBlockFinalWiringBindTurnAndToken(t *testing.T) {
	driver := &Driver{}
	if revoke := driver.ApplyUiBlockFinalBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("wrapper without wiring must be nil")
	}

	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	// Invalid bindings bind nothing (title-ask shape).
	if revoke := w.BindTurn("agent1", "", ""); revoke != nil {
		t.Fatal("invalid BindTurn must be nil")
	}
	if revoke := driver.ApplyUiBlockFinalBinding("", "thread1", "turn1"); revoke != nil {
		t.Fatal("agentless binding must be nil")
	}

	revoke := driver.ApplyUiBlockFinalBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("final binding wrapper returned nil")
	}
	binding, err := w.Registry.ResolveForAgent("agent1")
	if err != nil || binding.ThreadID != "thread1" || binding.TurnID != "turn1" {
		t.Fatalf("bound=%+v err=%v", binding, err)
	}

	// A second live turn for the same agent makes the
	// agent-keyed resolution ambiguous (fail closed).
	revoke2 := w.BindTurn("agent1", "thread2", "turn2")
	if revoke2 == nil {
		t.Fatal("second BindTurn nil")
	}
	if _, err := w.Registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeAmbiguousBinding) {
		t.Fatalf("ambiguous err=%v", err)
	}
	revoke2()
	if _, err := w.Registry.ResolveForAgent("agent1"); err != nil {
		t.Fatalf("unique again err=%v", err)
	}
	revoke()
	if _, err := w.Registry.ResolveForAgent("agent1"); !errors.Is(err, ErrUiBlockBridgeNoBinding) {
		t.Fatalf("after revoke err=%v", err)
	}

	// Token seam.
	tokenBinding := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread9", TurnID: "turn9"}
	if err := w.BindToken("tok-final", tokenBinding); err != nil {
		t.Fatalf("BindToken: %v", err)
	}
	if got, ok := w.Registry.ResolveToken("tok-final"); !ok || got != tokenBinding {
		t.Fatalf("ResolveToken=%+v ok=%v", got, ok)
	}
	if err := w.BindToken("", tokenBinding); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("empty token err=%v", err)
	}
	if err := w.BindToken("tok-x", UiBlockTurnBinding{AgentID: "agent1"}); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("invalid binding err=%v", err)
	}
	w.RevokeToken("tok-final")
	if _, ok := w.Registry.ResolveToken("tok-final"); ok {
		t.Fatal("token still resolves after revoke")
	}
}

func TestUiBlockFinalWiringApplyIdentity(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	bridge := uiBlockWireBridge()
	if got := w.Attach(&uiBlockWireAnnouncer{}, bridge); len(got) != 5 {
		t.Fatalf("Attach announced=%v", got)
	}

	client := acp.NewFromEnv("test")
	revoke := driver.ApplyUiBlockFinalIdentity(client, "agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("final identity returned nil revoke")
	}
	// Token minted on the bridge (1) + ui registry holds the
	// token entry and the agent entry (2).
	if got := bridge.IdentityRegistry().Len(); got != 1 {
		t.Fatalf("bridge tokens=%d want 1", got)
	}
	if got := w.Registry.Len(); got != 2 {
		t.Fatalf("ui bindings=%d want 2 (token + agent)", got)
	}
	binding, err := w.Registry.ResolveForAgent("agent1")
	if err != nil || binding.ThreadID != "thread1" {
		t.Fatalf("agent binding=%+v err=%v", binding, err)
	}

	revoke()
	revoke() // idempotent
	if got := bridge.IdentityRegistry().Len(); got != 0 {
		t.Fatalf("bridge tokens after revoke=%d", got)
	}
	if got := w.Registry.Len(); got != 0 {
		t.Fatalf("ui bindings after revoke=%d", got)
	}

	// Title-ask shape (no thread/turn): identity only, no ui
	// binding. The plain hook is attached the way the daemon
	// attaches it (AttachMCPIdentityHook, kept for the title
	// ask at welcome_naming.go:665): it mints the token for
	// the plain tools and binds nothing ui-side.
	driver.AttachMCPIdentityHook(bridge.TurnMCPIdentityHook())
	revokeTitle := driver.ApplyUiBlockFinalIdentity(client, "agent1", "", "")
	if revokeTitle == nil {
		t.Fatal("title identity nil revoke")
	}
	if got := w.Registry.Len(); got != 0 {
		t.Fatalf("title ask bound ui entries=%d", got)
	}
	revokeTitle()
	if got := bridge.IdentityRegistry().Len(); got != 0 {
		t.Fatalf("bridge tokens after title revoke=%d", got)
	}
}

// Full B flow through the final tools with the token path:
// a second live turn makes agent-keyed resolution ambiguous
// (agent-only ctx refuses), the token ctx resolves turn1
// exactly, the legacy seam refuses a danger action 403
// (covered separately), the privileged route seam answers,
// and the tool returns the edited preview to the agent.
func TestUiBlockFinalFlowBTokenThroughTools(t *testing.T) {
	driver := &Driver{}
	store := newUiBlockWireStore()
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, store))
	t.Cleanup(w.Close)

	bridge := uiBlockWireBridge()
	if got := w.Attach(&uiBlockWireAnnouncer{}, bridge); len(got) != 5 {
		t.Fatalf("Attach announced=%v", got)
	}
	_, token, err := bridge.ServersForAgent("agent1")
	if err != nil {
		t.Fatalf("ServersForAgent: %v", err)
	}
	defer bridge.RevokeTurnToken(token)
	binding1 := UiBlockTurnBinding{AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1"}
	if err := w.BindToken(token, binding1); err != nil {
		t.Fatalf("BindToken: %v", err)
	}
	defer w.RevokeToken(token)
	// Agent-keyed entries for BOTH turns (ambiguity setup);
	// the token entry above is what disambiguates.
	revoke1 := w.BindTurn("agent1", "thread1", "turn1")
	if revoke1 == nil {
		t.Fatal("BindTurn turn1 nil")
	}
	defer revoke1()
	revoke2 := w.BindTurn("agent1", "thread2", "turn2")
	if revoke2 == nil {
		t.Fatal("BindTurn turn2 nil")
	}
	defer revoke2()

	tool := uiBlockFinalTool(t, w, "ask_ui")
	args := uiBlockDecode(t, uiblockBConfirmPreviewArgs).(map[string]any)

	// Agent-only context: ambiguous, refuses promptly.
	agentCtx := mcp.WithAgentIdentity(context.Background(), "agent1")
	if _, err := tool.Call(agentCtx, args); !errors.Is(err, ErrUiBlockBridgeAmbiguousBinding) {
		t.Fatalf("agent-only Call err=%v want ambiguous binding", err)
	}

	// Token context (what UiBlockFinalHandler injects):
	// resolves turn1 exactly.
	tokenCtx := mcp.WithUiBlockToken(agentCtx, token)
	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := tool.Call(tokenCtx, args)
		done <- outcome{value, err}
	}()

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
		t.Fatal("no card persisted (token Surface chain broken)")
	}
	if insert.threadID != "thread1" || insert.turnID != "turn1" {
		t.Fatalf("token binding must route to turn1, insert=%+v", insert)
	}
	uiblockBridgeWaitPending(t, func() bool {
		_, ok := w.ConsumerB.Pending(requestID)
		return ok
	}, "consumer B pending")

	handled, err := w.RespondWithInfo(context.Background(),
		json.RawMessage(strconv.Quote(requestID)),
		map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — edited via final"}},
		teamapi.UiBlockBridgeResponderInfo{PeerID: "phone-1", PeerName: "Deivi", Privileged: true, HasInfo: true})
	if !handled || err != nil {
		t.Fatalf("final answer handled=%v err=%v", handled, err)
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
		if value["preview"] != "Hi Ann — edited via final" {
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

// Full A flow through the final tools on the agent path,
// answered through the legacy seam (K4 shape).
func TestUiBlockFinalFlowAThroughTools(t *testing.T) {
	driver := &Driver{}
	store := newUiBlockWireStore()
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, store))
	t.Cleanup(w.Close)

	if got := w.Attach(&uiBlockWireAnnouncer{}, uiBlockWireBridge()); len(got) != 5 {
		t.Fatalf("Attach announced=%v", got)
	}
	revoke := driver.ApplyUiBlockFinalBinding("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("final binding nil")
	}
	defer revoke()

	tool := uiBlockFinalTool(t, w, "request_location")
	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	ctx := mcp.WithAgentIdentity(context.Background(), "agent1")
	go func() {
		value, err := tool.Call(ctx, map[string]any{"reason": "Weather near you?"})
		done <- outcome{value, err}
	}()

	requestID := ""
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if first, ok := store.firstInsert(); ok {
			if first.threadID != "thread1" {
				t.Fatalf("persist routing thread=%q", first.threadID)
			}
			requestID = first.requestID
			break
		}
		time.Sleep(time.Millisecond)
	}
	if requestID == "" {
		t.Fatal("no card persisted (A Surface chain broken)")
	}
	uiblockBridgeWaitPending(t, func() bool {
		_, ok := w.ConsumerA.Pending(requestID)
		return ok
	}, "consumer A pending")

	encoded := teamapi.EncodeSharedLocationAnswer(teamapi.SharedLocation{
		Latitude: -23.55, Longitude: -46.63, CapturedAt: "2026-01-01T09:59:00.000Z",
	})
	// K4 shape: the legacy wrapper the coordinator inserts at
	// the top of RespondToPrompt.
	handled, err := driver.RespondUiBlockFinalPrompt(
		json.RawMessage(strconv.Quote(requestID)),
		map[string][]string{"location": {encoded}})
	if !handled || err != nil {
		t.Fatalf("RespondUiBlockFinalPrompt handled=%v err=%v", handled, err)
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
}

func TestUiBlockFinalRespondLegacyUnknownAndDangerGate(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, newUiBlockWireStore()))
	t.Cleanup(w.Close)

	handled, err := w.RespondLegacy(json.RawMessage(`"nope"`), map[string][]string{"action": {"Send"}})
	if handled || err != nil {
		t.Fatalf("unknown handled=%v err=%v", handled, err)
	}

	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-final-danger", "ask_ui",
		`{"blockId":"danger-card","block":{"type":"confirm","title":"Delete it?","danger":true,"actions":[{"id":"delete","label":"Delete","style":"primary"},{"id":"cancel","label":"Cancel"}]}}`)
	w.ConsumerB.Observe(surfaced)

	// Legacy seam (no responder info): privileged danger
	// action refuses 403 fail-closed, card stays pending.
	handled, err = w.RespondLegacy(json.RawMessage(`"tc-final-danger"`), map[string][]string{"action": {"Delete"}})
	if !handled || !errors.Is(err, ErrUiBlockBForbidden) {
		t.Fatalf("legacy danger handled=%v err=%v", handled, err)
	}
	if got := UiBlockBridgeHTTPStatus(err); got != http.StatusForbidden {
		t.Fatalf("status=%d want 403", got)
	}
	if _, ok := w.ConsumerB.Pending("tc-final-danger"); !ok {
		t.Fatal("refused privileged answer consumed the card")
	}
}

func TestUiBlockFinalVaultProviderDynamic(t *testing.T) {
	v, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var current *vault.Vault
	deps := uiBlockFinalDeps(&Driver{}, newUiBlockWireStore())
	deps.VaultProvider = func() *vault.Vault { return current }
	// VaultReady derived from the provider.
	deps.VaultReady = nil
	w := NewUiBlockFinalWiring(deps)
	t.Cleanup(w.Close)

	saver := w.VaultSaver()
	if saver == nil {
		t.Fatal("provider-backed saver must exist")
	}
	item := UiBlockAVaultEntered{
		Kind: "card", Label: "Work card", NameOnCard: "Ann Example",
		Number: "4111 1111 1111 1111", ExpMonth: 3, ExpYear: 2031,
		ExpiryRaw: "03/31", SecurityCode: "123",
	}
	if _, err := saver.AddEntered(context.Background(), "agent1", item); err == nil || !strings.Contains(err.Error(), "no vault wired") {
		t.Fatalf("nil-vault save err=%v", err)
	}
	current = v
	saved, err := saver.AddEntered(context.Background(), "agent1", item)
	if err != nil {
		t.Fatalf("save with vault: %v", err)
	}
	if saved.ID == "" || saved.Name != "Work card" {
		t.Fatalf("saved=%+v", saved)
	}
	state := v.State()
	if len(state.Items) != 1 || state.Items[0].Kind != vault.KindCard || state.Items[0].ID != saved.ID {
		t.Fatalf("vault state=%+v saved=%+v", state.Items, saved)
	}

	// Explicit saver wins over the (absent) vault sources.
	calls := 0
	deps2 := uiBlockFinalDeps(&Driver{}, newUiBlockWireStore())
	deps2.VaultSaver = UiBlockAVaultSaverFunc(func(context.Context, string, UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
		calls++
		return teamapi.UiVaultSavedItem{ID: "fake-1", Name: "Fake"}, nil
	})
	w2 := NewUiBlockFinalWiring(deps2)
	t.Cleanup(w2.Close)
	got, err := w2.VaultSaver().AddEntered(context.Background(), "agent1", item)
	if err != nil || got.ID != "fake-1" || calls != 1 {
		t.Fatalf("explicit saver got=%+v err=%v calls=%d", got, err, calls)
	}
}

func TestUiBlockFinalWiringCloseIdempotent(t *testing.T) {
	driver := &Driver{}
	w := NewUiBlockFinalWiring(uiBlockFinalDeps(driver, newUiBlockWireStore()))
	if got := w.Attach(&uiBlockWireAnnouncer{}, uiBlockWireBridge()); len(got) != 5 {
		t.Fatalf("Attach announced=%v", got)
	}
	revoke := w.BindTurn("agent1", "thread1", "turn1")
	if revoke == nil {
		t.Fatal("BindTurn nil before close")
	}

	w.Close()
	w.Close()

	if !w.Hold.Closed() {
		t.Fatal("hold not closed")
	}
	if w.Registry.Len() != 0 {
		t.Fatalf("registry Len=%d after Close", w.Registry.Len())
	}
	if got := driver.uiBlockFinalWiringNow(); got != nil {
		t.Fatalf("final slot still installed: %v", got)
	}
	if got := driver.uiBlockAnswerConsumerNow(); got != nil {
		t.Fatalf("consumer B still attached: %v", got)
	}
	if revoke := driver.ApplyUiBlockFinalBinding("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("binding wrapper still resolves after Close")
	}
	if got := w.Attach(&uiBlockWireAnnouncer{}, uiBlockWireBridge()); got != nil {
		t.Fatalf("Attach after Close announced=%v", got)
	}
	if revoke := w.BindTurn("agent1", "thread1", "turn1"); revoke != nil {
		t.Fatal("BindTurn after Close must be nil")
	}
	if err := w.BindToken("tok", UiBlockTurnBinding{AgentID: "a", ThreadID: "t", TurnID: "u"}); !errors.Is(err, ErrUiBlockBridgeBindingInvalid) {
		t.Fatalf("BindToken after Close err=%v", err)
	}
	revoke() // pre-close revoke stays safe to call
}
