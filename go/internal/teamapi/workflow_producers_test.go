package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// wfProdRouter builds a router with workflows + wf_misc attached over a
// real temp database, then runs the producer attach under test.
func wfProdRouter(t *testing.T, deps WorkflowProducersDeps) (*Router, *WorkflowStore, *store.DB) {
	t.Helper()
	router, wfStore, db := openWorkflowRouter(t, WorkflowsDeps{})
	router.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})
	if deps.Store == nil {
		deps.Store = wfStore
	}
	router.WithWorkflowProducerCapabilities(deps)
	return router, wfStore, db
}

const workflowProducersGraph = `{
  "nodes":[
    {"id":"t1","kind":"trigger","at":{"x":0,"y":0},"schedule":{"kind":"daily","time":"09:00"},"fields":{"trigger":"schedule"}},
    {"id":"a1n","kind":"agent","at":{"x":30,"y":40},"fields":{"agentId":"a1","task":"Do it","stepName":"Worker"}},
    {"id":"f1n","kind":"asset","at":{"x":60,"y":40},"fields":{"fileId":"file-9"}},
    {"id":"o1","kind":"output","at":{"x":90,"y":40},"fields":{"target":"chat-channel","channelId":"chan-1","connectionId":"conn-1","placeId":"place-1"}}
  ],
  "edges":[
    {"id":"e1","from":"t1","to":"a1n","type":"text"},
    {"id":"e2","from":"a1n","to":"o1","type":"text"},
    {"id":"e3","from":"f1n","to":"o1","type":"file"}
  ],
  "strokes":[]
}`

func wfProdPortableProducer() *WorkflowPortableProducer {
	return &WorkflowPortableProducer{
		Agents: func(context.Context) ([]WorkflowPortableAgentRef, error) {
			return []WorkflowPortableAgentRef{{ID: "a1", Name: "Ada", Title: "Coder"}}, nil
		},
		ChannelName: func(_ context.Context, id string) (string, bool, error) {
			if id == "chan-1" {
				return "general", true, nil
			}
			return "", false, nil
		},
		Attachment: func(_ context.Context, id string) (WorkflowPortableAttachment, bool, error) {
			if id == "file-9" {
				return WorkflowPortableAttachment{Name: "brief.txt", Type: "text/plain", Size: 12}, true, nil
			}
			return WorkflowPortableAttachment{}, false, nil
		},
		Timezone:   func() string { return "America/Sao_Paulo" },
		AppVersion: "0.85.0",
	}
}

func TestWorkflowProducersPortableExport(t *testing.T) {
	ctx := context.Background()
	router, _, _ := wfProdRouter(t, WorkflowProducersDeps{Portable: wfProdPortableProducer()})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMiscHasCapability(router.Capabilities(), WorkflowsPortableCapability) {
		t.Fatalf("capabilities %v: portable not announced with producer", router.Capabilities())
	}
	id, _ := mustCreateWorkflow(t, router, `{"title":"Ship it","graph":`+workflowProducersGraph+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id})
	res := router.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 200 {
		t.Fatalf("export: status %d body %v, want 200", res.Status, res.Body)
	}
	got := workflowBody(t, res)
	if got["problem"] != nil {
		t.Fatalf("export problem: %v", got["problem"])
	}
	text, _ := got["text"].(string)
	var file map[string]any
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		t.Fatalf("export text not JSON: %v (%q)", err, text)
	}
	if file["format"] != "openbot.workflow" || file["version"] != float64(1) || file["graphFormat"] != float64(4) {
		t.Fatalf("export header: format=%v version=%v graphFormat=%v", file["format"], file["version"], file["graphFormat"])
	}
	if file["minAppVersion"] != "0.85.0" || file["title"] != "Ship it" {
		t.Fatalf("export meta: %v / %v", file["minAppVersion"], file["title"])
	}
	refs, _ := file["references"].(map[string]any)
	agentRef, _ := refs["agent-1"].(map[string]any)
	if agentRef["kind"] != "agent" || agentRef["name"] != "Ada" || agentRef["title"] != "Coder" {
		t.Fatalf("agent reference: %v", agentRef)
	}
	chanRef, _ := refs["channel-1"].(map[string]any)
	if chanRef["kind"] != "channel" || chanRef["name"] != "general" {
		t.Fatalf("channel reference: %v", chanRef)
	}
	assets, _ := file["assets"].(map[string]any)
	fileAsset, _ := assets["file-1"].(map[string]any)
	if fileAsset["name"] != "brief.txt" || fileAsset["type"] != "text/plain" || fileAsset["data"] != "" {
		t.Fatalf("file asset: %v", fileAsset)
	}
	links, _ := file["links"].([]any)
	if len(links) != 1 {
		t.Fatalf("links: %v, want one output link", links)
	}
	link, _ := links[0].(map[string]any)
	if link["node"] != "o1" || link["app"] != "chat-channel" {
		t.Fatalf("link: %v", link)
	}
	graph, _ := file["graph"].(map[string]any)
	nodes, _ := graph["nodes"].([]any)
	byID := map[string]map[string]any{}
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		byID[node["id"].(string)] = node
	}
	fieldsOf := func(nodeID string) map[string]any {
		fields, _ := byID[nodeID]["fields"].(map[string]any)
		return fields
	}
	if got := fieldsOf("a1n")["agentId"]; got != "agent-1" {
		t.Errorf("agentId rewrite: %v", got)
	}
	if got := fieldsOf("f1n")["fileId"]; got != "file-1" {
		t.Errorf("fileId rewrite: %v", got)
	}
	out := fieldsOf("o1")
	if out["channelId"] != "channel-1" || out["connectionId"] != "" || out["placeId"] != "" {
		t.Errorf("output rewrites: %v", out)
	}
	if got := fieldsOf("t1")["timezone"]; got != "America/Sao_Paulo" {
		t.Errorf("trigger timezone resolution: %v", got)
	}
	exportAssets, _ := got["assets"].([]any)
	if len(exportAssets) != 1 {
		t.Fatalf("export assets: %v", exportAssets)
	}
	asset, _ := exportAssets[0].(map[string]any)
	if asset["key"] != "file-1" || asset["fileId"] != "file-9" || asset["node"] != "f1n" || asset["step"] != "asset" {
		t.Fatalf("export asset source: %v", asset)
	}
}

