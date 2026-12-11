package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func encodeBody(t *testing.T, body any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(raw)
}

func errorCode(t *testing.T, result Result) string {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v", err)
	}
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode error body %s: %v", raw, err)
	}
	return decoded.Error.Code
}

func TestDispatchUnknownRouteIs404(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	result := router.Dispatch(context.Background(), "GET", "/v1/nope", nil)
	if result.Status != 404 || errorCode(t, result) != "not_found" {
		t.Fatalf("unknown route: got status %d body %v, want 404 not_found", result.Status, result.Body)
	}
}

func TestDispatchWrongMethodIs405(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	result := router.Dispatch(context.Background(), "POST", "/v1/agents", nil)
	if result.Status != 405 || errorCode(t, result) != "method_not_allowed" {
		t.Fatalf("wrong method: got status %d body %v, want 405 method_not_allowed", result.Status, result.Body)
	}
}

func TestDispatchKnownUnservedRouteIs400(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{
		"/v1/agent-tasks/start",
		"/v1/agent-tasks/send",
		"/v1/agent-tasks/stop",
		"/v1/agent-thread-queue/list",
		"/v1/agent-thread-queue/reorder",
		"/v1/agent-active-queues/list",
		"/v1/agent-tasks/from-queued-message",
		"/v1/agent-threads/start-with-files",
		"/v1/agent-threads/send-with-files",
		"/v1/admin/agents/session-settings",
		"/v1/admin/agents/session-settings/set",
		"/v1/admin/agents/session-settings/reset",
		// Live voice (Codex) — out of scope (84d22ff); declared so the
		// host answers the Bun flag-off 400 instead of 404.
		"/v1/live-voice/start",
		"/v1/live-voice/stop",
		"/v1/admin/providers/accounts/live-voice/update",
	} {
		result := router.Dispatch(context.Background(), "POST", path, json.RawMessage(`{"agentId":"a1"}`))
		if result.Status != 400 || errorCode(t, result) != "unsupported" {
			t.Fatalf("%s: got status %d body %v, want 400 unsupported", path, result.Status, result.Body)
		}
	}
	result := router.Dispatch(context.Background(), "GET", "/v1/admin/providers/accounts/live-voice", nil)
	if result.Status != 400 || errorCode(t, result) != "unsupported" {
		t.Fatalf("GET /v1/admin/providers/accounts/live-voice: got status %d body %v, want 400 unsupported", result.Status, result.Body)
	}
	// The routines REST routes are baseline (no capability): also 400.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/agents/a1/routines"},
		{"POST", "/v1/agents/a1/routines"},
		{"PATCH", "/v1/agents/a1/routines/r1"},
		{"DELETE", "/v1/agents/a1/routines/r1"},
		{"POST", "/v1/agents/a1/routines/r1/test"},
		{"GET", "/v1/agents/a1/routines/r1/runs"},
	} {
		result := router.Dispatch(context.Background(), tc.method, tc.path, json.RawMessage(`{}`))
		if result.Status != 400 || errorCode(t, result) != "unsupported" {
			t.Fatalf("%s %s: got status %d body %v, want 400 unsupported", tc.method, tc.path, result.Status, result.Body)
		}
	}
}

func TestAgentsListReturnsBotValues(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	store.addAgent("a2", `{"id":"a2","name":"Helper"}`)
	router := NewRouter(store, "test")

	result := router.Dispatch(context.Background(), "GET", "/v1/agents", nil)
	if result.Status != 200 {
		t.Fatalf("list agents: status %d, want 200", result.Status)
	}
	raw := encodeBody(t, result.Body)
	if !strings.Contains(raw, `"name":"Rodin"`) || !strings.Contains(raw, `"name":"Helper"`) {
		t.Fatalf("list agents: body %s, want both bot values", raw)
	}
}

func TestAgentsListEmptyIsArrayNotNull(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	result := router.Dispatch(context.Background(), "GET", "/v1/agents", nil)
	if result.Status != 200 {
		t.Fatalf("empty list: status %d, want 200", result.Status)
	}
	if got := encodeBody(t, result.Body); got != "[]" {
		t.Fatalf("empty list: body %s, want []", got)
	}
}

