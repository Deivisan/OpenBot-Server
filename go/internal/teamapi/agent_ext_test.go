package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// --- helpers ---------------------------------------------------------------

func agentExtDef(t *testing.T, router *Router, name string) CapabilityDef {
	t.Helper()
	for _, def := range router.defs {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("capability def %q missing", name)
	return CapabilityDef{}
}

func agentExtBodyJSON(t *testing.T, res Result) string {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(raw)
}

func agentExtDecodeMap(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func agentExtDispatchPeer(t *testing.T, router *Router, peer PeerContext, path, body string) Result {
	t.Helper()
	return router.DispatchPeer(context.Background(), "POST", path, peer, json.RawMessage(body))
}

// --- announce matrix --------------------------------------------------------

func TestAgentExtAnnounceMatrixWithoutProducers(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	attached := router.WithAgentExt(newFakeStore(), AgentExtDeps{})
	if len(attached) != 0 {
		t.Fatalf("attached = %v, want none without producers", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range []string{
		AgentWaitsCapability, AgentVoicesCapability, HostVoiceModelCapability,
		TurnRetryCapability, SidebarFolderPinsCapability,
		AgentExtBackgroundWorkCapability, AgentExtPlanStepsCapability,
		AgentExtErrorLinkCapability, AgentExtCreateOperationCapability,
		AgentWelcomeExtCapability, VaultMemberSaveCapability,
		"agent-publish-v1", "agent-import-v1",
	} {
		def := agentExtDef(t, router, name)
		if def.Announced {
			t.Fatalf("%s announced without a producer", name)
		}
		if capabilityAnnounced(router, name) {
			t.Fatalf("capabilities lists %s without a producer", name)
		}
	}
}

func TestAgentExtVaultMemberSaveEnsuresDefUnannounced(t *testing.T) {
	v, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	router := NewRouter(newFakeStore(), "test")
	attached := router.WithAgentExt(newFakeStore(), AgentExtDeps{Vault: v})
	for _, name := range attached {
		if name == VaultMemberSaveCapability {
			t.Fatalf("vault-member-save-v1 announced before its wire consumer lands: %v", attached)
		}
	}
	if agentExtDef(t, router, VaultMemberSaveCapability).Announced {
		t.Fatal("vault-member-save-v1 def announced")
	}
}

// --- agent-waits-v1 ---------------------------------------------------------

func TestAgentExtWaitsRoundTrip(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	var changed []AgentExtWaitsSnapshot
	router := NewRouter(sqlStore, "test")
	attached := router.WithAgentExt(sqlStore, AgentExtDeps{
		OnWaitsChanged: func(snapshot AgentExtWaitsSnapshot) { changed = append(changed, snapshot) },
	})
	if !capabilityAnnounced(router, AgentWaitsCapability) {
		t.Fatalf("agent-waits-v1 not announced: attached=%v caps=%v", attached, router.Capabilities())
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Open two waits through the store producer (the Bun table is
	// created on first use; the fixture schema has no agent_waits).
	// The second requestText exceeds the wire slice bound.
	longText := strings.Repeat("x", 2100)
	w1, err := sqlStore.AgentExtOpenWait(ctx, AgentExtOpenWaitInput{
		AgentID: "a1", RequestMessageID: "m1", RequestText: "first", Note: "n1",
	})
	if err != nil {
		t.Fatalf("open w1: %v", err)
	}
	w2, err := sqlStore.AgentExtOpenWait(ctx, AgentExtOpenWaitInput{
		AgentID: "a1", RequestMessageID: "m2", RequestText: longText, Note: "n2",
	})
	if err != nil {
		t.Fatalf("open w2: %v", err)
	}
	if w1.ID == "" || w1.ID == w2.ID || w1.AgentID != "a1" || w1.WokenAt != nil {
		t.Fatalf("open waits = %+v / %+v", w1, w2)
	}

	// List: wire order + requestText sliced to 2000 UTF-16 units.
	res := dispatchJSON(t, router, "POST", AgentWaitsListRoute, `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	snapshot := decodeMemoryBody[AgentExtWaitsSnapshot](t, res)
	if snapshot.AgentID != "a1" || len(snapshot.Waits) != 2 {
		t.Fatalf("snapshot = %+v, want a1 with 2 waits", snapshot)
	}
	// List order for equal created_at is wait_id ASC, so locate the
	// long row instead of assuming it is second.
	long := ""
	for _, wait := range snapshot.Waits {
		if len([]rune(wait.RequestText)) > len([]rune(long)) {
			long = wait.RequestText
		}
	}
	if len([]rune(long)) != 2000 {
		t.Fatalf("requestText wire length = %d runes, want 2000", len([]rune(long)))
	}
	// The stored row keeps the full text (slicing is wire-only).
	stored, err := sqlStore.AgentExtListWaits(ctx, "a1")
	storedLong := 0
	for _, wait := range stored {
		if len(wait.RequestText) > storedLong {
			storedLong = len(wait.RequestText)
		}
	}
	if err != nil || len(stored) != 2 || storedLong != 2100 {
		t.Fatalf("stored waits = %d rows long=%d err=%v", len(stored), storedLong, err)
	}

	// Cancel: {} then the wait is gone; a second cancel is the Bun 409.
	res = dispatchJSON(t, router, "POST", AgentWaitsCancelRoute, `{"agentId":"a1","waitId":"`+w1.ID+`"}`)
	if res.Status != 200 {
		t.Fatalf("cancel status = %d (%v)", res.Status, res.Body)
	}
	if len(changed) != 1 || len(changed[0].Waits) != 1 {
		t.Fatalf("OnWaitsChanged = %+v, want one snapshot with 1 wait", changed)
	}
	res = dispatchJSON(t, router, "POST", AgentWaitsCancelRoute, `{"agentId":"a1","waitId":"`+w1.ID+`"}`)
	if res.Status != 409 || !strings.Contains(agentExtBodyJSON(t, res), "agent_wait_gone") {
		t.Fatalf("second cancel = %d %s, want 409 agent_wait_gone", res.Status, agentExtBodyJSON(t, res))
	}

	// Unknown agent 404s on both routes; malformed bodies 400.
	res = dispatchJSON(t, router, "POST", AgentWaitsListRoute, `{"agentId":"nope"}`)
	if res.Status != 404 {
		t.Fatalf("list unknown agent = %d, want 404", res.Status)
	}
	res = dispatchJSON(t, router, "POST", AgentWaitsCancelRoute, `{"agentId":"nope","waitId":"w1"}`)
	if res.Status != 404 {
		t.Fatalf("cancel unknown agent = %d, want 404", res.Status)
	}
	res = dispatchJSON(t, router, "POST", AgentWaitsListRoute, `{"agentId":"a1","extra":1}`)
	if res.Status != 400 {
		t.Fatalf("list extra key = %d, want 400", res.Status)
	}
	res = dispatchJSON(t, router, "POST", AgentWaitsCancelRoute, `{"agentId":"a1"}`)
	if res.Status != 400 {
		t.Fatalf("cancel missing waitId = %d, want 400", res.Status)
	}

	// Capability claim gate: a bridged peer that did not claim
	// agent-waits-v1 gets the honest unsupported 400; claiming works.
	res = agentExtDispatchPeer(t, router, PeerContext{MemberID: "m1", Capabilities: []string{}}, AgentWaitsListRoute, `{"agentId":"a1"}`)
	if res.Status != 400 || !strings.Contains(agentExtBodyJSON(t, res), "unsupported") {
		t.Fatalf("unclaimed list = %d %s, want 400 unsupported", res.Status, agentExtBodyJSON(t, res))
	}
	res = agentExtDispatchPeer(t, router, PeerContext{SessionID: "s1", MemberID: "m1", Capabilities: []string{AgentWaitsCapability}}, AgentWaitsListRoute, `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("claimed list = %d, want 200", res.Status)
	}
}

func TestAgentExtWaitsCap(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	for i := 0; i < AgentWaitsMaxOpen; i++ {
		if _, err := sqlStore.AgentExtOpenWait(ctx, AgentExtOpenWaitInput{
			AgentID: "a1", RequestMessageID: "m", RequestText: "t", Note: "n",
		}); err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
	}
	_, err := sqlStore.AgentExtOpenWait(ctx, AgentExtOpenWaitInput{
		AgentID: "a1", RequestMessageID: "m", RequestText: "t", Note: "n",
	})
	if !errors.Is(err, ErrAgentExtWaitLimit) {
		t.Fatalf("open past cap err = %v, want ErrAgentExtWaitLimit", err)
	}
}

// --- agent-voices-v1 --------------------------------------------------------

func TestAgentExtVoicesRoundTripAndGates(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	var changed []AgentExtVoicesSnapshot
	router := NewRouter(sqlStore, "test")
	attached := router.WithAgentExt(sqlStore, AgentExtDeps{
		OnAgentVoicesChanged: func(snapshot AgentExtVoicesSnapshot) { changed = append(changed, snapshot) },
	})
	if !capabilityAnnounced(router, AgentVoicesCapability) {
		t.Fatalf("agent-voices-v1 not announced: attached=%v", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Empty by default (rendered [], never null).
	res := dispatchJSON(t, router, "POST", AgentVoicesReadRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("read status = %d (%v)", res.Status, res.Body)
	}
	if !strings.Contains(agentExtBodyJSON(t, res), `"agents":[]`) {
		t.Fatalf("empty read = %s, want agents []", agentExtBodyJSON(t, res))
	}

	// Set both fields, then clear spoken with null (live kept).
	res = dispatchJSON(t, router, "POST", AgentVoicesSetRoute, `{"agents":[{"agentId":"a1","live":"sol","spoken":"F2"}]}`)
	if res.Status != 200 {
		t.Fatalf("set status = %d (%v)", res.Status, res.Body)
	}
	snapshot := decodeMemoryBody[AgentExtVoicesSnapshot](t, res)
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].Live == nil || *snapshot.Agents[0].Live != "sol" ||
		snapshot.Agents[0].Spoken == nil || *snapshot.Agents[0].Spoken != "F2" {
		t.Fatalf("after set = %+v", snapshot.Agents)
	}
	if len(changed) != 1 {
		t.Fatalf("OnAgentVoicesChanged fired %d times, want 1", len(changed))
	}
	res = dispatchJSON(t, router, "POST", AgentVoicesSetRoute, `{"agents":[{"agentId":"a1","spoken":null}]}`)
	if res.Status != 200 {
		t.Fatalf("clear status = %d (%v)", res.Status, res.Body)
	}
	snapshot = decodeMemoryBody[AgentExtVoicesSnapshot](t, res)
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].Spoken != nil ||
		snapshot.Agents[0].Live == nil || *snapshot.Agents[0].Live != "sol" {
		t.Fatalf("after clear = %+v, want live kept and spoken null", snapshot.Agents)
	}
	// The fields live in agent_json now.
	raw, found, err := sqlStore.Agent(context.Background(), "a1")
	if err != nil || !found || !strings.Contains(string(raw), `"liveVoice":"sol"`) || strings.Contains(string(raw), "spokenVoice") {
		t.Fatalf("agent_json = %s found=%v err=%v", raw, found, err)
	}

	// Validation: bad names, no-field change, duplicate agent,
	// unknown key — all 400 with the Bun texts, nothing written.
	for _, body := range []string{
		`{"agents":[{"agentId":"a1","live":"bogus"}]}`,
		`{"agents":[{"agentId":"a1","spoken":"X9"}]}`,
		`{"agents":[{"agentId":"a1"}]}`,
		`{"agents":[{"agentId":"a1","live":"sol"},{"agentId":"a1","spoken":"F1"}]}`,
		`{"agents":[{"agentId":"a1","live":"sol","extra":1}]}`,
		`{"agents":{},"other":1}`,
	} {
		res = dispatchJSON(t, router, "POST", AgentVoicesSetRoute, body)
		if res.Status != 400 {
			t.Fatalf("set %s = %d (%v), want 400", body, res.Status, res.Body)
		}
	}
	// Unknown agent 404s before any write.
	res = dispatchJSON(t, router, "POST", AgentVoicesSetRoute, `{"agents":[{"agentId":"nope","live":"sol"}]}`)
	if res.Status != 404 {
		t.Fatalf("set unknown agent = %d, want 404", res.Status)
	}

	// The set route is Admin: a remote plain member is refused by the
	// dispatcher; an owner passes.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{AgentVoicesCapability}}
	res = agentExtDispatchPeer(t, router, member, AgentVoicesSetRoute, `{"agents":[{"agentId":"a1","live":"vale"}]}`)
	if res.Status != 403 {
		t.Fatalf("member set = %d, want 403", res.Status)
	}
	owner := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleOwner, Capabilities: []string{AgentVoicesCapability}}
	res = agentExtDispatchPeer(t, router, owner, AgentVoicesSetRoute, `{"agents":[{"agentId":"a1","live":"vale"}]}`)
	if res.Status != 200 {
		t.Fatalf("owner set = %d (%v), want 200", res.Status, res.Body)
	}
}

func TestAgentExtVoicesHiddenFilter(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithAgentExt(sqlStore, AgentExtDeps{})
	hiddenStore := hidden.Load(t.TempDir())
	router.WithHiddenAgents(hiddenStore)
	ctx := context.Background()
	if _, err := hiddenStore.Set("a1", true); err != nil {
		t.Fatalf("hide a1: %v", err)
	}
	// A stored voice on a hidden agent is dropped from the snapshot,
	// and a set naming it 404s.
	if err := sqlStore.AgentExtSetAgentVoice(ctx, "a1", strPtr("sol"), true, nil, false); err != nil {
		t.Fatalf("seed voice: %v", err)
	}
	res := dispatchJSON(t, router, "POST", AgentVoicesReadRoute, `{}`)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), `"agents":[]`) {
		t.Fatalf("hidden read = %d %s, want empty agents", res.Status, agentExtBodyJSON(t, res))
	}
	res = dispatchJSON(t, router, "POST", AgentVoicesSetRoute, `{"agents":[{"agentId":"a1","live":"vale"}]}`)
	if res.Status != 404 {
		t.Fatalf("hidden set = %d, want 404", res.Status)
	}
}

// --- host-voice-model-v1 ----------------------------------------------------

func TestAgentExtHostVoiceModel(t *testing.T) {
	dir := t.TempDir()
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	attached := router.WithAgentExt(sqlStore, AgentExtDeps{Dir: dir})
	if !capabilityAnnounced(router, HostVoiceModelCapability) {
		t.Fatalf("host-voice-model-v1 not announced: attached=%v", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	readSettings := func() AgentExtVoiceModelSnapshot {
		t.Helper()
		res := dispatchJSON(t, router, "POST", HostVoiceModelSettingsRoute, `{}`)
		if res.Status != 200 {
			t.Fatalf("settings status = %d (%v)", res.Status, res.Body)
		}
		return decodeMemoryBody[AgentExtVoiceModelSnapshot](t, res)
	}

	snapshot := readSettings()
	if snapshot.ModelID != AgentExtVoiceModelDefault {
		t.Fatalf("default modelId = %q, want %q", snapshot.ModelID, AgentExtVoiceModelDefault)
	}
	if len(snapshot.Models) != 9 {
		t.Fatalf("models = %d, want the 9 local models", len(snapshot.Models))
	}
	for _, status := range snapshot.Models {
		if !IsAgentExtLocalVoiceModelID(status.ModelID) || status.Phase != "error" || status.Progress != nil ||
			status.Message == nil || *status.Message != agentExtRuntimeUnavailableText {
			t.Fatalf("status = %+v, want honest runtime-unavailable error", status)
		}
	}

	// Select persists to voice-preference.json (Bun file shape).
	res := dispatchJSON(t, router, "POST", HostVoiceModelChangeRoute, `{"action":"select","modelId":"whisper-turbo"}`)
	if res.Status != 200 {
		t.Fatalf("select status = %d (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[AgentExtVoiceModelSnapshot](t, res); got.ModelID != "whisper-turbo" {
		t.Fatalf("select modelId = %q, want whisper-turbo", got.ModelID)
	}
	raw, err := os.ReadFile(filepath.Join(dir, AgentExtVoicePreferenceFile))
	if err != nil {
		t.Fatalf("preference file: %v", err)
	}
	if !strings.Contains(string(raw), `"version": 1`) || !strings.Contains(string(raw), `"modelId": "whisper-turbo"`) {
		t.Fatalf("preference file = %s", raw)
	}
	if got := readSettings(); got.ModelID != "whisper-turbo" {
		t.Fatalf("persisted modelId = %q, want whisper-turbo", got.ModelID)
	}

	// Download and cancel are honest snapshots (no downloader here):
	// the model stays in the error phase and nothing is fabricated.
	for _, action := range []string{"download", "cancel"} {
		res = dispatchJSON(t, router, "POST", HostVoiceModelChangeRoute, `{"action":"`+action+`","modelId":"parakeet-ultra"}`)
		if res.Status != 200 {
			t.Fatalf("%s status = %d (%v)", action, res.Status, res.Body)
		}
		got := decodeMemoryBody[AgentExtVoiceModelSnapshot](t, res)
		found := false
		for _, status := range got.Models {
			if status.ModelID == "parakeet-ultra" {
				found = true
				if status.Phase != "error" {
					t.Fatalf("%s phase = %q, want honest error", action, status.Phase)
				}
			}
		}
		if !found {
			t.Fatalf("%s snapshot missing parakeet-ultra", action)
		}
	}

	// Remove deletes the model directory under runtimes/.
	modelDir := filepath.Join(dir, "runtimes", "parakeet-ultra-int8")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir model dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "encoder.onnx"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed model file: %v", err)
	}
	res = dispatchJSON(t, router, "POST", HostVoiceModelChangeRoute, `{"action":"remove","modelId":"parakeet-ultra"}`)
	if res.Status != 200 {
		t.Fatalf("remove status = %d (%v)", res.Status, res.Body)
	}
	if _, err := os.Stat(modelDir); !os.IsNotExist(err) {
		t.Fatalf("model dir after remove: err=%v, want gone", err)
	}

	// Invalid changes 400; a cloud model id is outside the codec set.
	for _, body := range []string{
		`{"action":"explode","modelId":"whisper-turbo"}`,
		`{"action":"select","modelId":"groq-whisper-large-v3"}`,
		`{"action":"select"}`,
	} {
		res = dispatchJSON(t, router, "POST", HostVoiceModelChangeRoute, body)
		if res.Status != 400 {
			t.Fatalf("change %s = %d, want 400", body, res.Status)
		}
	}

	// Admin gate (dispatcher): remote plain member refused.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{HostVoiceModelCapability}}
	res = agentExtDispatchPeer(t, router, member, HostVoiceModelChangeRoute, `{"action":"select","modelId":"whisper-turbo"}`)
	if res.Status != 403 {
		t.Fatalf("member change = %d, want 403", res.Status)
	}

	// A corrupt preference file reads as the defaults.
	if err := os.WriteFile(filepath.Join(dir, AgentExtVoicePreferenceFile), []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readSettings(); got.ModelID != AgentExtVoiceModelDefault {
		t.Fatalf("corrupt preference modelId = %q, want default", got.ModelID)
	}
}

// --- sidebar-folder-pins-v1 -------------------------------------------------

func TestAgentExtSidebarFolderPinsGate(t *testing.T) {
	dir := t.TempDir()
	svc, _ := extras.LoadService(dir)
	router := NewRouter(newFakeStore(), "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	attached := router.WithAgentExt(newFakeStore(), AgentExtDeps{})
	if !capabilityAnnounced(router, SidebarFolderPinsCapability) {
		t.Fatalf("sidebar-folder-pins-v1 not announced: attached=%v", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	claiming := PeerContext{SessionID: "s1", MemberID: "m1", Capabilities: []string{"sidebar-pins-v1", SidebarFolderPinsCapability}}
	plain := PeerContext{SessionID: "s1", MemberID: "m1", Capabilities: []string{"sidebar-pins-v1"}}
	body := `{"items":[{"kind":"agent","id":"a1"}],"folderItems":[{"kind":"channel","id":"c1"}]}`

	res := agentExtDispatchPeer(t, router, claiming, "/v1/sidebar-pins/set", body)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), `"folderItems"`) {
		t.Fatalf("claiming set = %d %s, want folderItems echoed", res.Status, agentExtBodyJSON(t, res))
	}
	readPins := func(peer PeerContext) Result {
		t.Helper()
		return router.DispatchPeer(context.Background(), "POST", "/v1/sidebar-pins", peer, nil)
	}
	res = readPins(claiming)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), `"folderItems"`) {
		t.Fatalf("claiming read = %d %s, want folderItems present", res.Status, agentExtBodyJSON(t, res))
	}
	// A peer without the capability neither reads nor overwrites
	// folderItems (peerSidebarPins strip + write strip).
	res = readPins(plain)
	if res.Status != 200 || strings.Contains(agentExtBodyJSON(t, res), "folderItems") {
		t.Fatalf("plain read = %d %s, want folderItems stripped", res.Status, agentExtBodyJSON(t, res))
	}
	res = agentExtDispatchPeer(t, router, plain, "/v1/sidebar-pins/set", `{"items":[{"kind":"agent","id":"a2"}],"folderItems":[{"kind":"channel","id":"c9"}]}`)
	if res.Status != 200 {
		t.Fatalf("plain set = %d (%v)", res.Status, res.Body)
	}
	res = readPins(claiming)
	if !strings.Contains(agentExtBodyJSON(t, res), `"c1"`) || strings.Contains(agentExtBodyJSON(t, res), "c9") {
		t.Fatalf("after plain set, claiming read = %s, want c1 kept and c9 dropped", agentExtBodyJSON(t, res))
	}
}

// --- agent-turn-retry-v1 upgrade -------------------------------------------

type agentExtFakeRetryDriver struct {
	calls []agentExtRetryCall
	err   error
}

type agentExtRetryCall struct {
	agentID string
	turnID  string
	model   *RetryModelChoice
}

func (f *agentExtFakeRetryDriver) RetryTurn(_ context.Context, agentID, turnID string, model *RetryModelChoice) error {
	f.calls = append(f.calls, agentExtRetryCall{agentID: agentID, turnID: turnID, model: model})
	return f.err
}

func TestAgentExtTurnRetryUpgrade(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(fake, "test")
	// Production order: turn_retry routes on a nil driver first
	// (honest 400), then WithAgentExt upgrades them.
	router.WithTurnRetry(fake, nil)
	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn", `{"turnId":"t1"}`)
	if res.Status != 400 {
		t.Fatalf("pre-upgrade retry = %d, want honest 400", res.Status)
	}
	driver := &agentExtFakeRetryDriver{}
	attached := router.WithAgentExt(fake, AgentExtDeps{Retry: driver})
	if !capabilityAnnounced(router, TurnRetryCapability) {
		t.Fatalf("agent-turn-retry-v1 not announced after upgrade: %v", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn", `{"turnId":"t1"}`)
	if res.Status != 204 {
		t.Fatalf("retry = %d (%v), want 204", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn/model", `{"turnId":"t1","model":{"provider":"opencode","model":"m1"}}`)
	if res.Status != 204 {
		t.Fatalf("retry/model = %d (%v), want 204", res.Status, res.Body)
	}
	if len(driver.calls) != 2 || driver.calls[1].model == nil || driver.calls[1].model.Provider != "opencode" {
		t.Fatalf("driver calls = %+v", driver.calls)
	}
	// Driver refusals map through; invalid model and unknown agent
	// keep the turn_retry.go answers.
	driver.err = ErrRetryUnavailable
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn", `{"turnId":"t1"}`)
	if res.Status != 409 {
		t.Fatalf("retry unavailable = %d, want 409", res.Status)
	}
	driver.err = nil
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn/model", `{"turnId":"t1","model":{"provider":"bogus","model":"m1"}}`)
	if res.Status != 400 {
		t.Fatalf("retry bad model = %d, want 400", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agents/nope/retry-turn", `{"turnId":"t1"}`)
	if res.Status != 404 {
		t.Fatalf("retry unknown agent = %d, want 404", res.Status)
	}
}

// --- agent-publish-v1 / agent-import-v1 gating ------------------------------

type agentExtFakePublisher struct{}

func (agentExtFakePublisher) Publish(agentID, _ string) (extras.TemplatePublication, error) {
	return extras.TemplatePublication{TemplateID: "tpl-1", ShareURL: "https://example.invalid/tpl-1", PublishedAt: "2026-12-09T00:00:00Z"}, nil
}

func (agentExtFakePublisher) Unpublish(string) error { return nil }

type agentExtFakeCreator struct{}

func (agentExtFakeCreator) CreateAgent(agent extras.AgentImportPreviewAgent) (extras.InstalledAgent, error) {
	return extras.InstalledAgent{AgentID: "new-" + agent.Key, Name: agent.Name}, nil
}

func (agentExtFakeCreator) CreateChannel(channel extras.AgentImportPreviewChannel) (extras.InstalledAgent, error) {
	return extras.InstalledAgent{AgentID: "new-" + channel.Key, Name: channel.Name}, nil
}

func TestAgentExtPublishImportAnnounceGating(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	router := NewRouter(newFakeStore(), "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	// No producers: both stay unannounced (the served-but-unannounced
	// state this lane was asked to verify — routes exist in extras,
	// Publisher/Creator do not).
	router.WithAgentExt(newFakeStore(), AgentExtDeps{Extras: svc})
	if capabilityAnnounced(router, "agent-publish-v1") || capabilityAnnounced(router, "agent-import-v1") {
		t.Fatal("publish/import announced without producers")
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", `{"agentId":"a1"}`)
	if res.Status != 400 {
		t.Fatalf("publish without producer = %d, want honest 400", res.Status)
	}

	// Injecting the producers (coordinator wiring) announces both and
	// the publish route goes live through the extras handler.
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	attached := router.WithAgentExt(newFakeStore(), AgentExtDeps{
		Extras:    svc,
		Publisher: agentExtFakePublisher{},
		Creator:   agentExtFakeCreator{},
	})
	if !capabilityAnnounced(router, "agent-publish-v1") || !capabilityAnnounced(router, "agent-import-v1") {
		t.Fatalf("publish/import not announced with producers: %v", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", `{"agentId":"a1"}`)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "tpl-1") {
		t.Fatalf("publish = %d %s, want 200 tpl-1", res.Status, agentExtBodyJSON(t, res))
	}
}

// --- route-less transformers ------------------------------------------------

func TestAgentExtBackgroundWorkProjection(t *testing.T) {
	projected := map[string]any{"type": "runtime-snapshot", "snapshot": map[string]any{}}
	source := map[string]any{"snapshot": map[string]any{"backgroundWork": []any{
		map[string]any{"botId": "a1", "taskId": "t1", "since": float64(42), "extra": "drop"},
		map[string]any{"botId": "", "taskId": nil, "since": float64(1)},
		"junk",
	}}}
	got, err := AgentExtWithRuntimeSnapshotBackgroundWork(projected, source, true)
	if err != nil {
		t.Fatalf("sending projection: %v", err)
	}
	entries := agentExtDecodeMap(t, got)["snapshot"].(map[string]any)["backgroundWork"].([]any)
	if len(entries) != 1 {
		t.Fatalf("sending entries = %v, want only the valid picked entry", entries)
	}
	entry := entries[0].(map[string]any)
	if entry["botId"] != "a1" || entry["taskId"] != "t1" || entry["since"] != float64(42) {
		t.Fatalf("entry = %v", entry)
	}
	if _, present := entry["extra"]; present {
		t.Fatalf("extra key survived picking: %v", entry)
	}
	// Inputs untouched.
	if _, present := projected["snapshot"].(map[string]any)["backgroundWork"]; present {
		t.Fatal("projected input mutated")
	}

	// Non-sending keeps picked shape of every record entry.
	got, err = AgentExtWithRuntimeSnapshotBackgroundWork(projected, source, false)
	if err != nil {
		t.Fatalf("non-sending projection: %v", err)
	}
	entries = agentExtDecodeMap(t, got)["snapshot"].(map[string]any)["backgroundWork"].([]any)
	if len(entries) != 3 {
		t.Fatalf("non-sending entries = %d, want 3", len(entries))
	}

	// Non-array backgroundWork is the codec throw; wrong event type
	// and non-claiming peers pass through untouched.
	bad := map[string]any{"snapshot": map[string]any{"backgroundWork": "nope"}}
	if _, err := AgentExtWithRuntimeSnapshotBackgroundWork(projected, bad, true); err == nil {
		t.Fatal("non-array backgroundWork: want error")
	}
	other := map[string]any{"type": "turn-started", "snapshot": map[string]any{}}
	got, err = AgentExtWithRuntimeSnapshotBackgroundWork(other, source, true)
	if err != nil || got == nil {
		t.Fatalf("other event: %v %v", got, err)
	}
	got, err = AgentExtWithRuntimeSnapshotBackgroundWorkForPeer(projected, source, []string{"sidebar-pins-v1"})
	if err != nil {
		t.Fatalf("for-peer non-claiming: %v", err)
	}
	if _, present := got.(map[string]any)["snapshot"].(map[string]any)["backgroundWork"]; present {
		t.Fatal("non-claiming peer received backgroundWork")
	}
}

func TestAgentExtPlanStepsProjection(t *testing.T) {
	projected := map[string]any{"type": "runtime-snapshot", "snapshot": map[string]any{}}
	source := map[string]any{"snapshot": map[string]any{"planSteps": []any{
		map[string]any{"botId": "a1", "turnId": "t1", "current": float64(2), "total": float64(5), "agentId": "drop"},
		map[string]any{"botId": "a1", "turnId": "t1", "current": float64(6), "total": float64(5)},
		map[string]any{"botId": "a2", "turnId": "t2", "current": float64(1), "total": float64(101)},
	}}}
	got, err := AgentExtWithRuntimeSnapshotPlanSteps(projected, source, true)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	entries := agentExtDecodeMap(t, got)["snapshot"].(map[string]any)["planSteps"].([]any)
	if len(entries) != 1 {
		t.Fatalf("sending entries = %v, want only current<=total<=100", entries)
	}
	entry := entries[0].(map[string]any)
	if entry["botId"] != "a1" || entry["turnId"] != "t1" || entry["current"] != float64(2) || entry["total"] != float64(5) {
		t.Fatalf("entry = %v", entry)
	}
	if _, present := entry["agentId"]; present {
		t.Fatalf("agentId key survived picking (codec keys are botId): %v", entry)
	}
	got, err = AgentExtWithRuntimeSnapshotPlanStepsForPeer(projected, source, []string{AgentExtPlanStepsCapability})
	if err != nil {
		t.Fatalf("for-peer claiming: %v", err)
	}
	if _, present := agentExtDecodeMap(t, got)["snapshot"].(map[string]any)["planSteps"]; !present {
		t.Fatal("claiming peer did not receive planSteps")
	}
}

func TestAgentExtErrorLinkProjection(t *testing.T) {
	projected := map[string]any{"type": "error", "message": "boom"}
	link := "https://accounts.google.com/signin"
	source := map[string]any{"link": link}
	got, err := AgentExtWithErrorLink(projected, source, true)
	if err != nil {
		t.Fatalf("valid link: %v", err)
	}
	if agentExtDecodeMap(t, got)["link"] != link {
		t.Fatalf("link = %v, want copied", agentExtDecodeMap(t, got)["link"])
	}
	if _, present := projected["link"]; present {
		t.Fatal("projected input mutated")
	}
	// Invalid link: sending drops silently, non-sending throws.
	bad := map[string]any{"link": "http://accounts.google.com/signin"}
	got, err = AgentExtWithErrorLink(projected, bad, true)
	if err != nil {
		t.Fatalf("sending invalid link: %v", err)
	}
	if _, present := got.(map[string]any)["link"]; present {
		t.Fatal("invalid link leaked in sending mode")
	}
	if _, err := AgentExtWithErrorLink(projected, bad, false); err == nil {
		t.Fatal("non-sending invalid link: want error")
	}
	// Validators and peer gate.
	if !IsValidAgentExtErrorLink("https://example.com/x") || IsValidAgentExtErrorLink("https://") ||
		IsValidAgentExtErrorLink("notaurl") {
		t.Fatal("link validator mismatch")
	}
	got, err = AgentExtWithErrorLinkForPeer(projected, source, []string{})
	if err != nil {
		t.Fatalf("for-peer non-claiming: %v", err)
	}
	if _, present := got.(map[string]any)["link"]; present {
		t.Fatal("non-claiming peer received link")
	}
	// Non-error events pass through even with a link source.
	got, err = AgentExtWithErrorLink(map[string]any{"type": "turn-started"}, source, false)
	if err != nil {
		t.Fatalf("non-error event: %v", err)
	}
	if _, present := got.(map[string]any)["link"]; present {
		t.Fatal("link attached to non-error event")
	}
}

// --- agent-create-operation-v1 ---------------------------------------------

func TestAgentExtCreateOperationDecode(t *testing.T) {
	id, present, err := DecodeAgentExtCreateOperation(json.RawMessage(`{"operationId":"3f8a1b2c-1234-4abc-8def-0123456789ab"}`))
	if err != nil || !present || id != "3f8a1b2c-1234-4abc-8def-0123456789ab" {
		t.Fatalf("decode = %q present=%v err=%v", id, present, err)
	}
	id, present, err = DecodeAgentExtCreateOperation(json.RawMessage(`{"name":"x"}`))
	if err != nil || present || id != "" {
		t.Fatalf("absent decode = %q present=%v err=%v", id, present, err)
	}
	for _, body := range []string{
		`{"operationId":"not-a-uuid"}`,
		`{"operationId":42}`,
		`{"operationId":"3f8a1b2c-1234-14abc-8def-0123456789ab"}`, // version nibble != 4
	} {
		if _, _, err := DecodeAgentExtCreateOperation(json.RawMessage(body)); err == nil {
			t.Fatalf("decode %s: want error", body)
		}
	}
}

func TestAgentExtCreateOperationRegistry(t *testing.T) {
	ctx := context.Background()
	reg := NewAgentExtCreateOperationRegistry()
	const op = "3f8a1b2c-1234-4abc-8def-0123456789ab"

	owner, committed, dup := reg.Begin("member-1", op)
	if owner == nil || committed != "" || dup {
		t.Fatalf("owner begin = %v %q dup=%v", owner, committed, dup)
	}
	waiter, committed, dup := reg.Begin("member-1", op)
	if waiter == nil || committed != "" || !dup {
		t.Fatalf("waiter begin = %v %q dup=%v", waiter, committed, dup)
	}
	// A different sender owns a different operation.
	other, _, dup := reg.Begin("member-2", op)
	if other == nil || dup {
		t.Fatalf("other sender begin: dup=%v, want fresh owner", dup)
	}
	other.Fail()

	owner.Complete("agent-9")
	agentID, err := waiter.Wait(ctx)
	if err != nil || agentID != "agent-9" {
		t.Fatalf("waiter wait = %q err=%v", agentID, err)
	}
	// Repeat Complete is a no-op (no double close, no overwrite).
	owner.Complete("agent-other")
	// Committed replay.
	handle, committed, dup := reg.Begin("member-1", op)
	if handle != nil || committed != "agent-9" || !dup {
		t.Fatalf("replay begin = %v %q dup=%v", handle, committed, dup)
	}

	// Fail path: waiters get the sentinel, a retry may own afresh.
	const op2 = "3f8a1b2c-1234-4abc-8def-0123456789ac"
	owner2, _, _ := reg.Begin("member-1", op2)
	waiter2, _, _ := reg.Begin("member-1", op2)
	owner2.Fail()
	owner2.Fail() // repeat is a no-op
	if _, err := waiter2.Wait(ctx); !errors.Is(err, ErrAgentExtCreateOperationFailed) {
		t.Fatalf("failed waiter err = %v, want ErrAgentExtCreateOperationFailed", err)
	}
	owner3, _, dup := reg.Begin("member-1", op2)
	if owner3 == nil || dup {
		t.Fatalf("retry after fail: dup=%v, want fresh owner", dup)
	}
	owner3.Complete("agent-10")

	// Cancelled context while waiting.
	const op3 = "3f8a1b2c-1234-4abc-8def-0123456789ad"
	owner4, _, _ := reg.Begin("member-1", op3)
	waiter4, _, _ := reg.Begin("member-1", op3)
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := waiter4.Wait(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait err = %v, want context.Canceled", err)
	}
	owner4.Fail()

	// Empty operation id is an unguarded no-op claim.
	handle, committed, dup = reg.Begin("member-1", "")
	if handle != nil || committed != "" || dup {
		t.Fatalf("empty op begin = %v %q dup=%v", handle, committed, dup)
	}
}