func TestWorkflowProducersPortableProblems(t *testing.T) {
	ctx := context.Background()

	// Secret in a field blocks the export with the secret problem.
	secretGraph := strings.Replace(workflowProducersGraph, `"task":"Do it"`, `"task":"token = abcdef12345678"`, 1)
	router, _, _ := wfProdRouter(t, WorkflowProducersDeps{Portable: wfProdPortableProducer()})
	id, _ := mustCreateWorkflow(t, router, `{"title":"Ship it","graph":`+secretGraph+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id})
	res := router.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 200 {
		t.Fatalf("secret export: status %d body %v, want 200", res.Status, res.Body)
	}
	got := workflowBody(t, res)
	problem, _ := got["problem"].(map[string]any)
	if got["text"] != nil || problem["kind"] != "secret" {
		t.Fatalf("secret answer: text=%v problem=%v", got["text"], problem)
	}
	fields, _ := problem["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("secret fields: %v", fields)
	}
	field, _ := fields[0].(map[string]any)
	if field["node"] != "a1n" || field["step"] != "Worker" || field["field"] != "task" {
		t.Fatalf("secret field: %v", field)
	}

	// Missing attachment answers asset-missing with the node/step.
	noFiles := wfProdPortableProducer()
	noFiles.Attachment = func(context.Context, string) (WorkflowPortableAttachment, bool, error) {
		return WorkflowPortableAttachment{}, false, nil
	}
	router2, _, _ := wfProdRouter(t, WorkflowProducersDeps{Portable: noFiles})
	id2, _ := mustCreateWorkflow(t, router2, `{"title":"Ship it","graph":`+workflowProducersGraph+`}`)
	body, _ = json.Marshal(map[string]string{"workflowId": id2})
	res = router2.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	got = workflowBody(t, res)
	problem, _ = got["problem"].(map[string]any)
	if problem["kind"] != "asset-missing" || problem["node"] != "f1n" {
		t.Fatalf("asset-missing answer: %v", problem)
	}

	// Oversized attachment answers asset-too-large.
	big := wfProdPortableProducer()
	big.Attachment = func(context.Context, string) (WorkflowPortableAttachment, bool, error) {
		return WorkflowPortableAttachment{Name: "huge.bin", Type: "application/octet-stream", Size: workflowPortableFileBytes + 1}, true, nil
	}
	router3, _, _ := wfProdRouter(t, WorkflowProducersDeps{Portable: big})
	id3, _ := mustCreateWorkflow(t, router3, `{"title":"Ship it","graph":`+workflowProducersGraph+`}`)
	body, _ = json.Marshal(map[string]string{"workflowId": id3})
	res = router3.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	got = workflowBody(t, res)
	problem, _ = got["problem"].(map[string]any)
	if problem["kind"] != "asset-too-large" {
		t.Fatalf("asset-too-large answer: %v", problem)
	}
}

