package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeACP is a stub SessionSettingsACP: a canned configOptions list; a
// successful SetConfigOption records the call and (unless noRefresh)
// refreshes the option's currentValue, mirroring the real client's
// reply-driven refresh.
type fakeACP struct {
	options   []any
	applied   []appliedSetting
	applyErr  error
	noRefresh bool
}

type appliedSetting struct {
	id    string
	value any
	cwd   string
}

func (f *fakeACP) ConfigOptions() any { return f.options }

func (f *fakeACP) SetConfigOption(ctx context.Context, configID string, value any, cwd string) (json.RawMessage, error) {
	if f.applyErr != nil {
		return nil, f.applyErr
	}
	f.applied = append(f.applied, appliedSetting{configID, value, cwd})
	if !f.noRefresh {
		for _, raw := range f.options {
			option, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if id, _ := option["id"].(string); id == configID {
				option["currentValue"] = value
			}
		}
	}
	return json.RawMessage(`{}`), nil
}

// testSessionOptions is a canned configOptions list: a boolean, a select,
// and a model select (filtered out of the snapshot by
// SessionSettingsSnapshot, like the real client).
func testSessionOptions() []any {
	return []any{
		map[string]any{"id": "verbose", "name": "Verbose", "type": "boolean", "currentValue": false},
		map[string]any{"id": "theme", "name": "Theme", "type": "select", "currentValue": "dark", "options": []any{
			map[string]any{"value": "dark", "name": "Dark"},
			map[string]any{"value": "light", "name": "Light"},
		}},
		map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "m1", "options": []any{
			map[string]any{"value": "m1", "name": "M1"},
			map[string]any{"value": "m2", "name": "M2"},
		}},
	}
}

func newTestSessionSettings(t *testing.T, acp *fakeACP) (*SessionSettings, *fakeStore, string) {
	t.Helper()
	dir := t.TempDir()
	store := newFakeStore()
	store.addAgent("agent-1", `{"id":"agent-1","model":"opencode/test","threadId":"t1"}`)
	return &SessionSettings{ACP: acp, Store: store, Dir: dir, Cwd: "/work"}, store, dir
}

func bodyOptions(t *testing.T, body map[string]any) []any {
	t.Helper()
	options, ok := body["options"].([]any)
	if !ok {
		t.Fatalf("options is not a list: %T", body["options"])
	}
	return options
}

func bodyOverrides(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	overrides, ok := body["overrides"].(map[string]any)
	if !ok {
		t.Fatalf("overrides is not an object: %T", body["overrides"])
	}
	return overrides
}

func optionIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	ids := []string{}
	for _, raw := range bodyOptions(t, body) {
		option, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("option is not an object: %T", raw)
		}
		id, _ := option["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestSessionSettingsReadNoSession(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{})
	body, err := s.read(context.Background(), "agent-1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if body["agentId"] != "agent-1" {
		t.Fatalf("agentId = %v", body["agentId"])
	}
	if body["providerIdentity"] != "opencode" {
		t.Fatalf("providerIdentity = %v, want opencode", body["providerIdentity"])
	}
	if body["pending"] != false {
		t.Fatalf("pending = %v, want false", body["pending"])
	}
	if len(bodyOverrides(t, body)) != 0 {
		t.Fatalf("overrides = %v, want empty", body["overrides"])
	}
	if len(bodyOptions(t, body)) != 0 {
		t.Fatalf("options = %v, want empty", body["options"])
	}
}

func TestSessionSettingsReadWithOptions(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{options: testSessionOptions()})
	body, err := s.read(context.Background(), "agent-1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ids := optionIDs(t, body)
	if len(ids) != 2 || ids[0] != "verbose" || ids[1] != "theme" {
		t.Fatalf("option ids = %v, want [verbose theme] (model filtered)", ids)
	}
	if body["pending"] != false {
		t.Fatalf("pending = %v, want false", body["pending"])
	}
}

