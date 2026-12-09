package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// fakeWebhookKeys is the agent-key producer double (the recording
// fake the routines tests use, re-declared for this package).
type fakeWebhookKeys struct {
	values map[string]string
}

func newFakeWebhookKeys() *fakeWebhookKeys {
	return &fakeWebhookKeys{values: map[string]string{}}
}

func (f *fakeWebhookKeys) Save(_ context.Context, agentID, name, value string) error {
	f.values[agentID+"\x00"+name] = value
	return nil
}

func (f *fakeWebhookKeys) Has(_ context.Context, agentID, name string) (bool, error) {
	_, ok := f.values[agentID+"\x00"+name]
	return ok, nil
}

func (f *fakeWebhookKeys) Remove(_ context.Context, agentID, name string) error {
	delete(f.values, agentID+"\x00"+name)
	return nil
}

func (f *fakeWebhookKeys) get(agentID, name string) (string, bool) {
	value, ok := f.values[agentID+"\x00"+name]
	return value, ok
}

type fakeWebhookExecutor struct {
	calls []routines.RunContext
}

func (f *fakeWebhookExecutor) Execute(_ context.Context, run routines.RunContext) error {
	f.calls = append(f.calls, run)
	return nil
}

// fakeWebhookDomain is the in-memory domain service double.
type fakeWebhookDomain struct {
	domain   *string
	checkErr error
	checks   int
	saves    int
}

func (f *fakeWebhookDomain) Get() (*string, error) { return f.domain, nil }

func (f *fakeWebhookDomain) Save(domain *string) error {
	f.saves++
	f.domain = domain
	return nil
}

func (f *fakeWebhookDomain) Check(_ context.Context, _ string) error {
	f.checks++
	return f.checkErr
}

type webhookTestEnv struct {
	router *Router
	ws     *routines.WebhookStore
	keys   *fakeWebhookKeys
	exec   *fakeWebhookExecutor
	domain *fakeWebhookDomain
}

// openWebhookTestEnv builds a router with the webhook routes over a
// real routines store (temp SQLite + temp obk1 key file). Only agent
// "a1" exists for owner resolution.
func openWebhookTestEnv(t *testing.T, withKeys bool) *webhookTestEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	routineStore := routines.NewStore(db, func(_ context.Context, id string) (bool, error) {
		return id == "a1", nil
	})
	env := &webhookTestEnv{
		keys:   newFakeWebhookKeys(),
		exec:   &fakeWebhookExecutor{},
		domain: &fakeWebhookDomain{},
	}
	var keys routines.WebhookAgentKeys
	if withKeys {
		keys = env.keys
	}
	env.ws = routines.NewWebhookStore(routineStore, cipher, keys, env.exec, nil)
	env.router = NewRouter(newFakeStore(), "test")
	env.router.AddRoutes(WebhookRoutes(WebhookDeps{Store: env.ws, Domain: env.domain}))
	return env
}

func (e *webhookTestEnv) seedWebhookRoutine(t *testing.T, active bool) routines.WebhookRoutine {
	t.Helper()
	routine, secret, err := e.ws.SaveWebhookRoutine(context.Background(), "a1", "", routines.WebhookSaveInput{
		Name:        strptrForWebhookTest("Hook"),
		Instruction: strptrForWebhookTest("go"),
		Active:      boolptrForWebhookTest(active),
		Timezone:    strptrForWebhookTest("UTC"),
	})
	if err != nil {
		t.Fatalf("seed webhook routine: %v", err)
	}
	if secret == nil {
		t.Fatalf("seed must return a secret")
	}
	return routine
}

func strptrForWebhookTest(s string) *string { return &s }
func boolptrForWebhookTest(b bool) *bool    { return &b }

func webhookRefBody(id string) string {
	return `{"id":"` + id + `","owner":{"kind":"agent","id":"a1"}}`
}