func TestAgentReadFoundAndNotFound(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	router := NewRouter(store, "test")

	found := router.Dispatch(context.Background(), "GET", "/v1/agents/a1", nil)
	if found.Status != 200 {
		t.Fatalf("read found: status %d, want 200", found.Status)
	}
	if got := encodeBody(t, found.Body); !strings.Contains(got, `"name":"Rodin"`) {
		t.Fatalf("read found: body %s, want the bot value", got)
	}

	missing := router.Dispatch(context.Background(), "GET", "/v1/agents/nope", nil)
	if missing.Status != 404 || errorCode(t, missing) != "agent_not_found" {
		t.Fatalf("read missing: status %d body %v, want 404 agent_not_found", missing.Status, missing.Body)
	}
}

func TestTasksListShape(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	title := "Do the thing"
	outcome := "completed"
	store.tasks["a1"] = []Task{{
		ID: "t1", AgentID: "a1", ThreadID: "th1", Origin: "user",
		Title: title, State: "closed", Outcome: &outcome,
		QueuedMessages: []any{}, CreatedAt: "2026-12-08T00:00:00Z",
		UpdatedAt: "2026-12-08T00:01:00Z",
	}}
	router := NewRouter(store, "test")

	result := router.Dispatch(context.Background(), "POST", "/v1/agent-tasks/list", json.RawMessage(`{"agentId":"a1"}`))
	if result.Status != 200 {
		t.Fatalf("tasks list: status %d body %v, want 200", result.Status, result.Body)
	}
	var decoded struct {
		AgentID string `json:"agentId"`
		Tasks   []Task `json:"tasks"`
		Limit   int    `json:"limit"`
	}
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.AgentID != "a1" || decoded.Limit != DefaultHostAgentTaskLimit || len(decoded.Tasks) != 1 {
		t.Fatalf("tasks list: decoded %+v, want 1 task, limit %d", decoded, DefaultHostAgentTaskLimit)
	}
	if decoded.Tasks[0].ID != "t1" || decoded.Tasks[0].Title != title || decoded.Tasks[0].State != "closed" {
		t.Fatalf("tasks list: task %+v, want id t1 title %q state closed", decoded.Tasks[0], title)
	}
}

func TestTasksListUnknownAgentIs404(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	result := router.Dispatch(context.Background(), "POST", "/v1/agent-tasks/list", json.RawMessage(`{"agentId":"nope"}`))
	if result.Status != 404 || errorCode(t, result) != "agent_not_found" {
		t.Fatalf("tasks list unknown agent: status %d body %v, want 404 agent_not_found", result.Status, result.Body)
	}
}