func TestSessionSettingsReadUnknownAgent(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{options: testSessionOptions()})
	_, err := s.read(context.Background(), "ghost")
	rpcErr, ok := err.(*Error)
	if !ok || rpcErr.Code != "agent_not_found" || rpcErr.Status != 404 {
		t.Fatalf("err = %v, want 404 agent_not_found", err)
	}
}

func TestSessionSettingsProviderIdentity(t *testing.T) {
	cases := map[string]string{
		"":             "acp:",
		"acp":          "acp:",
		"acp/foo":      "acp:foo",
		"acp/a/b":      "acp:a",
		"opencode/foo": "opencode",
		"x/y/z":        "x",
	}
	for model, want := range cases {
		if got := sessionSettingsProviderIdentity(model); got != want {
			t.Fatalf("providerIdentity(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestSessionSettingsSetBoolean(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, _, dir := newTestSessionSettings(t, acp)
	body, err := s.set(context.Background(), "agent-1", "verbose", true)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if len(acp.applied) != 1 || acp.applied[0].id != "verbose" || acp.applied[0].value != true || acp.applied[0].cwd != "/work" {
		t.Fatalf("applied = %+v, want one verbose=true@/work", acp.applied)
	}
	overrides := bodyOverrides(t, body)
	if overrides["verbose"] != true {
		t.Fatalf("overrides = %v, want verbose=true", overrides)
	}
	if body["pending"] != false {
		t.Fatalf("pending = %v, want false (apply refreshed currentValue)", body["pending"])
	}
	// The override survived on disk: a fresh service reads it back.
	s2 := &SessionSettings{ACP: acp, Store: s.Store, Dir: dir, Cwd: "/work"}
	body2, err := s2.read(context.Background(), "agent-1")
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if bodyOverrides(t, body2)["verbose"] != true {
		t.Fatalf("persisted overrides = %v, want verbose=true", body2["overrides"])
	}
}

func TestSessionSettingsSetSelect(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, _, _ := newTestSessionSettings(t, acp)
	body, err := s.set(context.Background(), "agent-1", "theme", "light")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if bodyOverrides(t, body)["theme"] != "light" {
		t.Fatalf("overrides = %v, want theme=light", body["overrides"])
	}
	if body["pending"] != false {
		t.Fatalf("pending = %v, want false", body["pending"])
	}
}

func TestSessionSettingsSetUnknown(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{options: testSessionOptions()})
	_, err := s.set(context.Background(), "agent-1", "nope", true)
	rpcErr, ok := err.(*Error)
	if !ok || rpcErr.Code != "invalid_request" || rpcErr.Status != 400 {
		t.Fatalf("err = %v, want 400 invalid_request", err)
	}
	if !strings.Contains(rpcErr.Message, "unavailable") {
		t.Fatalf("message = %q, want it to name unavailability", rpcErr.Message)
	}
}

func TestSessionSettingsSetWrongType(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{options: testSessionOptions()})
	for _, tc := range []struct {
		id    string
		value any
	}{
		{"verbose", "yes"}, // boolean option takes a bool
		{"theme", true},    // select option takes a string
		{"theme", "blue"},  // not one of the choices
		{"theme", 3},       // not a string at all
	} {
		_, err := s.set(context.Background(), "agent-1", tc.id, tc.value)
		rpcErr, ok := err.(*Error)
		if !ok || rpcErr.Code != "invalid_request" || !strings.Contains(rpcErr.Message, "invalid") {
			t.Fatalf("set(%s, %v) err = %v, want 400 value invalid", tc.id, tc.value, err)
		}
	}
}

func TestSessionSettingsSetModelFiltered(t *testing.T) {
	s, _, _ := newTestSessionSettings(t, &fakeACP{options: testSessionOptions()})
	_, err := s.set(context.Background(), "agent-1", "model", "m2")
	rpcErr, ok := err.(*Error)
	if !ok || rpcErr.Code != "invalid_request" || !strings.Contains(rpcErr.Message, "unavailable") {
		t.Fatalf("set(model) err = %v, want 400 unavailable (model has its own field)", err)
	}
}

func TestSessionSettingsSetApplyFailureKeepsOverride(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions(), applyErr: fmt.Errorf("agent died")}
	s, _, _ := newTestSessionSettings(t, acp)
	body, err := s.set(context.Background(), "agent-1", "verbose", true)
	if err != nil {
		t.Fatalf("set with a dead agent must not fail: %v", err)
	}
	if bodyOverrides(t, body)["verbose"] != true {
		t.Fatalf("overrides = %v, want the override kept", body["overrides"])
	}
	if body["pending"] != true {
		t.Fatalf("pending = %v, want true (live session never got it)", body["pending"])
	}
}

