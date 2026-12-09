package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openWorkflowRouter builds a router with the workflows surface
// attached over a real temp SQLite database.
func openWorkflowRouter(t *testing.T, deps WorkflowsDeps) (*Router, *WorkflowStore, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if deps.Store == nil {
		deps.Store = NewWorkflowStore(db)
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithWorkflows(deps)
	return router, deps.Store, db
}

func workflowBody(t *testing.T, result Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return body
}

const workflowGraphFixture = `{
  "nodes":[
    {"id":"t1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"manual"}},
    {"id":"p1","kind":"prompt","at":{"x":10,"y":20},"fields":{"text":"hello"}},
    {"id":"a1n","kind":"agent","at":{"x":30,"y":40},"fields":{"agentId":"a1"}},
    {"id":"c1","kind":"condition","at":{"x":50,"y":60},"fields":{}},
    {"id":"o1","kind":"output","at":{"x":70,"y":80},"fields":{"message":"done"}},
    {"id":"n1","kind":"note","at":{"x":90,"y":100},"locked":true,"fields":{}}
  ],
  "edges":[
    {"id":"e1","from":"t1","to":"p1","type":"text"},
    {"id":"e2","from":"p1","to":"c1","type":"text"},
    {"id":"e3","from":"c1","to":"o1","type":"text","branch":"yes"},
    {"id":"e4","from":"c1","to":"a1n","type":"text","branch":"no"}
  ],
  "strokes":[
    {"id":"s1","brush":"b1","color":"red","width":3,"points":[{"x":1,"y":2},{"x":3,"y":4}]}
  ]
}`

func mustCreateWorkflow(t *testing.T, router *Router, body string) (string, map[string]any) {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", WorkflowCreateRoute, json.RawMessage(body))
	if result.Status != 200 {
		t.Fatalf("create: status %d body %v, want 200", result.Status, result.Body)
	}
	detail := workflowBody(t, result)
	summary, ok := detail["summary"].(map[string]any)
	if !ok || summary["id"] == nil {
		t.Fatalf("create: detail %v, want summary.id", detail)
	}
	return summary["id"].(string), detail
}

func TestWorkflowsCRUDRoundTrip(t *testing.T) {
	ctx := context.Background()
	var changed []string
	router, _, _ := openWorkflowRouter(t, WorkflowsDeps{
		OnChanged: func(workflowID string) { changed = append(changed, workflowID) },
	})

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := router.Capabilities()
	hasPause, hasWorkflows := false, false
	for _, name := range announced {
		if name == WorkflowsPauseCapability {
			hasPause = true
		}
		if name == WorkflowsCapability {
			hasWorkflows = true
		}
	}
	if !hasPause {
		t.Errorf("capabilities %v: %s not announced", announced, WorkflowsPauseCapability)
	}
	if hasWorkflows {
		t.Errorf("capabilities %v: %s announced without a run producer", announced, WorkflowsCapability)
	}

	id, detail := mustCreateWorkflow(t, router, `{"title":"  My flow  ","paused":true,"graph":`+workflowGraphFixture+`}`)
	summary := detail["summary"].(map[string]any)
	if summary["title"] != "My flow" {
		t.Fatalf("create title: %v, want trimmed %q", summary["title"], "My flow")
	}
	if summary["paused"] != true || summary["steps"] != float64(5) || summary["lastRun"] != nil {
		t.Fatalf("create summary: %v, want paused, 5 steps, null lastRun", summary)
	}
	if detail["revision"] != float64(0) || detail["hostFormat"] != float64(4) {
		t.Fatalf("create detail: revision/hostFormat in %v, want 0/4", detail)
	}
	triggers, ok := detail["triggers"].([]any)
	if !ok || len(triggers) != 1 {
		t.Fatalf("create triggers: %v, want one manual trigger", detail["triggers"])
	}
	trigger := triggers[0].(map[string]any)
	if trigger["nodeId"] != "t1" || trigger["type"] != "manual" || trigger["nextDueAt"] != nil || trigger["webhookUrl"] != nil {
		t.Fatalf("create trigger: %v, want manual t1 with null due/url", trigger)
	}
	graph := detail["graph"].(map[string]any)
	if len(graph["nodes"].([]any)) != 6 || len(graph["edges"].([]any)) != 4 || len(graph["strokes"].([]any)) != 1 {
		t.Fatalf("create graph: nodes/edges/strokes in %v, want 6/4/1", graph)
	}

	listed := router.Dispatch(ctx, "POST", WorkflowListRoute, json.RawMessage(`{}`))
	if listed.Status != 200 {
		t.Fatalf("list: status %d body %v, want 200", listed.Status, listed.Body)
	}
	rows := workflowBody(t, listed)["workflows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != id {
		t.Fatalf("list: %v, want the created workflow", rows)
	}

	got := router.Dispatch(ctx, "POST", WorkflowGetRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	if got.Status != 200 {
		t.Fatalf("get: status %d body %v, want 200", got.Status, got.Body)
	}
	gotDetail := workflowBody(t, got)
	gotGraph := gotDetail["graph"].(map[string]any)
	foundAgent := false
	for _, rawNode := range gotGraph["nodes"].([]any) {
		node := rawNode.(map[string]any)
		if node["id"] == "a1n" {
			foundAgent = node["fields"].(map[string]any)["agentId"] == "a1"
		}
		if node["id"] == "n1" && node["locked"] != true {
			t.Fatalf("get note node: %v, want locked true", node)
		}
	}
	if !foundAgent {
		t.Fatalf("get graph: agent node fields lost in %v", gotGraph["nodes"])
	}

	renamed := router.Dispatch(ctx, "POST", WorkflowRenameRoute,
		json.RawMessage(`{"workflowId":"`+id+`","title":"Renamed"}`))
	if renamed.Status != 200 || workflowBody(t, renamed)["title"] != "Renamed" {
		t.Fatalf("rename: status %d body %v, want renamed summary", renamed.Status, renamed.Body)
	}

	updatedGraph := strings.Replace(workflowGraphFixture, `"text":"hello"`, `"text":"changed"`, 1)
	saved := router.Dispatch(ctx, "POST", WorkflowSaveGraphRoute, json.RawMessage(
		`{"workflowId":"`+id+`","baseRevision":0,"graph":`+updatedGraph+`}`))
	if saved.Status != 200 {
		t.Fatalf("save-graph: status %d body %v, want 200", saved.Status, saved.Body)
	}
	savedBody := workflowBody(t, saved)
	if savedBody["ok"] != true || savedBody["revision"] != float64(1) {
		t.Fatalf("save-graph: %v, want ok revision 1", savedBody)
	}

	stale := router.Dispatch(ctx, "POST", WorkflowSaveGraphRoute, json.RawMessage(
		`{"workflowId":"`+id+`","baseRevision":0,"graph":`+workflowGraphFixture+`}`))
	if stale.Status != 200 {
		t.Fatalf("save-graph stale: status %d body %v, want 200 conflict", stale.Status, stale.Body)
	}
	staleBody := workflowBody(t, stale)
	if staleBody["ok"] != false {
		t.Fatalf("save-graph stale: %v, want ok:false conflict", staleBody)
	}
	conflict := staleBody["conflict"].(map[string]any)
	if conflict["revision"] != float64(1) {
		t.Fatalf("save-graph conflict: revision %v, want 1", conflict["revision"])
	}

	versions := router.Dispatch(ctx, "POST", WorkflowVersionsRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	if versions.Status != 200 {
		t.Fatalf("versions: status %d body %v, want 200", versions.Status, versions.Body)
	}
	versionRows := workflowBody(t, versions)["versions"].([]any)
	if len(versionRows) != 1 {
		t.Fatalf("versions: %v, want one auto version", versionRows)
	}
	version := versionRows[0].(map[string]any)
	if version["kind"] != "auto" || version["revision"] != float64(1) || version["id"] == nil {
		t.Fatalf("version row: %v, want auto@1 with id", version)
	}
	versionID := version["id"].(string)

	versionGraph := router.Dispatch(ctx, "POST", WorkflowVersionGraphRoute, json.RawMessage(
		`{"workflowId":"`+id+`","versionId":"`+versionID+`"}`))
	if versionGraph.Status != 200 {
		t.Fatalf("version-graph: status %d body %v, want 200", versionGraph.Status, versionGraph.Body)
	}
	vgGraph := workflowBody(t, versionGraph)["graph"].(map[string]any)
	promptText := ""
	for _, rawNode := range vgGraph["nodes"].([]any) {
		node := rawNode.(map[string]any)
		if node["id"] == "p1" {
			promptText = node["fields"].(map[string]any)["text"].(string)
		}
	}
	if promptText != "changed" {
		t.Fatalf("version-graph prompt text: %q, want changed", promptText)
	}

	restored := router.Dispatch(ctx, "POST", WorkflowRestoreVersionRoute, json.RawMessage(
		`{"workflowId":"`+id+`","versionId":"`+versionID+`"}`))
	if restored.Status != 200 {
		t.Fatalf("restore-version: status %d body %v, want 200", restored.Status, restored.Body)
	}
	restoredDetail := workflowBody(t, restored)
	if restoredDetail["revision"] != float64(2) {
		t.Fatalf("restore-version: revision %v, want 2", restoredDetail["revision"])
	}
	restoredVersions := router.Dispatch(ctx, "POST", WorkflowVersionsRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	rows2 := workflowBody(t, restoredVersions)["versions"].([]any)
	kinds := map[string]bool{}
	for _, rawRow := range rows2 {
		kinds[rawRow.(map[string]any)["kind"].(string)] = true
	}
	if len(rows2) != 2 || !kinds["restore"] || !kinds["auto"] {
		t.Fatalf("versions after restore: %v, want auto+restore", rows2)
	}

	paused := router.Dispatch(ctx, "POST", WorkflowPauseRoute,
		json.RawMessage(`{"workflowId":"`+id+`","paused":false}`))
	if paused.Status != 200 {
		t.Fatalf("pause: status %d body %v, want 200", paused.Status, paused.Body)
	}
	if _, present := workflowBody(t, paused)["paused"]; present {
		t.Fatalf("pause summary: %v, want paused omitted when false", paused.Body)
	}

	removed := router.Dispatch(ctx, "POST", WorkflowDeleteRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	if removed.Status != 200 {
		t.Fatalf("delete: status %d body %v, want 200", removed.Status, removed.Body)
	}
	gone := router.Dispatch(ctx, "POST", WorkflowGetRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	if gone.Status != 404 || errorCode(t, gone) != "not_found" {
		t.Fatalf("get after delete: status %d code %s, want 404 not_found", gone.Status, errorCode(t, gone))
	}

	// create + rename + save + restore + pause + delete fired; the
	// stale save did not.
	if len(changed) != 6 {
		t.Fatalf("OnChanged fired %d times (%v), want 6", len(changed), changed)
	}
	for _, fired := range changed {
		if fired != id {
			t.Fatalf("OnChanged id %q, want %q", fired, id)
		}
	}
}

func TestWorkflowsDeferredRoutesAreHonest400(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openWorkflowRouter(t, WorkflowsDeps{})

	for _, path := range []string{
		"/v1/workflows/start-run", "/v1/workflows/run-step", "/v1/workflows/runs",
		"/v1/workflows/rotate-webhook-secret",
	} {
		result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{}`))
		if result.Status != 400 || errorCode(t, result) != "unsupported" {
			t.Errorf("%s deferred: got status %d code %s, want 400 unsupported", path, result.Status, errorCode(t, result))
		}
	}
}

func TestWorkflowsUnknownIDsHonest404(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openWorkflowRouter(t, WorkflowsDeps{})
	id, _ := mustCreateWorkflow(t, router, `{"title":"known"}`)

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"get", WorkflowGetRoute, `{"workflowId":"ghost"}`},
		{"rename", WorkflowRenameRoute, `{"workflowId":"ghost","title":"x"}`},
		{"delete", WorkflowDeleteRoute, `{"workflowId":"ghost"}`},
		{"save-graph", WorkflowSaveGraphRoute, `{"workflowId":"ghost","baseRevision":0,"graph":{"nodes":[],"edges":[],"strokes":[]}}`},
		{"versions", WorkflowVersionsRoute, `{"workflowId":"ghost"}`},
		{"version-graph unknown workflow", WorkflowVersionGraphRoute, `{"workflowId":"ghost","versionId":"v1"}`},
		{"restore unknown workflow", WorkflowRestoreVersionRoute, `{"workflowId":"ghost","versionId":"v1"}`},
		{"pause", WorkflowPauseRoute, `{"workflowId":"ghost","paused":true}`},
		{"version-graph unknown version", WorkflowVersionGraphRoute, `{"workflowId":"` + id + `","versionId":"ghost"}`},
		{"restore unknown version", WorkflowRestoreVersionRoute, `{"workflowId":"` + id + `","versionId":"ghost"}`},
	} {
		result := router.Dispatch(ctx, "POST", tc.path, json.RawMessage(tc.body))
		if result.Status != 404 || errorCode(t, result) != "not_found" {
			t.Errorf("%s: got status %d code %s body %v, want 404 not_found", tc.name, result.Status, errorCode(t, result), result.Body)
		}
	}
}

func TestWorkflowsValidation(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openWorkflowRouter(t, WorkflowsDeps{})
	id, _ := mustCreateWorkflow(t, router, `{"title":"base"}`)

	astralTitle := strings.Repeat("😀", 81) // 162 UTF-16 units > 160
	oneNode := func(node string) string {
		return `{"title":"t","graph":{"nodes":[` + node + `],"edges":[],"strokes":[]}}`
	}
	longFieldText := strings.Repeat("a", 20001)
	manyNodes := func(count int) string {
		var b strings.Builder
		b.WriteString(`{"title":"t","graph":{"nodes":[`)
		for i := 0; i < count; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"id":"n%d","kind":"prompt","at":{"x":0,"y":0},"fields":{}}`, i)
		}
		b.WriteString(`],"edges":[],"strokes":[]}}`)
		return b.String()
	}
	edgeGraph := func(edges string) string {
		return `{"title":"t","graph":{"nodes":[
			{"id":"t1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"manual"}},
			{"id":"c1","kind":"condition","at":{"x":0,"y":0},"fields":{}},
			{"id":"p1","kind":"prompt","at":{"x":0,"y":0},"fields":{}},
			{"id":"o1","kind":"output","at":{"x":0,"y":0},"fields":{}},
			{"id":"n1","kind":"note","at":{"x":0,"y":0},"fields":{}}
		],"edges":[` + edges + `],"strokes":[]}}`
	}

	for _, tc := range []struct {
		name   string
		path   string
		body   string
		status int
		code   string
	}{
		{"blank title", WorkflowCreateRoute, `{"title":"   "}`, 400, "invalid_request"},
		{"title over 160 units", WorkflowCreateRoute, `{"title":"` + astralTitle + `"}`, 400, "invalid_request"},
		{"paused false", WorkflowCreateRoute, `{"title":"t","paused":false}`, 400, "invalid_request"},
		{"extra key", WorkflowCreateRoute, `{"title":"t","bogus":1}`, 400, "invalid_request"},
		{"bad node kind", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"bogus-kind","at":{"x":0,"y":0},"fields":{}}`), 400, "invalid_request"},
		{"uppercase node kind", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"Prompt","at":{"x":0,"y":0},"fields":{}}`), 400, "invalid_request"},
		{"field text too long", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"prompt","at":{"x":0,"y":0},"fields":{"text":"` + longFieldText + `"}}`), 400, "invalid_request"},
		{"field name too long", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"prompt","at":{"x":0,"y":0},"fields":{"` + strings.Repeat("a", 65) + `":"v"}}`), 400, "invalid_request"},
		{"field nested value", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"prompt","at":{"x":0,"y":0},"fields":{"text":{"x":1}}}`), 400, "invalid_request"},
		{"duplicate node id", WorkflowCreateRoute, `{"title":"t","graph":{"nodes":[{"id":"n1","kind":"prompt","at":{"x":0,"y":0},"fields":{}},{"id":"n1","kind":"prompt","at":{"x":1,"y":1},"fields":{}}],"edges":[],"strokes":[]}}`, 400, "invalid_request"},
		{"too many nodes", WorkflowCreateRoute, manyNodes(201), 400, "invalid_request"},
		{"edge to annotation", WorkflowCreateRoute, edgeGraph(`{"id":"e1","from":"t1","to":"n1","type":"text"}`), 400, "invalid_request"},
		{"edge bad port", WorkflowCreateRoute, edgeGraph(`{"id":"e1","from":"t1","to":"o1","type":"image"}`), 400, "invalid_request"},
		{"condition without branch", WorkflowCreateRoute, edgeGraph(`{"id":"e1","from":"c1","to":"o1","type":"text"}`), 400, "invalid_request"},
		{"branch from prompt", WorkflowCreateRoute, edgeGraph(`{"id":"e1","from":"p1","to":"o1","type":"text","branch":"yes"}`), 400, "invalid_request"},
		{"duplicate edge", WorkflowCreateRoute, edgeGraph(`{"id":"e1","from":"t1","to":"p1","type":"text"},{"id":"e2","from":"t1","to":"p1","type":"text"}`), 400, "invalid_request"},
		{"schedule on prompt", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"prompt","at":{"x":0,"y":0},"fields":{},"schedule":{"kind":"daily","time":"09:00"}}`), 400, "invalid_request"},
		{"schedule bad time", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"schedule"},"schedule":{"kind":"daily","time":"25:00"}}`), 400, "invalid_request"},
		{"schedule bad once date", WorkflowCreateRoute, oneNode(`{"id":"n1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"schedule"},"schedule":{"kind":"once","date":"2026-02-29","time":"09:00"}}`), 400, "invalid_request"},
		{"negative baseRevision", WorkflowSaveGraphRoute, `{"workflowId":"` + id + `","baseRevision":-1,"graph":{"nodes":[],"edges":[],"strokes":[]}}`, 400, "invalid_request"},
		{"fractional baseRevision", WorkflowSaveGraphRoute, `{"workflowId":"` + id + `","baseRevision":1.5,"graph":{"nodes":[],"edges":[],"strokes":[]}}`, 400, "invalid_request"},
		{"empty identifier", WorkflowGetRoute, `{"workflowId":""}`, 400, "invalid_request"},
		{"identifier too long", WorkflowGetRoute, `{"workflowId":"` + strings.Repeat("a", 129) + `"}`, 400, "invalid_request"},
	} {
		result := router.Dispatch(ctx, "POST", tc.path, json.RawMessage(tc.body))
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}

	// Exactly-at-limit astral title passes (80 emoji = 160 units).
	atLimit := router.Dispatch(ctx, "POST", WorkflowCreateRoute,
		json.RawMessage(`{"title":"`+strings.Repeat("😀", 80)+`"}`))
	if atLimit.Status != 200 {
		t.Fatalf("at-limit title: status %d body %v, want 200", atLimit.Status, atLimit.Body)
	}

	// A valid once-schedule trigger stores a schedule trigger row.
	scheduled, detail := mustCreateWorkflow(t, router, oneNode(
		`{"id":"n1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"schedule"},"schedule":{"kind":"once","date":"2030-01-15","time":"09:30"}}`))
	_ = scheduled
	triggers := detail["triggers"].([]any)
	if len(triggers) != 1 || triggers[0].(map[string]any)["type"] != "schedule" {
		t.Fatalf("scheduled triggers: %v, want one schedule trigger", triggers)
	}
}

func TestWorkflowsHiddenAgentFiltering(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openWorkflowRouter(t, WorkflowsDeps{})
	agentID, _ := mustCreateWorkflow(t, router, `{"title":"with agent","graph":`+workflowGraphFixture+`}`)
	plainID, _ := mustCreateWorkflow(t, router, `{"title":"plain"}`)

	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})

	listed := router.Dispatch(ctx, "POST", WorkflowListRoute, json.RawMessage(`{}`))
	rows := workflowBody(t, listed)["workflows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != plainID {
		t.Fatalf("list with hidden agent: %v, want only the plain workflow", rows)
	}
	got := router.Dispatch(ctx, "POST", WorkflowGetRoute, json.RawMessage(`{"workflowId":"`+agentID+`"}`))
	if got.Status != 404 {
		t.Fatalf("get hidden-agent workflow: status %d, want 404", got.Status)
	}
}

func TestWorkflowsPersistenceReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithWorkflows(WorkflowsDeps{Store: NewWorkflowStore(db)})
	id, _ := mustCreateWorkflow(t, router, `{"title":"Persisted","graph":`+workflowGraphFixture+`}`)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithWorkflows(WorkflowsDeps{Store: NewWorkflowStore(reopened)})
	got := router2.Dispatch(ctx, "POST", WorkflowGetRoute, json.RawMessage(`{"workflowId":"`+id+`"}`))
	if got.Status != 200 {
		t.Fatalf("get after reopen: status %d body %v, want 200", got.Status, got.Body)
	}
	detail := workflowBody(t, got)
	graph := detail["graph"].(map[string]any)
	if len(graph["nodes"].([]any)) != 6 {
		t.Fatalf("graph after reopen: %v, want 6 nodes", graph["nodes"])
	}
	if detail["summary"].(map[string]any)["title"] != "Persisted" {
		t.Fatalf("summary after reopen: %v, want Persisted", detail["summary"])
	}
}

func TestWorkflowsUnattachedIs404(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{
		WorkflowListRoute, WorkflowGetRoute, WorkflowCreateRoute, WorkflowPauseRoute,
	} {
		result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{}`))
		if result.Status != 404 {
			t.Errorf("%s unattached: got status %d, want 404 route not found", path, result.Status)
		}
	}
	for _, name := range router.Capabilities() {
		if name == WorkflowsCapability || name == WorkflowsPauseCapability {
			t.Errorf("capabilities %v: %s announced before attach", router.Capabilities(), name)
		}
	}
}