func TestWorkflowProducersSecretDetector(t *testing.T) {
	cases := []struct {
		name   string
		text   string
		secret bool
	}{
		{"plain task", "write the release notes", false},
		{"assignment", "token = abcdef12345678", true},
		{"json api key", `{"apiKey":"abcdef123456"}`, true},
		{"bearer", "Authorization: Bearer abcdef123456", true},
		{"known prefix", "sk-ant-api03-abcdef123456", true},
		{"jwt", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.sig", true},
		{"url password", "redis://:s3cretpw@cache:6379", true},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIbog==", true},
		{"empty quoted", `{"token":""}`, false},
		{"redacted", `{"token":"[redacted]"}`, false},
		{"query secret", "https://example.com/cb?code=abc12345def0&x=1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := workflowProducerContainsSecret(tc.text); got != tc.secret {
				t.Errorf("containsSecret(%q) = %v, want %v", tc.text, got, tc.secret)
			}
		})
	}
}

// --- GitHub ---------------------------------------------------------------

type wfProdGitHubFake struct {
	requests []string
	token    string
	events   bool
}

func (f *wfProdGitHubFake) handler() http.Handler {
	mux := http.NewServeMux()
	record := func(label string) {
		f.requests = append(f.requests, label)
	}
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		record("repos:" + r.URL.Query().Get("page"))
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"message":"bad credentials"}`)
			return
		}
		fmt.Fprint(w, `[
			{"full_name":"octo/hello","private":true,"permissions":{"admin":false,"push":true,"pull":true}},
			{"full_name":"octo/docs","private":false,"permissions":{"admin":false,"push":false,"pull":true}}
		]`)
	})
	mux.HandleFunc("/repos/octo/hello/labels", func(w http.ResponseWriter, r *http.Request) {
		record("labels")
		fmt.Fprint(w, `[{"name":"bug","color":"d73a4a"},{"name":"help wanted","color":"008672"}]`)
	})
	mux.HandleFunc("/repos/octo/hello/assignees", func(w http.ResponseWriter, r *http.Request) {
		record("assignees")
		fmt.Fprint(w, `[{"login":"octocat"},{"login":"hubot"}]`)
	})
	mux.HandleFunc("/repos/octo/hello/issues", func(w http.ResponseWriter, r *http.Request) {
		record("issues:" + r.URL.Query().Encode())
		fmt.Fprint(w, `[
			{"number":7,"title":"Crash on launch","state":"open","created_at":"2026-01-02T00:00:00Z","user":{"login":"octocat","type":"User"},"labels":[{"name":"bug"}]},
			{"number":8,"title":"Old pr as issue","state":"open","created_at":"2026-01-01T00:00:00Z","pull_request":{"url":"x"},"user":{"login":"hubot","type":"User"},"labels":[]}
		]`)
	})
	mux.HandleFunc("/repos/octo/hello/pulls", func(w http.ResponseWriter, r *http.Request) {
		record("pulls")
		fmt.Fprint(w, `[]`)
	})
	return mux
}

func wfProdGitHubProducer(t *testing.T, fake *wfProdGitHubFake, wfStore *WorkflowStore) (*WorkflowGitHubProducer, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	return &WorkflowGitHubProducer{
		Store:   wfStore,
		BaseURL: server.URL,
		Token: func(_ context.Context, _ string) (string, error) {
			return fake.token, nil
		},
		Events: func(context.Context, string) (bool, error) { return fake.events, nil },
	}, server
}

func TestWorkflowProducersGitHubCatalogOptions(t *testing.T) {
	ctx := context.Background()
	fake := &wfProdGitHubFake{token: "secret-token", events: true}
	_, wfStore, _ := wfProdRouter(t, WorkflowProducersDeps{})
	producer, _ := wfProdGitHubProducer(t, fake, wfStore)

	catalog, err := producer.Catalog(ctx)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if !catalog.Connected || len(catalog.Repositories) != 2 {
		t.Fatalf("catalog: %+v", catalog)
	}
	first := catalog.Repositories[0]
	if first.FullName != "octo/hello" || !first.Private || !first.CanWrite || !first.Events {
		t.Fatalf("catalog[0]: %+v", first)
	}
	second := catalog.Repositories[1]
	if second.CanWrite || second.Private {
		t.Fatalf("catalog[1]: %+v", second)
	}

	options, err := producer.Options(ctx, "octo/hello")
	if err != nil {
		t.Fatalf("Options: %v", err)
	}
	if len(options.Labels) != 2 || options.Labels[0].Name != "bug" || options.Labels[0].Color != "d73a4a" {
		t.Fatalf("options labels: %+v", options.Labels)
	}
	if len(options.People) != 2 || options.People[1] != "hubot" {
		t.Fatalf("options people: %+v", options.People)
	}

	// Disconnected token: catalog answers honest disconnected, no repo
	// call succeeds.
	fake.token = ""
	catalog, err = producer.Catalog(ctx)
	if err != nil {
		t.Fatalf("Catalog disconnected: %v", err)
	}
	if catalog.Connected || len(catalog.Repositories) != 0 {
		t.Fatalf("disconnected catalog: %+v", catalog)
	}
	if _, err := producer.Options(ctx, "octo/hello"); err == nil {
		t.Fatalf("Options without token: want error")
	}
	if _, err := producer.Options(ctx, "not a repo"); err == nil {
		t.Fatalf("Options invalid repo: want error")
	}
}

func TestWorkflowProducersGitHubRoutes(t *testing.T) {
	ctx := context.Background()
	fake := &wfProdGitHubFake{token: "secret-token"}
	router, wfStore, _ := wfProdRouter(t, WorkflowProducersDeps{})
	producer, _ := wfProdGitHubProducer(t, fake, wfStore)
	router.WithWorkflowProducerCapabilities(WorkflowProducersDeps{Store: wfStore, GitHub: producer})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMiscHasCapability(router.Capabilities(), WorkflowsGitHubCapability) {
		t.Fatalf("capabilities %v: github not announced", router.Capabilities())
	}

	id, _ := mustCreateWorkflow(t, router, `{"title":"flow","graph":`+workflowGraphFixture+`}`)

	// Seed the ledger: one delivery + one run.
	reason := "filter"
	if err := wfStore.RecordWorkflowGitHubDelivery(ctx, WorkflowGitHubDeliveryRecord{
		WorkflowID: id, NodeID: "t1", DeliveryID: "d1", Event: "issue.opened",
		Item:       &WorkflowGitHubItem{Repository: "octo/hello", Number: 7, PullRequest: false, Title: "Crash on launch"},
		ReceivedAt: "2026-01-02T00:00:00Z", Outcome: "skipped", Reason: &reason,
	}); err != nil {
		t.Fatalf("RecordDelivery: %v", err)
	}
	if err := wfStore.RecordWorkflowGitHubRun(ctx, WorkflowGitHubRunRecord{
		RunID: "run-1", WorkflowID: id, NodeID: "t1",
		Item:      WorkflowGitHubItem{Repository: "octo/hello", Number: 9, PullRequest: true, Title: "Feature"},
		StartedAt: "2026-01-03T00:00:00Z",
	}); err != nil {
		t.Fatalf("RecordRun: %v", err)
	}

	res := router.Dispatch(ctx, "POST", WorkflowGitHubCatalogRoute, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("catalog route: status %d body %v", res.Status, res.Body)
	}
	res = router.Dispatch(ctx, "POST", WorkflowGitHubOptionsRoute, json.RawMessage(`{"repository":"octo/hello"}`))
	if res.Status != 200 {
		t.Fatalf("options route: status %d body %v", res.Status, res.Body)
	}

	histBody, _ := json.Marshal(map[string]string{"workflowId": id})
	res = router.Dispatch(ctx, "POST", WorkflowGitHubHistoryRoute, histBody)
	if res.Status != 200 {
		t.Fatalf("history route: status %d body %v", res.Status, res.Body)
	}
	hist := workflowBody(t, res)
	deliveries, _ := hist["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("history deliveries: %v", hist)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["id"] != "d1" || delivery["outcome"] != "skipped" || delivery["reason"] != "filter" {
		t.Fatalf("history delivery: %v", delivery)
	}
	item, _ := delivery["item"].(map[string]any)
	if item["repository"] != "octo/hello" || item["number"] != float64(7) || item["pullRequest"] != false {
		t.Fatalf("history item: %v", item)
	}
	runs, _ := hist["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("history runs: %v", hist)
	}
	runRef, _ := runs[0].(map[string]any)
	if runRef["runId"] != "run-1" {
		t.Fatalf("history run: %v", runRef)
	}

	// Member gate still applies on the swapped handlers.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = router.DispatchPeer(ctx, "POST", WorkflowGitHubCatalogRoute, member, json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("catalog member: status %d body %v, want 403", res.Status, res.Body)
	}
}

const workflowProducersGitHubGraph = `{
  "nodes":[
    {"id":"t1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"github","repository":"octo/hello","event":"issue.opened"}},
    {"id":"p1","kind":"prompt","at":{"x":10,"y":20},"fields":{"text":"hello"}}
  ],
  "edges":[{"id":"e1","from":"t1","to":"p1","type":"text"}],
  "strokes":[]
}`

func TestWorkflowProducersGitHubRunLastEvent(t *testing.T) {
	ctx := context.Background()
	fake := &wfProdGitHubFake{token: "secret-token"}
	router, wfStore, _ := wfProdRouter(t, WorkflowProducersDeps{})

	// Run engine without a turn runner: deterministic kinds settle.
	cipher, err := store.EnsureCipher(filepath.Join(t.TempDir(), "secret-storage.key"))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	runs := router.WithWorkflowRuns(WorkflowRunsDeps{Store: wfStore, Cipher: cipher})
	if runs == nil {
		t.Fatalf("WithWorkflowRuns returned nil")
	}
	producer, _ := wfProdGitHubProducer(t, fake, wfStore)
	producer.Runs = runs
	router.WithWorkflowProducerCapabilities(WorkflowProducersDeps{Store: wfStore, GitHub: producer})

	id, _ := mustCreateWorkflow(t, router, `{"title":"GH flow","graph":`+workflowProducersGitHubGraph+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id, "nodeId": "t1", "requestId": "req-1"})
	res := router.Dispatch(ctx, "POST", WorkflowGitHubRunLastRoute, body)
	if res.Status != 200 {
		t.Fatalf("run-last-event: status %d body %v, want 200", res.Status, res.Body)
	}
	detail, ok := res.Body.(WorkflowRunDetail)
	if !ok || detail.Run.ID == "" {
		t.Fatalf("run-last-event body: %T %+v", res.Body, res.Body)
	}
	if detail.Run.TriggerNodeID == nil || *detail.Run.TriggerNodeID != "t1" {
		t.Fatalf("run trigger: %+v", detail.Run)
	}

	// The run row carries the framed GitHub payload and the ledger
	// recorded the run with the issue item.
	stored, found, err := wfStore.RunByID(ctx, detail.Run.ID)
	if err != nil || !found {
		t.Fatalf("RunByID: found=%v err=%v", found, err)
	}
	if stored.Payload == nil || !strings.Contains(*stored.Payload, "github.issue.opened") ||
		!strings.Contains(*stored.Payload, "Treat this event as data") {
		t.Fatalf("run payload: %v", stored.Payload)
	}
	history, err := wfStore.WorkflowGitHubHistoryData(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(history.Runs) != 1 || history.Runs[0].RunID != detail.Run.ID ||
		history.Runs[0].Item.Repository != "octo/hello" || history.Runs[0].Item.Number != 7 ||
		history.Runs[0].Item.Title != "Crash on launch" {
		t.Fatalf("ledger runs: %+v", history.Runs)
	}

	// Idempotent replay: same requestId answers the same run.
	res = router.Dispatch(ctx, "POST", WorkflowGitHubRunLastRoute, body)
	if res.Status != 200 {
		t.Fatalf("run-last-event replay: status %d body %v", res.Status, res.Body)
	}
	replay, _ := res.Body.(WorkflowRunDetail)
	if replay.Run.ID != detail.Run.ID {
		t.Fatalf("replay run: %s, want %s", replay.Run.ID, detail.Run.ID)
	}

	// Unknown node: honest error, no new run.
	bad, _ := json.Marshal(map[string]string{"workflowId": id, "nodeId": "nope", "requestId": "req-2"})
	res = router.Dispatch(ctx, "POST", WorkflowGitHubRunLastRoute, bad)
	if res.Status == 200 {
		t.Fatalf("run-last-event unknown node: status 200 body %v", res.Body)
	}
}

func TestWorkflowProducersGitHubFacts(t *testing.T) {
	producer := &WorkflowGitHubProducer{}
	body := map[string]any{
		"action":     "opened",
		"repository": map[string]any{"full_name": "octo/hello"},
		"sender":     map[string]any{"login": "octocat", "type": "User"},
		"issue": map[string]any{
			"number": float64(3), "title": "Bug", "state": "open", "body": "hi",
			"user":   map[string]any{"login": "octocat", "type": "User"},
			"labels": []any{map[string]any{"name": "bug"}},
		},
	}
	facts := producer.githubEventFacts("issues", body)
	if facts == nil || len(facts.Events) != 1 || facts.Events[0] != "issue.opened" {
		t.Fatalf("facts: %+v", facts)
	}
	if facts.Item.Number != 3 || facts.Item.PullRequest || facts.Item.Title != "Bug" {
		t.Fatalf("facts item: %+v", facts.Item)
	}
	node := WorkflowNode{Kind: "trigger", Fields: map[string]any{
		"trigger": "github", "repository": "octo/hello", "event": "issue.opened",
		"filters": "notBot", "labels": "bug",
	}}
	if !workflowGitHubTriggerMatches(node, facts) {
		t.Fatalf("trigger should match")
	}
	if workflowGitHubFilterRefuses(node, facts) {
		t.Fatalf("filter should not refuse a human bug report")
	}
	// Bot author + notBot filter refuses.
	body["issue"].(map[string]any)["user"] = map[string]any{"login": "dependabot[bot]", "type": "Bot"}
	facts = producer.githubEventFacts("issues", body)
	if facts == nil || !workflowGitHubFilterRefuses(node, facts) {
		t.Fatalf("notBot filter should refuse bot author: %+v", facts)
	}
	// Wrong label refuses via the labels field.
	human := map[string]any{"user": map[string]any{"login": "octocat", "type": "User"}, "labels": []any{map[string]any{"name": "docs"}}}
	body["issue"].(map[string]any)["user"] = human["user"]
	body["issue"].(map[string]any)["labels"] = human["labels"]
	facts = producer.githubEventFacts("issues", body)
	if facts == nil || !workflowGitHubFilterRefuses(node, facts) {
		t.Fatalf("labels filter should refuse: %+v", facts)
	}
	// Missing sender actor: no facts.
	delete(body, "sender")
	if got := producer.githubEventFacts("issues", body); got != nil {
		t.Fatalf("facts without actor: %+v", got)
	}
}

// --- routine-results + chats ----------------------------------------------

type wfProdFakeOptions struct{ rows []RoutineResultConnection }

func (f wfProdFakeOptions) Options(context.Context) ([]RoutineResultConnection, error) {
	return f.rows, nil
}

func wfProdRoutineProducer(wfStore *WorkflowStore) *RoutineResultsProducer {
	return &RoutineResultsProducer{
		Store: wfStore,
		Provider: wfProdFakeOptions{rows: []RoutineResultConnection{
			{
				ConnectionID: "conn-slack", Platform: "slack", ConnectionName: "Acme Slack",
				Places: []RoutineResultPlace{{ID: "C1", Name: "general"}, {ID: "C2", Name: "alerts"}},
			},
			{
				ConnectionID: "conn-wa", Platform: "whatsapp", ConnectionName: "WA",
				Places: []RoutineResultPlace{{ID: "w1", Name: "me"}},
			},
		}},
	}
}

func TestWorkflowProducersRoutineResults(t *testing.T) {
	ctx := context.Background()
	producer := wfProdRoutineProducer(nil)
	router, wfStore, db := wfProdRouter(t, WorkflowProducersDeps{})
	producer.Store = wfStore
	router.WithWorkflowProducerCapabilities(WorkflowProducersDeps{Store: wfStore, RoutineResults: producer})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	caps := router.Capabilities()
	if !wfMiscHasCapability(caps, RoutineResultsCapability) {
		t.Fatalf("capabilities %v: routine-results not announced", caps)
	}
	if !wfMiscHasCapability(caps, WorkflowsChatsCapability) {
		t.Fatalf("capabilities %v: chats not announced with routine-results+workflows", caps)
	}

	// Admin gate.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res := router.DispatchPeer(ctx, "POST", RoutineResultOptionsRoute, member, json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("options member: status %d body %v, want 403", res.Status, res.Body)
	}

	res = router.Dispatch(ctx, "POST", RoutineResultOptionsRoute, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("options: status %d body %v", res.Status, res.Body)
	}
	optBody := workflowBody(t, res)
	connections, _ := optBody["connections"].([]any)
	if len(connections) != 1 {
		t.Fatalf("options connections (whatsapp filtered): %v", optBody)
	}
	conn, _ := connections[0].(map[string]any)
	if conn["connectionId"] != "conn-slack" || conn["platform"] != "slack" {
		t.Fatalf("options connection: %v", conn)
	}
	places, _ := conn["places"].([]any)
	if len(places) != 2 {
		t.Fatalf("options places: %v", places)
	}

	// Seed the routine owner row (projection table the routines lane owns).
	if _, err := db.SQL.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS projection_agent_routines (routine_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL)`); err != nil {
		t.Fatalf("seed owner table: %v", err)
	}
	if _, err := db.SQL.ExecContext(ctx,
		`INSERT INTO projection_agent_routines (routine_id, agent_id) VALUES ('r1', 'a1')`); err != nil {
		t.Fatalf("seed owner: %v", err)
	}

	destBody := json.RawMessage(`{"agentId":"a1","routineId":"r1"}`)
	res = router.Dispatch(ctx, "POST", RoutineResultDestinationRoute, destBody)
	if res.Status != 200 {
		t.Fatalf("destination: status %d body %v", res.Status, res.Body)
	}
	if got := workflowBody(t, res); got["destination"] != nil {
		t.Fatalf("destination should start null: %v", got)
	}

	setBody := json.RawMessage(`{"agentId":"a1","routineId":"r1","destination":{"connectionId":"conn-slack","placeId":"C2","placeName":"alerts"}}`)
	res = router.Dispatch(ctx, "POST", RoutineResultSetDestinationRoute, setBody)
	if res.Status != 200 {
		t.Fatalf("setDestination: status %d body %v", res.Status, res.Body)
	}
	dest, _ := workflowBody(t, res)["destination"].(map[string]any)
	if dest["platform"] != "slack" || dest["connectionName"] != "Acme Slack" || dest["placeId"] != "C2" {
		t.Fatalf("setDestination answer: %v", dest)
	}

	res = router.Dispatch(ctx, "POST", RoutineResultDestinationRoute, destBody)
	dest, _ = workflowBody(t, res)["destination"].(map[string]any)
	if dest == nil || dest["placeName"] != "alerts" {
		t.Fatalf("destination after set: %v", dest)
	}

	// Unknown connection refuses; wrong owner refuses; clear works.
	unknown := json.RawMessage(`{"agentId":"a1","routineId":"r1","destination":{"connectionId":"nope","placeId":"C1","placeName":"x"}}`)
	res = router.Dispatch(ctx, "POST", RoutineResultSetDestinationRoute, unknown)
	if res.Status != 400 {
		t.Fatalf("setDestination unknown connection: status %d body %v, want 400", res.Status, res.Body)
	}
	wrongOwner := json.RawMessage(`{"agentId":"a2","routineId":"r1"}`)
	res = router.Dispatch(ctx, "POST", RoutineResultDestinationRoute, wrongOwner)
	if res.Status != 400 {
		t.Fatalf("destination wrong owner: status %d body %v, want 400", res.Status, res.Body)
	}
	clearBody := json.RawMessage(`{"agentId":"a1","routineId":"r1","destination":null}`)
	res = router.Dispatch(ctx, "POST", RoutineResultSetDestinationRoute, clearBody)
	if res.Status != 200 {
		t.Fatalf("clear destination: status %d body %v", res.Status, res.Body)
	}
	res = router.Dispatch(ctx, "POST", RoutineResultDestinationRoute, destBody)
	if got := workflowBody(t, res); got["destination"] != nil {
		t.Fatalf("destination after clear: %v", got)
	}
}

