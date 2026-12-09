package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openWebhookMiscEnv builds a real routines.WebhookStore over temp
// SQLite + a temp obk1 key file (the webhooks_test.go fakes reused),
// without attaching any routes: each test attaches through
// WithWebhookMiscCapabilities itself.
func openWebhookMiscEnv(t *testing.T, withKeys, withExec bool) *webhookTestEnv {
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
	var exec routines.Executor
	if withExec {
		exec = env.exec
	}
	env.ws = routines.NewWebhookStore(routineStore, cipher, keys, exec, nil)
	env.router = NewRouter(newFakeStore(), "test")
	return env
}

func webhookMiscAnnounced(r *Router) map[string]bool {
	out := map[string]bool{}
	for _, name := range r.Capabilities() {
		out[name] = true
	}
	return out
}

func TestWebhookMiscSenderSecretValid(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		want   bool
	}{
		{name: "printable 16", secret: "0123456789abcdef", want: true},
		{name: "trimmed", secret: "  sender-secret-0123456789  ", want: true},
		{name: "exactly 1024", secret: strings.Repeat("a", 1024), want: true},
		{name: "15 too short", secret: "0123456789abcde", want: false},
		{name: "1025 too long", secret: strings.Repeat("a", 1025), want: false},
		{name: "inner space", secret: "0123456789abcde f", want: false},
		{name: "tab inside", secret: "0123456789abcd\tef", want: false},
		{name: "non-ascii", secret: strings.Repeat("é", 16), want: false},
		{name: "empty", secret: "", want: false},
		{name: "only spaces", secret: "                ", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := WebhookMiscSenderSecretValid(tt.secret); got != tt.want {
				t.Fatalf("WebhookMiscSenderSecretValid(%q) = %v, want %v", tt.secret, got, tt.want)
			}
		})
	}
}