func TestWebhookGiveSecretToAgentRoute(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, true)
	routine := env.seedWebhookRoutine(t, true)
	name := routines.WebhookSecretKeyName(routine.ID)

	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(webhookRefBody(routine.ID)))
	if res.Status != 200 {
		t.Fatalf("give: status %d body %v, want 200", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok || body["name"] != name {
		t.Fatalf("give: body %v, want {name: %q}", res.Body, name)
	}
	keyValue, ok := env.keys.get("a1", name)
	if !ok || keyValue == "" || strings.Contains(keyValue, name) {
		t.Fatalf("agent key = %q (ok=%v), want the rotated secret stored", keyValue, ok)
	}
	// The secret itself never comes back on the wire.
	raw, _ := json.Marshal(res.Body)
	if strings.Contains(string(raw), keyValue) {
		t.Fatalf("give response leaks the secret: %s", raw)
	}

	// Unknown routine and unknown agent are 404; a channel owner is
	// 404 too (no channel store).
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(webhookRefBody("no-such-routine"))); res.Status != 404 {
		t.Fatalf("give unknown routine: status %d, want 404", res.Status)
	}
	channelBody := `{"id":"` + routine.ID + `","owner":{"kind":"channel","id":"c1"}}`
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(channelBody)); res.Status != 404 {
		t.Fatalf("give channel owner: status %d, want 404", res.Status)
	}
	unknownAgent := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"ghost"}}`
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(unknownAgent)); res.Status != 404 {
		t.Fatalf("give unknown agent: status %d, want 404", res.Status)
	}
}

func TestWebhookGiveSecretWithoutKeysIsHonest400(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, false)
	routine := env.seedWebhookRoutine(t, true)
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(webhookRefBody(routine.ID)))
	if res.Status != 400 {
		t.Fatalf("give without keys: status %d body %v, want honest 400", res.Status, res.Body)
	}
	// And the capability is not in the announce set.
	for _, name := range WebhookCapabilities(WebhookDeps{Store: env.ws, Domain: env.domain}) {
		if name == WebhookAgentSecretCapability {
			t.Fatalf("agent-secret capability must stay unannounced without keys")
		}
	}
}

func TestWebhookSetSenderSecretRoute(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, true)
	routine := env.seedWebhookRoutine(t, true)
	// Seed an agent key first (give), so set-secret must sync it.
	given := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(webhookRefBody(routine.ID)))
	if given.Status != 200 {
		t.Fatalf("give seed: status %d", given.Status)
	}
	name := routines.WebhookSecretKeyName(routine.ID)

	body := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"  sender-secret-0123456789  "}`
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("set-secret: status %d body %v, want 200", res.Status, res.Body)
	}
	if empty, ok := res.Body.(map[string]any); !ok || len(empty) != 0 {
		t.Fatalf("set-secret body = %v, want {}", res.Body)
	}
	if keyValue, _ := env.keys.get("a1", name); keyValue != "sender-secret-0123456789" {
		t.Fatalf("agent key after set-secret = %q, want the trimmed sender secret", keyValue)
	}

	short := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"short"}`
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret", json.RawMessage(short)); res.Status != 400 {
		t.Fatalf("set-secret short: status %d, want 400", res.Status)
	}
	extra := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"sender-secret-0123456789","oops":1}`
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret", json.RawMessage(extra)); res.Status != 400 {
		t.Fatalf("set-secret unexpected key: status %d, want 400", res.Status)
	}
}

func TestWebhookDomainRoutes(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, true)

	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("domain get: status %d body %v, want 200", res.Status, res.Body)
	}
	if body, ok := res.Body.(map[string]any); !ok || body["domain"] != nil {
		t.Fatalf("domain get body = %v, want {domain: nil}", res.Body)
	}

	// Invalid domain: 400, nothing saved, no probe.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":"not a domain.example.com"}`))
	if res.Status != 400 || env.domain.checks != 0 || env.domain.saves != 0 {
		t.Fatalf("invalid update: status %d checks=%d saves=%d, want 400/0/0", res.Status, env.domain.checks, env.domain.saves)
	}

	// Valid new domain: probed once, then saved.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":"hooks.example.com"}`))
	if res.Status != 200 {
		t.Fatalf("update: status %d body %v, want 200", res.Status, res.Body)
	}
	if body, ok := res.Body.(map[string]any); !ok || body["domain"] != "hooks.example.com" {
		t.Fatalf("update body = %v, want the saved domain", res.Body)
	}
	if env.domain.checks != 1 || env.domain.saves != 1 {
		t.Fatalf("checks=%d saves=%d, want 1/1", env.domain.checks, env.domain.saves)
	}

	// Re-saving the same domain skips the probe and the save.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":"https://HOOKS.example.com/"}`))
	if res.Status != 200 || env.domain.checks != 1 || env.domain.saves != 1 {
		t.Fatalf("same-domain update: status %d checks=%d saves=%d, want 200/1/1", res.Status, env.domain.checks, env.domain.saves)
	}

	// A failing probe refuses and saves nothing.
	env.domain.checkErr = errors.New("webhook domain does not forward webhook requests: other.example.com")
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":"other.example.com"}`))
	if res.Status != 400 || env.domain.saves != 1 {
		t.Fatalf("failing probe: status %d saves=%d, want 400/1", res.Status, env.domain.saves)
	}
	env.domain.checkErr = nil

	// Clearing needs no probe.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":null}`))
	if res.Status != 200 || env.domain.domain != nil {
		t.Fatalf("clear: status %d body %v, want 200 with null domain", res.Status, finalDomain(res))
	}
}