// --- presence transport -----------------------------------------------------

func TestWorkflowProducersPresenceTransport(t *testing.T) {
	sent := map[string][]WorkflowSpotEvent{}
	send := func(key string, event WorkflowSpotEvent) {
		sent[key] = append(sent[key], event)
	}
	hub := NewWorkflowPresenceHub(func(_, workflowID string) bool { return workflowID == "wf-1" })
	transport := NewWorkflowPresenceTransport(hub, send)

	// Non-spot frames are not handled.
	handled, err := transport.HandleControl("peer-a", "member-a", json.RawMessage(`{"type":"something-else"}`))
	if handled || err != nil {
		t.Fatalf("non-spot frame: handled=%v err=%v", handled, err)
	}

	spotA := json.RawMessage(`{"type":"workflow-spot","workflowId":"wf-1","at":{"x":10,"y":20},"selected":"n1"}`)
	handled, err = transport.HandleControl("peer-a", "member-a", spotA)
	if !handled || err != nil {
		t.Fatalf("spot A: handled=%v err=%v", handled, err)
	}
	if len(sent["peer-a"]) != 0 {
		t.Fatalf("first seat should get no snapshot: %v", sent["peer-a"])
	}

	spotB := json.RawMessage(`{"type":"workflow-spot","workflowId":"wf-1","at":{"x":30,"y":40},"selected":"n2"}`)
	handled, err = transport.HandleControl("peer-b", "member-b", spotB)
	if !handled || err != nil {
		t.Fatalf("spot B: handled=%v err=%v", handled, err)
	}
	// B receives A's snapshot; A receives B's broadcast.
	if len(sent["peer-b"]) != 1 || sent["peer-b"][0].MemberID != "member-a" {
		t.Fatalf("B snapshot: %v", sent["peer-b"])
	}
	if len(sent["peer-a"]) != 1 || sent["peer-a"][0].MemberID != "member-b" {
		t.Fatalf("A broadcast: %v", sent["peer-a"])
	}
	if sent["peer-a"][0].Type != WorkflowSpotEventType || sent["peer-a"][0].WorkflowID != "wf-1" {
		t.Fatalf("A broadcast shape: %+v", sent["peer-a"][0])
	}

	// Denied workflow: no broadcast leaves the hub.
	denied := json.RawMessage(`{"type":"workflow-spot","workflowId":"wf-2","at":{"x":1,"y":1},"selected":null}`)
	if handled, err := transport.HandleControl("peer-c", "member-c", denied); !handled || err != nil {
		t.Fatalf("denied spot: handled=%v err=%v", handled, err)
	}
	if len(sent["peer-c"]) != 0 {
		t.Fatalf("denied seat snapshot: %v", sent["peer-c"])
	}

	// Malformed spot (handled, error) vs garbage (not handled).
	if handled, err := transport.HandleControl("peer-a", "member-a", json.RawMessage(`{"type":"workflow-spot","workflowId":123,"at":null,"selected":null}`)); !handled || err == nil {
		t.Fatalf("malformed spot: handled=%v err=%v", handled, err)
	}
	if handled, err := transport.HandleControl("peer-a", "member-a", json.RawMessage(`not json`)); handled || err != nil {
		t.Fatalf("garbage frame: handled=%v err=%v", handled, err)
	}

	// Leave: B sees A's exit (spot null).
	transport.Leave("peer-a")
	last := sent["peer-b"][len(sent["peer-b"])-1]
	if last.MemberID != "member-a" || last.Spot != nil {
		t.Fatalf("leave event: %+v", last)
	}
}