func TestSessionSettingsPendingWhenStale(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions(), noRefresh: true}
	s, _, _ := newTestSessionSettings(t, acp)
	if _, err := s.set(context.Background(), "agent-1", "verbose", true); err != nil {
		t.Fatalf("set: %v", err)
	}
	body, err := s.read(context.Background(), "agent-1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if body["pending"] != true {
		t.Fatalf("pending = %v, want true (override differs from the snapshot)", body["pending"])
	}
}

func TestSessionSettingsSetCap64(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, _, dir := newTestSessionSettings(t, acp)
	// Pre-fill 64 overrides, one of them a real snapshot option.
	all := map[string]map[string]any{"agent-1": {}}
	for i := 0; i < 63; i++ {
		all["agent-1"][fmt.Sprintf("custom-%d", i)] = true
	}
	all["agent-1"]["verbose"] = false
	if err := saveSessionSettingOverrides(dir, all); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}
	// Updating an existing override is allowed at the cap.
	if _, err := s.set(context.Background(), "agent-1", "verbose", true); err != nil {
		t.Fatalf("set existing at cap: %v", err)
	}
	// A new override past the cap is refused.
	_, err := s.set(context.Background(), "agent-1", "theme", "light")
	rpcErr, ok := err.(*Error)
	if !ok || rpcErr.Code != "invalid_request" || !strings.Contains(rpcErr.Message, "full") {
		t.Fatalf("set past cap err = %v, want 400 overrides full", err)
	}
}

func TestSessionSettingsReset(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, _, dir := newTestSessionSettings(t, acp)
	if _, err := s.set(context.Background(), "agent-1", "verbose", true); err != nil {
		t.Fatalf("set verbose: %v", err)
	}
	if _, err := s.set(context.Background(), "agent-1", "theme", "light"); err != nil {
		t.Fatalf("set theme: %v", err)
	}
	body, err := s.reset(context.Background(), "agent-1", "verbose")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	overrides := bodyOverrides(t, body)
	if _, ok := overrides["verbose"]; ok {
		t.Fatalf("overrides = %v, want verbose dropped", overrides)
	}
	if overrides["theme"] != "light" {
		t.Fatalf("overrides = %v, want theme kept", overrides)
	}
	// Unknown ids are a no-op success.
	if _, err := s.reset(context.Background(), "agent-1", "nope"); err != nil {
		t.Fatalf("reset unknown: %v", err)
	}
	// Resetting the last override removes the agent key from the file.
	if _, err := s.reset(context.Background(), "agent-1", "theme"); err != nil {
		t.Fatalf("reset theme: %v", err)
	}
	var all map[string]map[string]any
	data, err := os.ReadFile(filepath.Join(dir, "settings", "session-settings.json"))
	if err != nil {
		t.Fatalf("read overrides file: %v", err)
	}
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatalf("parse overrides file: %v", err)
	}
	if _, ok := all["agent-1"]; ok {
		t.Fatalf("file = %v, want the agent key gone", all)
	}
}

