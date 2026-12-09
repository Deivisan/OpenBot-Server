package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// --- fakes ------------------------------------------------------------------

type wfWireFakeAgents struct {
	rows []json.RawMessage
	err  error
}

func (f wfWireFakeAgents) ListAgents(context.Context) ([]json.RawMessage, error) {
	return f.rows, f.err
}

type wfWireFakeChannels struct {
	names map[string]string
	err   error
}

func (f wfWireFakeChannels) Get(_ context.Context, id string) (*Channel, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	name, ok := f.names[id]
	if !ok {
		return nil, false, nil
	}
	return &Channel{ID: id, Name: name}, true, nil
}

// wfWireFakeFiles is an AttachmentSource over ready staged values.
type wfWireFakeFiles struct {
	staged map[string]files.Staged
}

func (f wfWireFakeFiles) Attachment(id string) (files.Staged, bool) {
	staged, ok := f.staged[id]
	return staged, ok
}

func (f wfWireFakeFiles) Summary(string) (map[string]any, bool) { return nil, false }

type wfWireFakeToken struct{ token string }

func (f wfWireFakeToken) AccessToken() string { return f.token }

type wfWireFakeRoutineSource struct {
	rows []RoutineResultConnection
	err  error
}

func (f wfWireFakeRoutineSource) RoutineResultOptions(context.Context) ([]RoutineResultConnection, error) {
	return f.rows, f.err
}

// --- portable source adapters -------------------------------------------------

func TestWorkflowWirePortableSourceAdapters(t *testing.T) {
	ctx := context.Background()

	// Agents: valid rows decode, invalid/empty-id rows skip, order kept.
	agents := NewWorkflowWireAgentsFunc(wfWireFakeAgents{rows: []json.RawMessage{
		json.RawMessage(`{"id":"a1","name":"Ada","title":"Coder"}`),
		json.RawMessage(`not json`),
		json.RawMessage(`{"name":"NoID"}`),
		json.RawMessage(`{"id":"a2","name":"Bo"}`),
	}})
	rows, err := agents(ctx)
	if err != nil {
		t.Fatalf("agents: %v", err)
	}
	if len(rows) != 2 || rows[0] != (WorkflowPortableAgentRef{ID: "a1", Name: "Ada", Title: "Coder"}) ||
		rows[1] != (WorkflowPortableAgentRef{ID: "a2", Name: "Bo"}) {
		t.Fatalf("agents: %v", rows)
	}
	// Nil lister answers an empty (non-nil) table; lister errors propagate.
	if rows, err = NewWorkflowWireAgentsFunc(nil)(ctx); err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("nil agents: rows=%v err=%v", rows, err)
	}
	if _, err = NewWorkflowWireAgentsFunc(wfWireFakeAgents{err: errors.New("db down")})(ctx); err == nil {
		t.Fatalf("agents error should propagate")
	}

	// Channels: found name, unknown id, nil getter, getter error.
	channels := NewWorkflowWireChannelNameFunc(wfWireFakeChannels{names: map[string]string{"c1": "general"}})
	if name, found, err := channels(ctx, "c1"); err != nil || !found || name != "general" {
		t.Fatalf("channel c1: %q found=%v err=%v", name, found, err)
	}
	if name, found, err := channels(ctx, "nope"); err != nil || found || name != "" {
		t.Fatalf("channel nope: %q found=%v err=%v", name, found, err)
	}
	if _, found, err := NewWorkflowWireChannelNameFunc(nil)(ctx, "c1"); err != nil || found {
		t.Fatalf("nil channels: found=%v err=%v", found, err)
	}
	if _, _, err := NewWorkflowWireChannelNameFunc(wfWireFakeChannels{err: errors.New("db down")})(ctx, "c1"); err == nil {
		t.Fatalf("channel error should propagate")
	}

	// Attachments: metadata size without a path; a real file re-stats
	// (its on-disk size wins over the metadata value); gone = not found.
	realPath := filepath.Join(t.TempDir(), "brief.txt")
	if err := os.WriteFile(realPath, []byte("12345"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	attach := NewWorkflowWireAttachmentFunc(wfWireFakeFiles{staged: map[string]files.Staged{
		"meta": {Name: "meta.txt", Mime: "text/plain", Size: 12},
		"real": {Name: "brief.txt", Mime: "text/plain", Size: 999, Path: realPath},
		"gone": {Name: "gone.txt", Mime: "text/plain", Size: 3, Path: filepath.Join(t.TempDir(), "missing")},
	}})
	if got, found, err := attach(ctx, "meta"); err != nil || !found || got.Size != 12 || got.Name != "meta.txt" || got.Type != "text/plain" {
		t.Fatalf("attach meta: %+v found=%v err=%v", got, found, err)
	}
	if got, found, err := attach(ctx, "real"); err != nil || !found || got.Size != 5 {
		t.Fatalf("attach real (stat wins): %+v found=%v err=%v", got, found, err)
	}
	if _, found, err := attach(ctx, "gone"); err != nil || found {
		t.Fatalf("attach gone: found=%v err=%v", found, err)
	}
	if _, found, err := attach(ctx, "unknown"); err != nil || found {
		t.Fatalf("attach unknown: found=%v err=%v", found, err)
	}
	if _, found, err := NewWorkflowWireAttachmentFunc(nil)(ctx, "meta"); err != nil || found {
		t.Fatalf("nil attach: found=%v err=%v", found, err)
	}

	// Timezone: TZ env wins; empty TZ falls back to a ±HH:MM offset.
	t.Setenv("TZ", "America/Sao_Paulo")
	if got := WorkflowWireHostTimezone(); got != "America/Sao_Paulo" {
		t.Fatalf("host tz with TZ: %q", got)
	}
	if got := NewWorkflowWireTimezoneFunc(nil)(); got != "America/Sao_Paulo" {
		t.Fatalf("timezone func nil: %q", got)
	}
	if got := NewWorkflowWireTimezoneFunc(func() string { return "UTC" })(); got != "UTC" {
		t.Fatalf("timezone custom: %q", got)
	}
	t.Setenv("TZ", "")
	if got := WorkflowWireHostTimezone(); len(got) != 6 || (got[0] != '+' && got[0] != '-') {
		t.Fatalf("host tz offset fallback: %q", got)
	}

	// Secret detector: default format rules + explicit override.
	if !WorkflowWireDefaultHasSecret("Authorization: Bearer abcdefgh12345678") {
		t.Fatalf("default detector should flag a bearer token")
	}
	if WorkflowWireDefaultHasSecret("just a friendly step name") {
		t.Fatalf("default detector should pass plain text")
	}
	if NewWorkflowWireHasSecretFunc(nil)("api_key=supersecretvalue") != true {
		t.Fatalf("nil has-secret should fall back to the default detector")
	}
	if NewWorkflowWireHasSecretFunc(func(string) bool { return false })("Bearer abcdefgh12345678") {
		t.Fatalf("custom has-secret should override the default")
	}

	// Cancelled contexts fail every ctx-taking adapter.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := agents(cancelled); err == nil {
		t.Fatalf("agents cancelled ctx should error")
	}
	if _, _, err := channels(cancelled, "c1"); err == nil {
		t.Fatalf("channels cancelled ctx should error")
	}
	if _, _, err := attach(cancelled, "meta"); err == nil {
		t.Fatalf("attach cancelled ctx should error")
	}
}