func TestTasksListBodyValidation(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, body := range []string{
		`{}`,
		`{"agentId":"a1","extra":1}`,
		`{"agentId":42}`,
		`not json`,
		`{"agentId":""}`,
		`{"agentId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
	} {
		result := router.Dispatch(context.Background(), "POST", "/v1/agent-tasks/list", json.RawMessage(body))
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Fatalf("body %s: status %d body %v, want 400 invalid_request", body, result.Status, result.Body)
		}
	}
}

func TestValidatePassesOnRealRouter(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate on the real router: %v", err)
	}
}

func TestGuardFailsWhenAnnouncedCapabilityLacksHandler(t *testing.T) {
	// A registry that claims agent-tasks-v1 while only `list` is served
	// must fail validation: this is the guard proving an announced
	// capability cannot outrun its handlers.
	router := &Router{
		version: "test",
		routes:  routes(newFakeStore()),
		defs: []CapabilityDef{{
			Name:      "agent-tasks-v1",
			Announced: true,
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-tasks/list"},
				{Method: "POST", Path: "/v1/agent-tasks/read"},
				{Method: "POST", Path: "/v1/agent-tasks/start"},
				{Method: "POST", Path: "/v1/agent-tasks/send"},
				{Method: "POST", Path: "/v1/agent-tasks/stop"},
				{Method: "POST", Path: "/v1/agent-tasks/close"},
				{Method: "POST", Path: "/v1/agent-tasks/reopen"},
			},
		}},
	}
	err := router.Validate()
	if err == nil {
		t.Fatal("Validate on a broken registry: got nil, want an error naming agent-tasks-v1")
	}
	if !strings.Contains(err.Error(), "agent-tasks-v1") {
		t.Fatalf("Validate error %v, want it to name agent-tasks-v1", err)
	}
	if got := router.Capabilities(); len(got) != 0 {
		t.Fatalf("Capabilities on a broken registry: %v, want none announced", got)
	}
}

func TestCompatibilityAnnouncesServedCapabilities(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	compat := router.Compatibility()
	caps, ok := compat["capabilities"].([]string)
	if !ok {
		t.Fatalf("compatibility capabilities: %T, want []string", compat["capabilities"])
	}
	want := []string{
		"capability-baseline-v1",
		"long-capability-lists-v1",
		"agent-threads-v1",
		"agent-thread-reads-v1",
		"agent-thread-unread-v1",
		"agent-thread-pages-v1",
		"thread-message-search-v1",
		"message-pins-v1",
	}
	// V10 encoding: baseline capabilities are implied by omission, so
	// `capabilities` holds only the non-baseline served entries plus
	// long-capability-lists-v1. Expanding (baseline − absent) ∪
	// capabilities must reconstruct exactly the served set — that is
	// what the phone does, under hard 256-entry limits per list.
	absent, ok := compat["absent"].([]string)
	if !ok {
		t.Fatalf("compatibility absent: %T, want []string", compat["absent"])
	}
	if len(caps) > 256 || len(absent) > 256 {
		t.Fatalf("encoded lists exceed phone limits: caps=%d absent=%d", len(caps), len(absent))
	}
	absentSet := map[string]bool{}
	for _, name := range absent {
		absentSet[name] = true
	}
	expanded := map[string]bool{}
	for _, name := range protocolV10BaselineCapabilities {
		if !absentSet[name] {
			expanded[name] = true
		}
	}
	for _, name := range caps {
		expanded[name] = true
	}
	for _, name := range want {
		if !expanded[name] {
			t.Fatalf("expanded compatibility missing served %q (caps=%v)", name, caps)
		}
	}
	if len(expanded) != len(want) {
		t.Fatalf("expanded compatibility = %d entries, want the %d served", len(expanded), len(want))
	}
	// agent-tasks-v1 stays unannounced and, being baseline, lands in absent.
	if expanded["agent-tasks-v1"] {
		t.Fatal("agent-tasks-v1 must not be announced while start/send/stop lack a producer")
	}
	protocol, ok := compat["protocol"].(map[string]any)
	if !ok || protocol["minimum"] != 9 || protocol["maximum"] != 10 {
		t.Fatalf("compatibility protocol: %v, want {minimum:9, maximum:10}", compat["protocol"])
	}
	// The two permanently-unservable baseline markers are absent.
	if !absentSet["mac-apps-limit-v1"] || !absentSet["workspace-only-process-limit-v1"] {
		t.Fatalf("compatibility absent must contain mac-apps-limit-v1 and workspace-only-process-limit-v1")
	}
}

func TestTruncateUTF16CountsCodeUnits(t *testing.T) {
	// "a" + 😀 (U+1F600, 2 UTF-16 units) + "b": 4 units. Cutting to 3
	// must keep "a😀" (3 units) and never leave a lone surrogate.
	if got := truncateUTF16("a\U0001F600b", 3); got != "a\U0001F600" {
		t.Fatalf("truncate to 3 units: %q, want %q", got, "a\U0001F600")
	}
	// Cutting to 2 units would split the emoji: the lone high surrogate
	// is dropped, leaving "a".
	if got := truncateUTF16("a\U0001F600b", 2); got != "a" {
		t.Fatalf("truncate to 2 units: %q, want %q", got, "a")
	}
	if got := truncateUTF16("abc", 10); got != "abc" {
		t.Fatalf("truncate longer than input: %q, want abc", got)
	}
	if got := truncateUTF16("abc", 0); got != "" {
		t.Fatalf("truncate to 0: %q, want empty", got)
	}
}

func TestMatchSegments(t *testing.T) {
	params, ok := matchSegments("/v1/agents/{id}", "/v1/agents/a1")
	if !ok || params["id"] != "a1" {
		t.Fatalf("dynamic segment: params %v ok %v, want id=a1", params, ok)
	}
	if _, ok := matchSegments("/v1/agents/{id}", "/v1/agents"); ok {
		t.Fatal("segment count mismatch must not match")
	}
	if _, ok := matchSegments("/v1/agents/{id}", "/v1/tasks/a1"); ok {
		t.Fatal("literal mismatch must not match")
	}
}