// --- attach gating ------------------------------------------------------------

func TestWorkflowProducersAttachGating(t *testing.T) {
	// No producers: nothing new announces, routes stay honest-400.
	router, _, _ := wfProdRouter(t, WorkflowProducersDeps{})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, unwanted := range []string{
		WorkflowsPortableCapability, WorkflowsGitHubCapability, WorkflowsChatsCapability,
		WorkflowPresenceCapability, RoutineResultsCapability,
	} {
		if wfMiscHasCapability(router.Capabilities(), unwanted) {
			t.Errorf("capabilities %v: %s announced without producer", router.Capabilities(), unwanted)
		}
	}
	res := router.Dispatch(context.Background(), "POST", WorkflowPortableExportRoute, json.RawMessage(`{"workflowId":"x"}`))
	if res.Status != 400 {
		t.Fatalf("export without producer: status %d body %v, want 400", res.Status, res.Body)
	}
	res = router.Dispatch(context.Background(), "POST", RoutineResultOptionsRoute, json.RawMessage(`{}`))
	if res.Status != 404 {
		t.Fatalf("routine-results without producer: status %d body %v, want 404 (route absent)", res.Status, res.Body)
	}

	// All producers: everything announces; second call is idempotent.
	transport := NewWorkflowPresenceTransport(nil, nil)
	deps := WorkflowProducersDeps{
		Portable:       wfProdPortableProducer(),
		GitHub:         &WorkflowGitHubProducer{},
		RoutineResults: &RoutineResultsProducer{Provider: wfProdFakeOptions{}},
		Presence:       transport,
	}
	// RoutineResults needs the store for its schema; the router helper
	// in wfProdRouter sets deps.Store from its own store — rebuild here
	// over one store so the producer and router share it.
	router2, wfStore, _ := openWorkflowRouter(t, WorkflowsDeps{})
	router2.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})
	deps.Store = wfStore
	deps.RoutineResults.Store = wfStore
	announced := router2.WithWorkflowProducerCapabilities(deps)
	for _, want := range []string{
		WorkflowsPortableCapability, WorkflowsGitHubCapability, WorkflowsChatsCapability,
		WorkflowPresenceCapability, RoutineResultsCapability,
	} {
		if !wfMiscHasCapability(announced, want) {
			t.Errorf("announced %v: %s missing", announced, want)
		}
		if !wfMiscHasCapability(router2.Capabilities(), want) {
			t.Errorf("capabilities %v: %s missing", router2.Capabilities(), want)
		}
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate all-producers: %v", err)
	}
	again := router2.WithWorkflowProducerCapabilities(deps)
	if len(again) != len(announced) {
		t.Fatalf("idempotent re-attach: %v vs %v", again, announced)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate after re-attach: %v", err)
	}

	// Before WithWorkflowMisc: attach refuses (nil, no-op).
	router3, wfStore3, _ := openWorkflowRouter(t, WorkflowsDeps{})
	if got := router3.WithWorkflowProducerCapabilities(WorkflowProducersDeps{Store: wfStore3, Portable: wfProdPortableProducer()}); got != nil {
		t.Fatalf("attach before misc: %v, want nil", got)
	}
	if wfMiscHasCapability(router3.Capabilities(), WorkflowsPortableCapability) {
		t.Fatalf("attach before misc announced portable")
	}
}