func TestSessionSettingsCorruptFile(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, _, dir := newTestSessionSettings(t, acp)
	path := filepath.Join(dir, "settings", "session-settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	body, err := s.read(context.Background(), "agent-1")
	if err != nil {
		t.Fatalf("read with a corrupt file: %v", err)
	}
	if len(bodyOverrides(t, body)) != 0 {
		t.Fatalf("overrides = %v, want empty", body["overrides"])
	}
}

func TestSessionSettingsRouterWiring(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, store, _ := newTestSessionSettings(t, acp)
	ctx := context.Background()

	// Unwired: honest 400, capability unannounced.
	r := NewRouter(store, "test")
	res := r.Dispatch(ctx, "POST", "/v1/admin/agents/session-settings", json.RawMessage(`{"agentId":"agent-1"}`))
	if res.Status != 400 {
		t.Fatalf("unwired read status = %d, want 400", res.Status)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("unwired Validate: %v", err)
	}

	// Wired: all three routes serve, the capability is announced and the
	// guard passes.
	r.WithSessionSettings(s)
	res = r.Dispatch(ctx, "POST", "/v1/admin/agents/session-settings", json.RawMessage(`{"agentId":"agent-1"}`))
	if res.Status != 200 {
		t.Fatalf("read status = %d, want 200: %+v", res.Status, res.Body)
	}
	res = r.Dispatch(ctx, "POST", "/v1/admin/agents/session-settings/set", json.RawMessage(`{"agentId":"agent-1","settingId":"theme","value":"light"}`))
	if res.Status != 200 {
		t.Fatalf("set status = %d, want 200: %+v", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("set body is %T, want a map", res.Body)
	}
	if bodyOverrides(t, body)["theme"] != "light" {
		t.Fatalf("set overrides = %v, want theme=light", body["overrides"])
	}
	res = r.Dispatch(ctx, "POST", "/v1/admin/agents/session-settings/reset", json.RawMessage(`{"agentId":"agent-1","settingId":"theme"}`))
	if res.Status != 200 {
		t.Fatalf("reset status = %d, want 200: %+v", res.Status, res.Body)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("wired Validate: %v", err)
	}
	found := false
	for _, name := range r.Capabilities() {
		if name == "agent-session-settings-v1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities = %v, want agent-session-settings-v1 announced", r.Capabilities())
	}
}

func TestSessionSettingsWireValidation(t *testing.T) {
	acp := &fakeACP{options: testSessionOptions()}
	s, store, _ := newTestSessionSettings(t, acp)
	r := NewRouter(store, "test")
	r.WithSessionSettings(s)
	ctx := context.Background()
	cases := []struct {
		path string
		body string
	}{
		{"/v1/admin/agents/session-settings/set", `{"agentId":"agent-1","settingId":"verbose","value":123}`},
		{"/v1/admin/agents/session-settings/set", `{"agentId":"agent-1","settingId":"verbose","value":null}`},
		{"/v1/admin/agents/session-settings/set", `{"agentId":"agent-1","settingId":"verbose"}`},
		{"/v1/admin/agents/session-settings/set", `{"agentId":"agent-1","settingId":"verbose","value":true,"extra":1}`},
		{"/v1/admin/agents/session-settings/set", `{"agentId":"agent-1","settingId":"","value":true}`},
		{"/v1/admin/agents/session-settings/reset", `{"agentId":"agent-1"}`},
	}
	for _, tc := range cases {
		res := r.Dispatch(ctx, "POST", tc.path, json.RawMessage(tc.body))
		if res.Status != 400 {
			t.Fatalf("POST %s %s status = %d, want 400: %+v", tc.path, tc.body, res.Status, res.Body)
		}
	}
	// A 404 for the unknown agent on read (not a 400).
	res := r.Dispatch(ctx, "POST", "/v1/admin/agents/session-settings", json.RawMessage(`{"agentId":"ghost"}`))
	if res.Status != 404 {
		t.Fatalf("read ghost status = %d, want 404: %+v", res.Status, res.Body)
	}
}