func TestWebhookMiscAttachWithFullProducers(t *testing.T) {
	ctx := context.Background()
	env := openWebhookMiscEnv(t, true, true)
	routine := env.seedWebhookRoutine(t, true)

	announced := env.router.WithWebhookMiscCapabilities(WebhookMiscDeps{Store: env.ws, Domain: env.domain})
	want := map[string]bool{
		WebhookSenderSecretCapability: true,
		WebhookTestsCapability:        true,
		WebhookAgentSecretCapability:  true,
		WebhookDomainCapability:       true,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range announced {
		if !want[name] {
			t.Fatalf("unexpected announcement %q in %v", name, announced)
		}
	}
	if err := env.router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Capabilities() also lists the core-table baseline names; the
	// four webhook names must be among them.
	gotCaps := webhookMiscAnnounced(env.router)
	for name := range want {
		if !gotCaps[name] {
			t.Fatalf("Capabilities() = %v, missing %q", gotCaps, name)
		}
	}

	// set-secret serves and the secret never rides the response.
	body := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"sender-secret-0123456789"}`
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("set-secret: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	if strings.Contains(string(raw), "sender-secret-0123456789") {
		t.Fatalf("set-secret response leaks the secret: %s", raw)
	}
	// Invalid sender secrets are honest 400s through the attach.
	short := `{"id":"` + routine.ID + `","owner":{"kind":"agent","id":"a1"},"secret":"short"}`
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret", json.RawMessage(short)); res.Status != 400 {
		t.Fatalf("set-secret short: status %d, want 400", res.Status)
	}

	// Domain get serves the initial null.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("domain get: status %d body %v, want 200", res.Status, res.Body)
	}
}

func TestWebhookMiscTestsUnannouncedWithoutExecutor(t *testing.T) {
	ctx := context.Background()
	env := openWebhookMiscEnv(t, true, false)
	routine := env.seedWebhookRoutine(t, true)

	announced := env.router.WithWebhookMiscCapabilities(WebhookMiscDeps{Store: env.ws, Domain: env.domain})
	for _, name := range announced {
		if name == WebhookTestsCapability {
			t.Fatalf("webhook-tests-v1 must stay unannounced without an executor: %v", announced)
		}
	}
	if err := env.router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The route serves but answers honestly (400), never a fake run.
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/webhook-tests/send",
		json.RawMessage(webhookRefBody(routine.ID)))
	if res.Status != 400 {
		t.Fatalf("send test without executor: status %d body %v, want honest 400", res.Status, res.Body)
	}
}

func TestWebhookMiscAgentSecretUnannouncedWithoutKeys(t *testing.T) {
	ctx := context.Background()
	env := openWebhookMiscEnv(t, false, true)
	routine := env.seedWebhookRoutine(t, true)

	announced := env.router.WithWebhookMiscCapabilities(WebhookMiscDeps{Store: env.ws, Domain: env.domain})
	for _, name := range announced {
		if name == WebhookAgentSecretCapability {
			t.Fatalf("webhook-agent-secret-v1 must stay unannounced without agent keys: %v", announced)
		}
	}
	// The give route refuses before rotating anything.
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/give-secret-to-agent",
		json.RawMessage(webhookRefBody(routine.ID)))
	if res.Status != 400 {
		t.Fatalf("give without keys: status %d body %v, want honest 400", res.Status, res.Body)
	}
}

func TestWebhookMiscNilDepsAttachesNothing(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithWebhookMiscCapabilities(WebhookMiscDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res := router.Dispatch(ctx, "POST", "/v1/admin/events/routines/set-secret",
		json.RawMessage(`{"id":"x","owner":{"kind":"agent","id":"a1"},"secret":"0123456789abcdef"}`))
	if res.Status != 404 {
		t.Fatalf("set-secret without deps: status %d, want 404", res.Status)
	}
}

func TestWebhookMiscAttachIdempotent(t *testing.T) {
	env := openWebhookMiscEnv(t, true, true)
	deps := WebhookMiscDeps{Store: env.ws, Domain: env.domain}

	first := env.router.WithWebhookMiscCapabilities(deps)
	routesAfterFirst := len(env.router.routes)
	second := env.router.WithWebhookMiscCapabilities(deps)
	if len(env.router.routes) != routesAfterFirst {
		t.Fatalf("second attach duplicated routes: %d -> %d", routesAfterFirst, len(env.router.routes))
	}
	if len(first) != len(second) {
		t.Fatalf("announced changed across attaches: %v -> %v", first, second)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("announced order changed: %v -> %v", first, second)
		}
	}
}

// fakeWebhookMiscMediaSource is the approval-registry double: the
// pending producer surface with an in-memory muted flag.
type fakeWebhookMiscMediaSource struct {
	muted bool
}

func (f *fakeWebhookMiscMediaSource) PendingMediaApproval(_ context.Context, _ string, _ json.RawMessage) (*RoutExtMediaOffer, *RoutExtCreditsHold, error) {
	return nil, nil, nil
}

func (f *fakeWebhookMiscMediaSource) RespondToMediaApproval(_ context.Context, _ string, _ json.RawMessage, _ RoutExtMediaChoice, _ bool) error {
	return nil
}

func (f *fakeWebhookMiscMediaSource) RespondToCreditsHold(_ context.Context, _ string, _ json.RawMessage, _ string, _, _ bool) (*RoutExtCreditsHold, error) {
	return nil, nil
}

func (f *fakeWebhookMiscMediaSource) MediaApprovalMuted(_ context.Context, _ string, _ bool) (bool, error) {
	return f.muted, nil
}

func (f *fakeWebhookMiscMediaSource) SetMediaApprovalMuted(_ context.Context, _ string, _ bool, muted bool) error {
	f.muted = muted
	return nil
}

func TestWebhookMiscMediaAnnouncementGatedOnRegistry(t *testing.T) {
	fake := &fakeWebhookMiscMediaSource{}

	// Registry wired into both attaches, rout_ext first: announced.
	router := NewRouter(newFakeStore(), "test")
	router.WithRoutExt(newFakeStore(), RoutExtDeps{MediaApproval: fake})
	announced := router.WithWebhookMiscCapabilities(WebhookMiscDeps{MediaApproval: fake})
	found := false
	for _, name := range announced {
		if name == RoutExtMediaApprovalChoiceCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("media-approval-choice-v1 must announce with the registry wired: %v", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !webhookMiscAnnounced(router)[RoutExtMediaApprovalChoiceCapability] {
		t.Fatalf("Capabilities() must list media-approval-choice-v1: %v", router.Capabilities())
	}

	// No registry: routes serve (honest 400 inside rout_ext), the
	// capability stays unannounced.
	router = NewRouter(newFakeStore(), "test")
	router.WithRoutExt(newFakeStore(), RoutExtDeps{})
	announced = router.WithWebhookMiscCapabilities(WebhookMiscDeps{})
	for _, name := range announced {
		if name == RoutExtMediaApprovalChoiceCapability {
			t.Fatalf("media-approval-choice-v1 must not announce without the registry: %v", announced)
		}
	}

	// Attach before WithRoutExt: the media routes are not registered
	// yet, so this attach cannot announce the capability (the
	// documented call order is WithRoutExt first).
	router = NewRouter(newFakeStore(), "test")
	announced = router.WithWebhookMiscCapabilities(WebhookMiscDeps{MediaApproval: fake})
	for _, name := range announced {
		if name == RoutExtMediaApprovalChoiceCapability {
			t.Fatalf("media must not announce before its routes exist: %v", announced)
		}
	}
}

func TestWebhookMiscDomainStorePersistsInDir(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	svc := WebhookMiscDomainInDir(dir, nil)

	got, err := svc.Get()
	if err != nil || got != nil {
		t.Fatalf("initial Get = %v, %v, want nil, nil", got, err)
	}
	domain := "hooks.example.com"
	if err := svc.Save(&domain); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A fresh instance over the same dir reads it back (the file is
	// the state), in the Bun {version:1, domain} shape.
	again := WebhookMiscDomainInDir(dir, nil)
	got, err = again.Get()
	if err != nil || got == nil || *got != domain {
		t.Fatalf("reloaded Get = %v, %v, want %q", got, err, domain)
	}
	raw, err := os.ReadFile(filepath.Join(dir, routines.WebhookDomainPreferenceFile))
	if err != nil {
		t.Fatalf("read preference file: %v", err)
	}
	var decoded struct {
		Version int    `json:"version"`
		Domain  string `json:"domain"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Version != 1 || decoded.Domain != domain {
		t.Fatalf("preference file = %s (%v), want version 1 domain %q", raw, err, domain)
	}

	// A corrupt file reads as no domain (PreferenceStore default).
	if err := os.WriteFile(filepath.Join(dir, routines.WebhookDomainPreferenceFile), []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}
	got, err = WebhookMiscDomainInDir(dir, nil).Get()
	if err != nil || got != nil {
		t.Fatalf("corrupt Get = %v, %v, want nil, nil", got, err)
	}

	// Routed: with no checker, setting a NEW domain is an honest
	// 400 and saves nothing; clearing always works.
	env := openWebhookMiscEnv(t, true, true)
	svc2 := WebhookMiscDomainInDir(dir, nil)
	env.router.WithWebhookMiscCapabilities(WebhookMiscDeps{Store: env.ws, Domain: svc2})
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":"hooks.example.com"}`))
	if res.Status != 400 {
		t.Fatalf("update without checker: status %d body %v, want honest 400", res.Status, res.Body)
	}
	stored, _ := svc2.Get()
	if stored != nil {
		t.Fatalf("refused update must save nothing, stored %q", *stored)
	}
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/webhook-domain/update",
		json.RawMessage(`{"domain":null}`))
	if res.Status != 200 {
		t.Fatalf("clear: status %d body %v, want 200", res.Status, res.Body)
	}
}

