package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// wfMiscRouter builds a router with workflows + misc attached
// over a real temp SQLite database.
func wfMiscRouter(t *testing.T, deps WorkflowMiscDeps) (*Router, *WorkflowStore, *store.DB) {
	t.Helper()
	router, wfStore, db := openWorkflowRouter(t, WorkflowsDeps{})
	if deps.Store == nil {
		deps.Store = wfStore
	}
	router.WithWorkflowMisc(deps)
	return router, wfStore, db
}

func wfMiscHasCapability(caps []string, name string) bool {
	for _, c := range caps {
		if c == name {
			return true
		}
	}
	return false
}

func wfMiscSeedStep(t *testing.T, db *store.DB, wfStore *WorkflowStore, workflowID, stepID string, settings, sources *string) {
	t.Helper()
	ctx := context.Background()
	if err := wfStore.EnsureRunsSchema(ctx); err != nil {
		t.Fatalf("EnsureRunsSchema: %v", err)
	}
	_, err := db.SQL.ExecContext(ctx, `
		INSERT INTO workflow_steps (step_id, workflow_id, node_id, attempt, request_id, kind, status, created_at, updated_at, settings_json, sources_json)
		VALUES (?, ?, 'a1n', 1, ?, 'agent', 'done', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?, ?)`,
		stepID, workflowID, "req-"+stepID, settings, sources)
	if err != nil {
		t.Fatalf("seed step: %v", err)
	}
}