func finalDomain(res Result) any {
	if body, ok := res.Body.(map[string]any); ok {
		return body["domain"]
	}
	return res.Body
}

func TestWebhookSendTestRoute(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, true)
	active := env.seedWebhookRoutine(t, true)

	res := env.router.Dispatch(ctx, "POST", "/v1/admin/webhook-tests/send",
		json.RawMessage(webhookRefBody(active.ID)))
	if res.Status != 200 {
		t.Fatalf("send test: status %d body %v, want 200", res.Status, res.Body)
	}
	result, ok := res.Body.(routines.WebhookTestResult)
	if !ok {
		t.Fatalf("send test body type %T, want routines.WebhookTestResult", res.Body)
	}
	if result.EventType != routines.WebhookTestEventType || result.Status != "started" || result.RunID == nil || result.Reason != nil {
		t.Fatalf("test result = %+v, want started/openbot.test with a run", result)
	}
	if len(env.exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(env.exec.calls))
	}

	// A paused routine answers ignored/inactive, starting nothing.
	paused := env.seedWebhookRoutine(t, false)
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/webhook-tests/send",
		json.RawMessage(webhookRefBody(paused.ID)))
	if res.Status != 200 {
		t.Fatalf("paused test: status %d body %v, want 200", res.Status, res.Body)
	}
	result, _ = res.Body.(routines.WebhookTestResult)
	if result.Status != "ignored" || result.Reason == nil || *result.Reason != "inactive" || result.RunID != nil {
		t.Fatalf("paused test result = %+v, want ignored/inactive", result)
	}
	if len(env.exec.calls) != 1 {
		t.Fatalf("paused test must not run: calls=%d", len(env.exec.calls))
	}

	// Unknown routine: 404.
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/webhook-tests/send",
		json.RawMessage(webhookRefBody("no-such-routine"))); res.Status != 404 {
		t.Fatalf("unknown test: status %d, want 404", res.Status)
	}
}

func TestWebhookRoutesAdminGateAndCapabilities(t *testing.T) {
	ctx := context.Background()
	env := openWebhookTestEnv(t, true)
	routine := env.seedWebhookRoutine(t, true)
	body := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"sender-secret-0123456789"}`

	// A remote non-admin peer is refused before the handler runs.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	res := env.router.DispatchPeer(ctx, "POST", "/v1/admin/events/routines/set-secret", member, json.RawMessage(body))
	if res.Status != 403 {
		t.Fatalf("member set-secret: status %d body %v, want 403 admin_required", res.Status, res.Body)
	}
	// An admin peer passes the gate.
	admin := PeerContext{SessionID: "s1", MemberID: "m1", Role: "admin"}
	res = env.router.DispatchPeer(ctx, "POST", "/v1/admin/events/routines/set-secret", admin, json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("admin set-secret: status %d body %v, want 200", res.Status, res.Body)
	}

	// Announce set with keys wired: all four capabilities.
	names := WebhookCapabilities(WebhookDeps{Store: env.ws, Domain: env.domain})
	want := map[string]bool{
		WebhookAgentSecretCapability: true, WebhookDomainCapability: true,
		WebhookSenderSecretCapability: true, WebhookTestsCapability: true,
	}
	if len(names) != len(want) {
		t.Fatalf("capabilities = %v, want %v", names, want)
	}
	for _, name := range names {
		if !want[name] {
			t.Fatalf("unexpected capability %q in %v", name, names)
		}
	}
	// Without deps: no routes, no capabilities.
	if got := WebhookRoutes(WebhookDeps{}); len(got) != 0 {
		t.Fatalf("routes without deps = %v, want none", got)
	}
	if got := WebhookCapabilities(WebhookDeps{}); len(got) != 0 {
		t.Fatalf("capabilities without deps = %v, want none", got)
	}
}