func TestWebhookMiscCreditAsksMuted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := WebhookMiscMediaMutedInDir(dir)

	// Defaults: nobody muted; admin reads the global default
	// (askWhenBlocked true -> not muted).
	if muted, err := ctl.MediaApprovalMuted(ctx, "m1", false); err != nil || muted {
		t.Fatalf("initial member muted = %v, %v, want false, nil", muted, err)
	}
	if muted, err := ctl.MediaApprovalMuted(ctx, "root", true); err != nil || muted {
		t.Fatalf("initial admin muted = %v, %v, want false, nil", muted, err)
	}

	// A member mutes themself; the flag persists across instances.
	if err := ctl.SetMediaApprovalMuted(ctx, "m1", false, true); err != nil {
		t.Fatalf("member set muted: %v", err)
	}
	again := WebhookMiscMediaMutedInDir(dir)
	if muted, _ := again.MediaApprovalMuted(ctx, "m1", false); !muted {
		t.Fatalf("persisted member muted = false, want true")
	}
	if muted, _ := again.MediaApprovalMuted(ctx, "m2", false); muted {
		t.Fatalf("other member muted = true, want false")
	}
	// The admin flip does not leak into per-member reads, and the
	// member list does not leak into the admin read.
	if muted, _ := again.MediaApprovalMuted(ctx, "root", true); muted {
		t.Fatalf("admin muted after member set = true, want false (global default)")
	}

	// An admin mutes globally: flips askWhenBlocked in the shared
	// settings file; per-member entries are untouched.
	if err := again.SetMediaApprovalMuted(ctx, "root", true, true); err != nil {
		t.Fatalf("admin set muted: %v", err)
	}
	if muted, _ := again.MediaApprovalMuted(ctx, "root", true); !muted {
		t.Fatalf("admin muted after global set = false, want true")
	}
	if setting := again.Settings.Load(); setting.AskWhenBlocked {
		t.Fatalf("askWhenBlocked = true after admin mute, want false")
	}
	if muted, _ := again.MediaApprovalMuted(ctx, "m2", false); muted {
		t.Fatalf("m2 muted after admin flip = true, want false (per-member list)")
	}
	if err := again.SetMediaApprovalMuted(ctx, "m1", false, false); err != nil {
		t.Fatalf("member unmute: %v", err)
	}
	if muted, _ := again.MediaApprovalMuted(ctx, "m1", false); muted {
		t.Fatalf("m1 muted after unmute = true, want false")
	}

	// File shapes match the Bun preference files.
	raw, err := os.ReadFile(filepath.Join(dir, WebhookMiscCreditAsksMutedFile))
	if err != nil {
		t.Fatalf("read muted file: %v", err)
	}
	var mutedFile struct {
		Version int      `json:"version"`
		Members []string `json:"members"`
	}
	if err := json.Unmarshal(raw, &mutedFile); err != nil || mutedFile.Version != 1 || len(mutedFile.Members) != 0 {
		t.Fatalf("muted file = %s (%v), want version 1 with m1 removed", raw, err)
	}
	settingsRaw, err := os.ReadFile(filepath.Join(dir, mediaApprovalCreditsPreferenceFile))
	if err != nil {
		t.Fatalf("read settings file: %v", err)
	}
	var settingsFile struct {
		AskWhenBlocked bool `json:"askWhenBlocked"`
	}
	if err := json.Unmarshal(settingsRaw, &settingsFile); err != nil || settingsFile.AskWhenBlocked {
		t.Fatalf("settings file = %s (%v), want askWhenBlocked false persisted", settingsRaw, err)
	}

	// An empty member identity cannot set a per-member flag.
	if err := ctl.SetMediaApprovalMuted(ctx, "", false, true); err == nil {
		t.Fatalf("empty member set must fail")
	}
}