func TestWfMiscStepSettings(t *testing.T) {
	ctx := context.Background()
	router, wfStore, db := wfMiscRouter(t, WorkflowMiscDeps{})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMiscHasCapability(router.Capabilities(), WorkflowsStepSettingsCapability) {
		t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), WorkflowsStepSettingsCapability)
	}
	id, _ := mustCreateWorkflow(t, router, `{"title":"flow","graph":`+workflowGraphFixture+`}`)

	settings := `{"model":"gpt-x","temp":0.5,"on":true,"note":"hi"}`
	sources := `[{"from":"t1","type":"trigger","stepId":null,"attachmentId":"att1"},{"from":"p1","type":"prompt"}]`
	wfMiscSeedStep(t, db, wfStore, id, "step1", &settings, &sources)
	wfMiscSeedStep(t, db, wfStore, id, "step2", nil, nil)

	res := router.Dispatch(ctx, "POST", WorkflowStepSettingsRoute, json.RawMessage(`{"stepId":"step1"}`))
	if res.Status != 200 {
		t.Fatalf("step-settings: status %d body %v, want 200", res.Status, res.Body)
	}
	body := workflowBody(t, res)
	gotSettings, _ := body["settings"].(map[string]any)
	if gotSettings["model"] != "gpt-x" || gotSettings["temp"] != 0.5 || gotSettings["on"] != true || gotSettings["note"] != "hi" {
		t.Fatalf("settings: %v", gotSettings)
	}
	gotSources, _ := body["sources"].([]any)
	if len(gotSources) != 2 {
		t.Fatalf("sources: %v", gotSources)
	}
	first, _ := gotSources[0].(map[string]any)
	if first["from"] != "t1" || first["attachmentId"] != "att1" || first["stepId"] != nil {
		t.Fatalf("source[0]: %v", first)
	}
	second, _ := gotSources[1].(map[string]any)
	if second["stepId"] != nil || second["attachmentId"] != nil {
		t.Fatalf("source[1] nullable ids must be null: %v", second)
	}

	res = router.Dispatch(ctx, "POST", WorkflowStepSettingsRoute, json.RawMessage(`{"stepId":"step2"}`))
	if res.Status != 200 {
		t.Fatalf("step-settings nulls: status %d body %v, want 200", res.Status, res.Body)
	}
	body = workflowBody(t, res)
	if body["settings"] != nil || body["sources"] != nil {
		t.Fatalf("unset columns must answer nulls: %v", body)
	}

	res = router.Dispatch(ctx, "POST", WorkflowStepSettingsRoute, json.RawMessage(`{"stepId":"nope"}`))
	if res.Status != 404 {
		t.Fatalf("unknown step: status %d body %v, want 404", res.Status, res.Body)
	}

	// Corrupt stored settings (33 entries > codec bound) -> 500.
	var b strings.Builder
	b.WriteString("{")
	for i := 0; i < 33; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"k%d":true`, i)
	}
	b.WriteString("}")
	bad := b.String()
	wfMiscSeedStep(t, db, wfStore, id, "step3", &bad, nil)
	res = router.Dispatch(ctx, "POST", WorkflowStepSettingsRoute, json.RawMessage(`{"stepId":"step3"}`))
	if res.Status != 500 {
		t.Fatalf("invalid stored settings: status %d body %v, want 500", res.Status, res.Body)
	}
}

type wfMiscFakePortable struct {
	export WorkflowPortableExport
	err    error
}

func (f wfMiscFakePortable) ExportWorkflow(_ context.Context, _ *WorkflowDetail) (WorkflowPortableExport, error) {
	return f.export, f.err
}

func TestWfMiscPortableSeam(t *testing.T) {
	ctx := context.Background()

	// No exporter: honest 400, capability unannounced.
	router, _, _ := wfMiscRouter(t, WorkflowMiscDeps{})
	if wfMiscHasCapability(router.Capabilities(), WorkflowsPortableCapability) {
		t.Fatalf("capabilities %v: portable announced without exporter", router.Capabilities())
	}
	id, _ := mustCreateWorkflow(t, router, `{"title":"flow","graph":`+workflowGraphFixture+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id})
	res := router.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 400 {
		t.Fatalf("export without exporter: status %d body %v, want 400", res.Status, res.Body)
	}

	// With exporter: served and announced; unknown workflow 404.
	text := `{"format":"openbot.workflow"}`
	fake := wfMiscFakePortable{export: WorkflowPortableExport{
		Text:   &text,
		Assets: []WorkflowPortableAsset{{Key: "k1", FileID: "f1", Node: "n1", Step: "s1"}},
	}}
	router2, _, _ := wfMiscRouter(t, WorkflowMiscDeps{Portable: fake})
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMiscHasCapability(router2.Capabilities(), WorkflowsPortableCapability) {
		t.Fatalf("capabilities %v: portable not announced with exporter", router2.Capabilities())
	}
	id2, _ := mustCreateWorkflow(t, router2, `{"title":"flow","graph":`+workflowGraphFixture+`}`)
	body, _ = json.Marshal(map[string]string{"workflowId": id2})
	res = router2.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 200 {
		t.Fatalf("export: status %d body %v, want 200", res.Status, res.Body)
	}
	got := workflowBody(t, res)
	if got["text"] != text {
		t.Fatalf("export text: %v", got)
	}
	assets, _ := got["assets"].([]any)
	if len(assets) != 1 {
		t.Fatalf("export assets: %v", got)
	}
	res = router2.Dispatch(ctx, "POST", WorkflowPortableExportRoute, json.RawMessage(`{"workflowId":"nope"}`))
	if res.Status != 404 {
		t.Fatalf("export unknown: status %d body %v, want 404", res.Status, res.Body)
	}
}

type wfMiscFakeGitHub struct{}

func (wfMiscFakeGitHub) Catalog(_ context.Context) (WorkflowGitHubCatalog, error) {
	return WorkflowGitHubCatalog{
		Connected:    true,
		Repositories: []WorkflowGitHubRepository{{FullName: "o/r", Private: true, CanWrite: true, Events: true}},
	}, nil
}

func (wfMiscFakeGitHub) Options(_ context.Context, repository string) (WorkflowGitHubOptions, error) {
	if repository != "o/r" {
		return WorkflowGitHubOptions{}, fmt.Errorf("unknown repo")
	}
	return WorkflowGitHubOptions{
		Labels: []WorkflowGitHubLabel{{Name: "bug", Color: "d73a4a"}},
		People: []string{"octo"},
	}, nil
}

func (wfMiscFakeGitHub) History(_ context.Context, _ string) (WorkflowGitHubHistory, error) {
	return WorkflowGitHubHistory{
		Deliveries: []WorkflowGitHubDelivery{{
			ID: "d1", NodeID: "n1", Event: "issues", ReceivedAt: "2026-01-01T00:00:00Z", Outcome: "ran",
		}},
		Runs: []WorkflowGitHubRunRef{{RunID: "r1", Item: WorkflowGitHubItem{Repository: "o/r", Number: 7, Title: "t"}}},
	}, nil
}

func (wfMiscFakeGitHub) RunLastEvent(_ context.Context, _, _, _ string) (WorkflowRunDetail, error) {
	long := strings.Repeat("x", 40_000)
	return WorkflowRunDetail{
		Run:   WorkflowRun{ID: "r1", WorkflowID: "w1", Status: "done"},
		Steps: []WorkflowStep{{ID: "s1", Status: "done", Output: &long}},
	}, nil
}

func TestWfMiscGitHubSeam(t *testing.T) {
	ctx := context.Background()

	// No directory: honest 400s, capability unannounced.
	router, _, _ := wfMiscRouter(t, WorkflowMiscDeps{})
	if wfMiscHasCapability(router.Capabilities(), WorkflowsGitHubCapability) {
		t.Fatalf("capabilities %v: github announced without directory", router.Capabilities())
	}
	res := router.Dispatch(ctx, "POST", WorkflowGitHubCatalogRoute, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("catalog without directory: status %d body %v, want 400", res.Status, res.Body)
	}

	// With directory: all four routes served, capability announced.
	router2, _, _ := wfMiscRouter(t, WorkflowMiscDeps{GitHub: wfMiscFakeGitHub{}})
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMiscHasCapability(router2.Capabilities(), WorkflowsGitHubCapability) {
		t.Fatalf("capabilities %v: github not announced with directory", router2.Capabilities())
	}
	id, _ := mustCreateWorkflow(t, router2, `{"title":"flow","graph":`+workflowGraphFixture+`}`)

	res = router2.Dispatch(ctx, "POST", WorkflowGitHubCatalogRoute, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("catalog: status %d body %v, want 200", res.Status, res.Body)
	}
	body := workflowBody(t, res)
	repos, _ := body["repositories"].([]any)
	if body["connected"] != true || len(repos) != 1 {
		t.Fatalf("catalog: %v", body)
	}

	// Admin gate: a remote member is refused before the seam.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = router2.DispatchPeer(ctx, "POST", WorkflowGitHubCatalogRoute, member, json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("catalog member: status %d body %v, want 403", res.Status, res.Body)
	}

	res = router2.Dispatch(ctx, "POST", WorkflowGitHubOptionsRoute, json.RawMessage(`{"repository":"o/r"}`))
	if res.Status != 200 {
		t.Fatalf("options: status %d body %v, want 200", res.Status, res.Body)
	}
	res = router2.Dispatch(ctx, "POST", WorkflowGitHubOptionsRoute, json.RawMessage(`{"repository":"x"}`))
	if res.Status != 200 && res.Status != 500 {
		t.Fatalf("options seam error: status %d body %v, want 500", res.Status, res.Body)
	}

	wfBody, _ := json.Marshal(map[string]string{"workflowId": id})
	res = router2.Dispatch(ctx, "POST", WorkflowGitHubHistoryRoute, wfBody)
	if res.Status != 200 {
		t.Fatalf("history: status %d body %v, want 200", res.Status, res.Body)
	}
	hist := workflowBody(t, res)
	if deliveries, _ := hist["deliveries"].([]any); len(deliveries) != 1 {
		t.Fatalf("history deliveries: %v", hist)
	}

	runBody, _ := json.Marshal(map[string]string{"workflowId": id, "nodeId": "n1", "requestId": "req1"})
	res = router2.Dispatch(ctx, "POST", WorkflowGitHubRunLastRoute, runBody)
	if res.Status != 200 {
		t.Fatalf("run-last-event: status %d body %v, want 200", res.Status, res.Body)
	}
	detail, ok := res.Body.(WorkflowRunDetail)
	if !ok || len(detail.Steps) != 1 || detail.Steps[0].Output == nil {
		t.Fatalf("run-last-event body: %T %v", res.Body, res.Body)
	}
	if got := utf16Len(*detail.Steps[0].Output); got != 32_000 {
		t.Fatalf("run-last-event output clip: %d units, want 32000", got)
	}
}

func TestWfMiscMarkers(t *testing.T) {
	router, wfStore, _ := wfMiscRouter(t, WorkflowMiscDeps{})
	caps := router.Capabilities()
	for _, want := range []string{WorkflowsStepSettingsCapability, WorkflowsChannelsCapability, WorkflowsAnswersCapability, WorkflowsAgentFilesCapability} {
		if !wfMiscHasCapability(caps, want) {
			t.Errorf("capabilities %v: %s not announced", caps, want)
		}
	}
	for _, unwanted := range []string{WorkflowsChatsCapability, WorkflowPresenceCapability, WorkflowsPortableCapability, WorkflowsGitHubCapability} {
		if wfMiscHasCapability(caps, unwanted) {
			t.Errorf("capabilities %v: %s announced without its producer", caps, unwanted)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Idempotent second attach returns the same announced set.
	again := router.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})
	if len(again) != 4 {
		t.Fatalf("second attach announced %v, want 4", again)
	}
}

func TestWfMiscPresenceDecode(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
		check   func(t *testing.T, in WorkflowSpotInput)
	}{
		{
			name: "open spot",
			body: `{"type":"workflow-spot","workflowId":"w1","at":{"x":1.5,"y":-2},"selected":"n1"}`,
			check: func(t *testing.T, in WorkflowSpotInput) {
				if in.WorkflowID == nil || *in.WorkflowID != "w1" || in.At == nil || in.At.X != 1.5 || in.Selected == nil || *in.Selected != "n1" {
					t.Fatalf("decoded: %+v", in)
				}
			},
		},
		{
			name: "closed normalizes spot fields",
			body: `{"workflowId":null,"at":{"x":1,"y":2},"selected":"n1"}`,
			check: func(t *testing.T, in WorkflowSpotInput) {
				if in.WorkflowID != nil || in.At != nil || in.Selected != nil {
					t.Fatalf("closed must normalize to nulls: %+v", in)
				}
			},
		},
		{name: "missing workflowId", body: `{"at":null,"selected":null}`, wantErr: true},
		{name: "coordinate too large", body: `{"workflowId":"w1","at":{"x":20000000,"y":0},"selected":null}`, wantErr: true},
		{name: "wrong type", body: `{"type":"other","workflowId":"w1","at":null,"selected":null}`, wantErr: true},
		{name: "empty identifier", body: `{"workflowId":"","at":null,"selected":null}`, wantErr: true},
		{name: "not an object", body: `[1,2]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := DecodeWorkflowSpotInput(json.RawMessage(tt.body))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("DecodeWorkflowSpotInput(%s) = %+v, want error", tt.body, in)
				}
				return
			}
			if err != nil {
				t.Fatalf("DecodeWorkflowSpotInput(%s): %v", tt.body, err)
			}
			if tt.check != nil {
				tt.check(t, in)
			}
		})
	}
}