// --- token + routine provider adapters -----------------------------------------

func TestWorkflowWireTokenAndRoutineProviderAdapters(t *testing.T) {
	ctx := context.Background()

	tokenFn := NewWorkflowWireGitHubTokenFunc(wfWireFakeToken{token: "tok-1"})
	if tok, err := tokenFn(ctx, "owner/repo"); err != nil || tok != "tok-1" {
		t.Fatalf("token: %q err=%v", tok, err)
	}
	if tok, err := NewWorkflowWireGitHubTokenFunc(nil)(ctx, "owner/repo"); err != nil || tok != "" {
		t.Fatalf("nil token source: %q err=%v (want disconnected shape)", tok, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tokenFn(cancelled, "owner/repo"); err == nil {
		t.Fatalf("token cancelled ctx should error")
	}

	if got := NewWorkflowWireRoutineResultProvider(nil); got != nil {
		t.Fatalf("nil routine source: %v, want a nil provider", got)
	}
	provider := NewWorkflowWireRoutineResultProvider(wfWireFakeRoutineSource{rows: []RoutineResultConnection{
		{ConnectionID: "c1", Platform: "slack", ConnectionName: "Acme"},
	}})
	rows, err := provider.Options(ctx)
	if err != nil || len(rows) != 1 || rows[0].ConnectionID != "c1" {
		t.Fatalf("provider options: %v err=%v", rows, err)
	}
	if _, err := (WorkflowWireRoutineResultProvider{}).Options(ctx); err == nil {
		t.Fatalf("provider without source should error, not answer empty")
	}
	if _, err := NewWorkflowWireRoutineResultProvider(wfWireFakeRoutineSource{err: errors.New("down")}).Options(ctx); err == nil {
		t.Fatalf("provider error should propagate")
	}
}

// --- presence bridge --------------------------------------------------------------

func TestWorkflowWirePresenceBridge(t *testing.T) {
	sent := map[string][]WorkflowSpotEvent{}
	hub := NewWorkflowPresenceHub(func(_, workflowID string) bool { return workflowID == "wf-1" })
	transport := NewWorkflowPresenceTransport(hub, nil)
	bridge := NewWorkflowPresenceBridge(transport)
	if bridge.Transport() != transport {
		t.Fatalf("bridge transport mismatch")
	}
	bridge.SetTransport(func(key string, event WorkflowSpotEvent) {
		sent[key] = append(sent[key], event)
	})

	spotA := `{"type":"workflow-spot","workflowId":"wf-1","at":{"x":10,"y":20},"selected":"n1"}`
	spotB := `{"type":"workflow-spot","workflowId":"wf-1","at":{"x":30,"y":40},"selected":"n2"}`
	// String frames (the bridge payload shape) and []byte frames both route.
	if handled, err := bridge.HandleFrame("peer-a", "member-a", spotA); !handled || err != nil {
		t.Fatalf("spot A: handled=%v err=%v", handled, err)
	}
	if handled, err := bridge.HandleFrame("peer-b", "member-b", []byte(spotB)); !handled || err != nil {
		t.Fatalf("spot B: handled=%v err=%v", handled, err)
	}
	if len(sent["peer-b"]) != 1 || sent["peer-b"][0].MemberID != "member-a" {
		t.Fatalf("B snapshot: %v", sent["peer-b"])
	}
	if len(sent["peer-a"]) != 1 || sent["peer-a"][0].MemberID != "member-b" {
		t.Fatalf("A broadcast: %v", sent["peer-a"])
	}
	// Non-spot and non-JSON payload types are not handled; a malformed
	// spot frame is handled with the decode error.
	if handled, err := bridge.HandleFrame("peer-a", "member-a", `{"type":"something-else"}`); handled || err != nil {
		t.Fatalf("non-spot: handled=%v err=%v", handled, err)
	}
	if handled, err := bridge.HandleFrame("peer-a", "member-a", 42); handled || err != nil {
		t.Fatalf("non-text frame: handled=%v err=%v", handled, err)
	}
	if handled, err := bridge.HandleFrame("peer-a", "member-a", `{"type":"workflow-spot","workflowId":123,"at":null,"selected":null}`); !handled || err == nil {
		t.Fatalf("malformed spot: handled=%v err=%v", handled, err)
	}
	// Typed HandleControl delegates identically.
	if handled, err := bridge.HandleControl("peer-a", "member-a", json.RawMessage(spotA)); !handled || err != nil {
		t.Fatalf("HandleControl: handled=%v err=%v", handled, err)
	}

	// Rebinding the writer redirects relay traffic; the old writer goes quiet.
	sent2 := map[string][]WorkflowSpotEvent{}
	bridge.SetTransport(func(key string, event WorkflowSpotEvent) {
		sent2[key] = append(sent2[key], event)
	})
	spotB2 := `{"type":"workflow-spot","workflowId":"wf-1","at":{"x":99,"y":88},"selected":"n3"}`
	if handled, err := bridge.HandleFrame("peer-b", "member-b", spotB2); !handled || err != nil {
		t.Fatalf("rebound spot B: handled=%v err=%v", handled, err)
	}
	if len(sent2["peer-a"]) == 0 {
		t.Fatalf("rebound writer should receive the broadcast: %v", sent2)
	}

	// Leave relays the exit to the remaining seat through the bridge.
	bridge.Leave("peer-a")
	if len(sent2["peer-b"]) == 0 {
		t.Fatalf("leave should broadcast to peer-b: %v", sent2["peer-b"])
	}
	last := sent2["peer-b"][len(sent2["peer-b"])-1]
	if last.MemberID != "member-a" || last.Spot != nil {
		t.Fatalf("leave event: %+v", last)
	}
	// Recheck/Sweep/Clear are safe no-ops-or-delegations on live seats.
	bridge.Recheck("")
	bridge.Sweep()
	bridge.Clear()

	// Nil bridge and nil transport: every entry point no-ops safely.
	var nilBridge *WorkflowPresenceBridge
	nilBridge.Leave("peer-a")
	nilBridge.SetTransport(func(string, WorkflowSpotEvent) {})
	nilBridge.Recheck("")
	nilBridge.Sweep()
	nilBridge.Clear()
	if handled, err := nilBridge.HandleFrame("peer-a", "member-a", spotA); handled || err != nil {
		t.Fatalf("nil bridge frame: handled=%v err=%v", handled, err)
	}
	if nilBridge.Transport() != nil {
		t.Fatalf("nil bridge transport should be nil")
	}
	empty := NewWorkflowPresenceBridge(nil)
	if empty.Transport() != nil {
		t.Fatalf("nil-transport bridge should report a nil transport")
	}
	empty.Leave("peer-a")
	if handled, err := empty.HandleFrame("peer-a", "member-a", spotA); handled || err != nil {
		t.Fatalf("nil-transport frame: handled=%v err=%v", handled, err)
	}
}

// --- wiring constructor + attach ---------------------------------------------------

func TestWorkflowWireWiringGatingAndAttach(t *testing.T) {
	ctx := context.Background()

	// Nil store: empty wiring, attach refuses (nil, no panic).
	empty := NewWorkflowProducerWiring(WorkflowProducerWiringDeps{})
	if empty.Portable != nil || empty.GitHub != nil || empty.RoutineResults != nil ||
		empty.Presence != nil || empty.PresenceBridge != nil {
		t.Fatalf("nil-store wiring should be empty: %+v", empty)
	}
	var nilWiring *WorkflowProducerWiring
	if got := nilWiring.Attach(nil); got != nil {
		t.Fatalf("nil wiring attach: %v", got)
	}
	if got := empty.Attach(nil); got != nil {
		t.Fatalf("nil router attach: %v", got)
	}

	fakeAgents := wfWireFakeAgents{rows: []json.RawMessage{
		json.RawMessage(`{"id":"a1","name":"Ada","title":"Coder"}`),
	}}
	fakeChannels := wfWireFakeChannels{names: map[string]string{"chan-1": "general"}}
	fakeFiles := wfWireFakeFiles{staged: map[string]files.Staged{
		"file-9": {Name: "brief.txt", Mime: "text/plain", Size: 12},
	}}

	// Store-only wiring: portable builds (export works through the
	// adapters end to end); GitHub/routine-results/presence stay nil
	// and nothing of theirs announces.
	router, wfStore, _ := openWorkflowRouter(t, WorkflowsDeps{})
	router.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})
	wiring := NewWorkflowProducerWiring(WorkflowProducerWiringDeps{
		Store:      wfStore,
		Agents:     fakeAgents,
		Channels:   fakeChannels,
		Files:      fakeFiles,
		AppVersion: "9.9.9",
		Timezone:   func() string { return "America/Sao_Paulo" },
	})
	if wiring.Portable == nil {
		t.Fatalf("portable should build with a store")
	}
	if wiring.GitHub != nil || wiring.RoutineResults != nil || wiring.Presence != nil || wiring.PresenceBridge != nil {
		t.Fatalf("ungated producers should stay nil: gitHub=%v routine=%v presence=%v",
			wiring.GitHub != nil, wiring.RoutineResults != nil, wiring.Presence != nil)
	}
	if wiring.Deps.GitHub != nil || wiring.Deps.RoutineResults != nil || wiring.Deps.Presence != nil {
		t.Fatalf("deps should mirror the nil producers: %+v", wiring.Deps)
	}
	announced := wiring.Attach(router)
	if !wfMiscHasCapability(announced, WorkflowsPortableCapability) {
		t.Fatalf("announced %v: portable missing", announced)
	}
	for _, unwanted := range []string{WorkflowsGitHubCapability, WorkflowsChatsCapability, WorkflowPresenceCapability, RoutineResultsCapability} {
		if wfMiscHasCapability(announced, unwanted) {
			t.Fatalf("announced %v: %s announced without a producer", announced, unwanted)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate store-only: %v", err)
	}

	id, _ := mustCreateWorkflow(t, router, `{"title":"Ship it","graph":`+workflowProducersGraph+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id})
	res := router.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 200 {
		t.Fatalf("export through wiring: status %d body %v", res.Status, res.Body)
	}
	got := workflowBody(t, res)
	if got["problem"] != nil {
		t.Fatalf("export problem: %v", got["problem"])
	}
	text, _ := got["text"].(string)
	var file map[string]any
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		t.Fatalf("export text not JSON: %v", err)
	}
	if file["minAppVersion"] != "9.9.9" {
		t.Fatalf("export app version: %v", file["minAppVersion"])
	}
	refs, _ := file["references"].(map[string]any)
	agentRef, _ := refs["agent-1"].(map[string]any)
	if agentRef["name"] != "Ada" || agentRef["title"] != "Coder" {
		t.Fatalf("export agent ref through adapters: %v", agentRef)
	}
	chanRef, _ := refs["channel-1"].(map[string]any)
	if chanRef["name"] != "general" {
		t.Fatalf("export channel ref through adapters: %v", chanRef)
	}

	// Full wiring: every producer builds and announces; the presence
	// predicate follows the router's live hidden set.
	router2, wfStore2, _ := openWorkflowRouter(t, WorkflowsDeps{})
	router2.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore2})
	sent := map[string][]WorkflowSpotEvent{}
	full := NewWorkflowProducerWiring(WorkflowProducerWiringDeps{
		Store:       wfStore2,
		Router:      router2,
		Agents:      fakeAgents,
		Channels:    fakeChannels,
		Files:       fakeFiles,
		AppVersion:  "9.9.9",
		GitHubToken: wfWireFakeToken{token: "tok-1"},
		RoutineResults: wfWireFakeRoutineSource{rows: []RoutineResultConnection{
			{ConnectionID: "conn-slack", Platform: "slack", ConnectionName: "Acme",
				Places: []RoutineResultPlace{{ID: "C1", Name: "general"}}},
			{ConnectionID: "conn-wa", Platform: "whatsapp", ConnectionName: "WA",
				Places: []RoutineResultPlace{{ID: "w1", Name: "me"}}},
		}},
		Presence: true,
		PresenceSend: func(key string, event WorkflowSpotEvent) {
			sent[key] = append(sent[key], event)
		},
	})
	if full.GitHub == nil || full.RoutineResults == nil || full.Presence == nil || full.PresenceBridge == nil {
		t.Fatalf("full wiring should build every producer: %+v", full)
	}
	if full.PresenceBridge.Transport() != full.Presence {
		t.Fatalf("bridge should wrap the wiring transport")
	}
	if tok, err := full.GitHub.Token(ctx, "owner/repo"); err != nil || tok != "tok-1" {
		t.Fatalf("wiring github token: %q err=%v", tok, err)
	}
	options, err := full.RoutineResults.Options(ctx)
	if err != nil || len(options) != 1 || options[0].Platform != "slack" {
		t.Fatalf("wiring routine options (whatsapp filtered): %v err=%v", options, err)
	}
	announced = full.Attach(router2)
	for _, want := range []string{
		WorkflowsPortableCapability, WorkflowsGitHubCapability, WorkflowsChatsCapability,
		WorkflowPresenceCapability, RoutineResultsCapability,
	} {
		if !wfMiscHasCapability(announced, want) {
			t.Fatalf("announced %v: %s missing", announced, want)
		}
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate full: %v", err)
	}

	wfID, _ := mustCreateWorkflow(t, router2, `{"title":"Live","graph":`+workflowProducersGraph+`}`)
	canView := NewWorkflowWirePresenceCanView(wfStore2, router2)
	if !canView("peer-a", wfID) {
		t.Fatalf("canView should admit an existing workflow")
	}
	if canView("peer-a", "no-such-workflow") {
		t.Fatalf("canView should deny an unknown workflow")
	}
	// The bridge built by the wiring relays through PresenceSend.
	spot := `{"type":"workflow-spot","workflowId":"` + wfID + `","at":{"x":1,"y":2},"selected":"n1"}`
	if handled, err := full.PresenceBridge.HandleFrame("peer-a", "member-a", spot); !handled || err != nil {
		t.Fatalf("wiring bridge spot A: handled=%v err=%v", handled, err)
	}
	if handled, err := full.PresenceBridge.HandleFrame("peer-b", "member-b", spot); !handled || err != nil {
		t.Fatalf("wiring bridge spot B: handled=%v err=%v", handled, err)
	}
	if len(sent["peer-b"]) != 1 || sent["peer-b"][0].MemberID != "member-a" {
		t.Fatalf("wiring bridge snapshot: %v", sent["peer-b"])
	}
	full.PresenceBridge.Leave("peer-a")

	// Hiding the graph's agent flips canView for the same workflow.
	router2.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	if canView("peer-a", wfID) {
		t.Fatalf("canView should deny a workflow whose agent is hidden")
	}
}