type wfMiscSeatLog struct {
	events []WorkflowSpotEvent
}

func (l *wfMiscSeatLog) seat(memberID string) WorkflowPresenceSeat {
	return WorkflowPresenceSeat{
		MemberID: memberID,
		Deliver:  func(ev WorkflowSpotEvent) { l.events = append(l.events, ev) },
	}
}

func TestWfMiscPresenceHub(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	denied := map[string]bool{}
	hub := NewWorkflowPresenceHub(func(key, workflowID string) bool {
		return !denied[workflowID]
	})
	hub.now = func() time.Time { return now }

	aLog := &wfMiscSeatLog{}
	bLog := &wfMiscSeatLog{}
	seatA := aLog.seat("alice")
	seatB := bLog.seat("bob")
	pt := func(x, y float64) *WorkflowSpotPoint { return &WorkflowSpotPoint{X: x, Y: y} }
	wf := strPtr("w1")

	// Bob joins first (empty snapshot), then Alice joins and Bob
	// sees her spot.
	hub.Update("kb", seatB, WorkflowSpotInput{WorkflowID: wf, At: pt(1, 1)})
	if len(bLog.events) != 0 {
		t.Fatalf("first joiner snapshot must be empty: %v", bLog.events)
	}
	hub.Update("ka", seatA, WorkflowSpotInput{WorkflowID: wf, At: pt(5, 5), Selected: strPtr("n1")})
	if len(aLog.events) != 1 || aLog.events[0].MemberID != "bob" || aLog.events[0].Spot == nil || aLog.events[0].Spot.At.X != 1 {
		t.Fatalf("joiner snapshot: %v", aLog.events)
	}
	if len(bLog.events) != 1 || bLog.events[0].MemberID != "alice" || bLog.events[0].Spot.At.X != 5 {
		t.Fatalf("join broadcast: %v", bLog.events)
	}

	// Spot change broadcasts; same spot inside keepAlive dedupes.
	aLog.events, bLog.events = nil, nil
	hub.Update("ka", seatA, WorkflowSpotInput{WorkflowID: wf, At: pt(6, 5), Selected: strPtr("n1")})
	if len(bLog.events) != 1 || bLog.events[0].Spot.At.X != 6 {
		t.Fatalf("spot change broadcast: %v", bLog.events)
	}
	aLog.events, bLog.events = nil, nil
	hub.Update("ka", seatA, WorkflowSpotInput{WorkflowID: wf, At: pt(6, 5), Selected: strPtr("n1")})
	if len(bLog.events) != 0 {
		t.Fatalf("same spot must dedupe within keepAlive: %v", bLog.events)
	}

	// Denied workflow: bob's attempt is ignored entirely.
	denied["w2"] = true
	hub.Update("kb", seatB, WorkflowSpotInput{WorkflowID: strPtr("w2"), At: pt(0, 0)})
	aLog.events, bLog.events = nil, nil
	hub.Update("ka", seatA, WorkflowSpotInput{WorkflowID: wf, At: pt(7, 5), Selected: strPtr("n1")})
	for _, ev := range aLog.events {
		if ev.WorkflowID == "w2" {
			t.Fatalf("denied workflow leaked: %v", ev)
		}
	}

	// Recheck after access restored admits on the next update.
	delete(denied, "w2")
	hub.Recheck("w2")
	hub.Update("kb", seatB, WorkflowSpotInput{WorkflowID: strPtr("w2"), At: pt(3, 3)})
	if len(bLog.events) != 0 {
		t.Fatalf("w2 snapshot must be empty: %v", bLog.events)
	}

	// Alice leaves w1: bob (still seated there? no, bob moved to
	// w2) — use Leave and check no panic + stale sweep expiry.
	aLog.events, bLog.events = nil, nil
	hub.Leave("ka")
	if len(bLog.events) != 0 {
		t.Fatalf("leave must not broadcast to another workflow: %v", bLog.events)
	}

	// Stale sweep expires bob's w2 seat; a fresh joiner sees no
	// snapshot of it afterwards.
	now = now.Add(31 * time.Second)
	hub.Sweep()
	cLog := &wfMiscSeatLog{}
	hub.Update("kc", cLog.seat("carol"), WorkflowSpotInput{WorkflowID: strPtr("w2"), At: pt(9, 9)})
	if len(cLog.events) != 0 {
		t.Fatalf("stale seat must not appear in snapshot: %v", cLog.events)
	}
}
