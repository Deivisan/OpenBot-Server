package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic coverage for the whatsapp-status-reactions-v1 and
// whatsapp-working-message-v1 prefs: contract shapes (pinned
// whatsapp-*-v1.ts:10-15), Bun defaults (true unless the sealed
// record holds "0"), honest 400/404/500, round-trip persistence
// (memory seal + file seal in t.TempDir()), and the gate helpers
// the coordinator wires into ingress. Reuses the fake engine /
// transport helpers (whatsapp_engine_test.go) and the caps call
// helpers (whatsapp_caps_test.go): no network, no real userData.

// whatsappStatusLinkedAdapter links one account over a memory
// credential store and returns the adapter the routes hold.
func whatsappStatusLinkedAdapter(t *testing.T) (*WhatsAppEngineAdapter, *WhatsAppEngine, *MemoryMessagingCredentialStore) {
	t.Helper()
	engine, transport, store := newFakeWhatsAppEngine(t, nil)
	linkWhatsApp(t, engine, transport, true)
	return NewWhatsAppEngineAdapter(engine), engine, store
}

func whatsappStatusCallErr(t *testing.T, h teamapi.Handler, body, code string, status int) {
	t.Helper()
	if _, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(body)}); err == nil {
		t.Fatalf("handler(%s) succeeded, want %s", body, code)
	} else {
		whatsappWiringCheckErr(t, err, code, status)
	}
}

func TestWhatsAppStatusDefaultsAndListShapes(t *testing.T) {
	a, engine, _ := whatsappStatusLinkedAdapter(t)

	// Bun defaults: no flag keys in the sealed record yet, both true.
	prefs, err := engine.WhatsAppStatusPrefs(context.Background(), testWhatsAppNumber)
	if err != nil {
		t.Fatalf("WhatsAppStatusPrefs: %v", err)
	}
	if !prefs.WorkingMessage || !prefs.StatusReactions {
		t.Fatalf("default prefs = %+v, want both true", prefs)
	}

	wantReactions := `{"numbers":[{"workspaceId":"` + testWhatsAppNumber + `","statusReactions":true}]}`
	wantWorking := `{"numbers":[{"workspaceId":"` + testWhatsAppNumber + `","workingMessage":true}]}`
	for _, body := range []string{"", `{}`} {
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappStatusReactions(a), body)); got != wantReactions {
			t.Fatalf("status-reactions list(%q) = %s, want %s", body, got, wantReactions)
		}
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappWorkingMessage(a), body)); got != wantWorking {
			t.Fatalf("working-message list(%q) = %s, want %s", body, got, wantWorking)
		}
	}
}

func TestWhatsAppStatusUpdateRoundTrip(t *testing.T) {
	a, engine, credStore := whatsappStatusLinkedAdapter(t)
	ctx := context.Background()

	// A second linked number with its own sealed record: updates to
	// the first must not touch it.
	otherWS := "5511000000000"
	engine.mu.Lock()
	engine.accounts[otherWS] = &whatsappAccountState{workspaceID: otherWS, enabled: true}
	engine.mu.Unlock()
	if err := credStore.SaveCredentials(ctx, messagingConnectionID(Platform("whatsapp"), otherWS), map[string]string{
		"workspaceId": otherWS, "storeId": "store-other", "whatsappStoreKey": "AA==",
	}); err != nil {
		t.Fatalf("seed other record: %v", err)
	}

	// statusReactions=false round-trips; workingMessage untouched.
	res := whatsappCapsCall(t, whatsappStatusReactionsUpdate(a), `{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":false}`)
	if got := whatsappCapsBodyJSON(t, res); got != `{}` {
		t.Fatalf("status-reactions/update body = %s, want {}", got)
	}
	want := `{"numbers":[{"workspaceId":"` + otherWS + `","statusReactions":true},{"workspaceId":"` + testWhatsAppNumber + `","statusReactions":false}]}`
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappStatusReactions(a), `{}`)); got != want {
		t.Fatalf("status-reactions after update = %s, want %s", got, want)
	}
	wantWorking := `{"numbers":[{"workspaceId":"` + otherWS + `","workingMessage":true},{"workspaceId":"` + testWhatsAppNumber + `","workingMessage":true}]}`
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappWorkingMessage(a), `{}`)); got != wantWorking {
		t.Fatalf("working-message after reactions update = %s, want %s", got, wantWorking)
	}

	// workingMessage=false round-trips; explicit true writes "1".
	whatsappCapsCall(t, whatsappWorkingMessageUpdate(a), `{"workspaceId":"`+testWhatsAppNumber+`","workingMessage":false}`)
	prefs, err := engine.WhatsAppStatusPrefs(ctx, testWhatsAppNumber)
	if err != nil || prefs.WorkingMessage || prefs.StatusReactions {
		t.Fatalf("prefs after both updates = %+v, %v, want both false", prefs, err)
	}
	whatsappCapsCall(t, whatsappStatusReactionsUpdate(a), `{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":true}`)

	// The sealed record carries the Bun keys and keeps the link
	// values (storeId/storeKey) the setter must preserve.
	stored, err := credStore.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	record := stored[messagingConnectionID(Platform("whatsapp"), testWhatsAppNumber)]
	if record[whatsappWorkingMessageKey] != "0" || record[whatsappStatusReactionsKey] != "1" {
		t.Fatalf("sealed flags = working %q reactions %q, want 0/1", record[whatsappWorkingMessageKey], record[whatsappStatusReactionsKey])
	}
	if record["storeId"] == "" || record["whatsappStoreKey"] == "" || record["workspaceId"] != testWhatsAppNumber {
		t.Fatalf("sealed record lost link values: %+v", record)
	}
	other := stored[messagingConnectionID(Platform("whatsapp"), otherWS)]
	if other[whatsappStatusReactionsKey] != "" || other[whatsappWorkingMessageKey] != "" {
		t.Fatalf("other workspace record gained flags: %+v", other)
	}
}

func TestWhatsAppStatusPersistenceFileStoreTempDir(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	ctx := context.Background()

	transport := newFakeWhatsAppTransport()
	engine := NewWhatsAppEngine(ctx, WhatsAppEngineOptions{
		Transport: transport, Credentials: NewFileMessagingCredentialStore(cipher, dir),
	})
	linkWhatsApp(t, engine, transport, true)
	adapter := NewWhatsAppEngineAdapter(engine)
	whatsappCapsCall(t, whatsappStatusReactionsUpdate(adapter), `{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":false}`)
	whatsappCapsCall(t, whatsappWorkingMessageUpdate(adapter), `{"workspaceId":"`+testWhatsAppNumber+`","workingMessage":false}`)

	// The sealed values carry neither flag name in plaintext. (The
	// envelope key is "whatsapp:<number>" by the existing store
	// design; the values — store key included — ride sealed.)
	raw, err := os.ReadFile(filepath.Join(dir, messagingCredentialFile))
	if err != nil {
		t.Fatalf("read seal: %v", err)
	}
	for _, leak := range []string{"statusReactions", "workingMessage"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("sealed file contains plaintext %q", leak)
		}
	}
	if err := engine.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// A fresh engine over a fresh store handle on the same dir (the
	// restart restore Load performs) reads the flags back.
	engine2 := NewWhatsAppEngine(ctx, WhatsAppEngineOptions{
		Transport: newFakeWhatsAppTransport(), Credentials: NewFileMessagingCredentialStore(cipher, dir),
	})
	defer func() { _ = engine2.Shutdown(ctx) }()
	engine2.accounts[testWhatsAppNumber] = &whatsappAccountState{workspaceID: testWhatsAppNumber, enabled: true}
	prefs, err := engine2.WhatsAppStatusPrefs(ctx, testWhatsAppNumber)
	if err != nil {
		t.Fatalf("restored prefs: %v", err)
	}
	if prefs.WorkingMessage || prefs.StatusReactions {
		t.Fatalf("restored prefs = %+v, want both false", prefs)
	}
}

func TestWhatsAppStatusValidation400(t *testing.T) {
	a, _, _ := whatsappStatusLinkedAdapter(t)

	longWS := strings.Repeat("w", 129)  // 129 UTF-16 units
	astralWS := strings.Repeat("😀", 65) // 130 UTF-16 units
	bad := []struct {
		name string
		h    teamapi.Handler
		body string
	}{
		{"list non-empty body", whatsappStatusReactions(a), `{"workspaceId":"` + testWhatsAppNumber + `"}`},
		{"working list non-empty body", whatsappWorkingMessage(a), `{"workspaceId":"` + testWhatsAppNumber + `"}`},
		{"reactions missing workspaceId", whatsappStatusReactionsUpdate(a), `{"statusReactions":true}`},
		{"reactions empty workspaceId", whatsappStatusReactionsUpdate(a), `{"workspaceId":"","statusReactions":true}`},
		{"reactions long workspaceId", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + longWS + `","statusReactions":true}`},
		{"reactions astral workspaceId", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + astralWS + `","statusReactions":true}`},
		{"reactions missing flag", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `"}`},
		{"reactions string flag", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `","statusReactions":"yes"}`},
		{"reactions numeric flag", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `","statusReactions":1}`},
		{"reactions alias flag", whatsappStatusReactionsUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `","enabled":true}`},
		{"working missing flag", whatsappWorkingMessageUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `"}`},
		{"working string flag", whatsappWorkingMessageUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `","workingMessage":"no"}`},
		{"working numeric flag", whatsappWorkingMessageUpdate(a), `{"workspaceId":"` + testWhatsAppNumber + `","workingMessage":0}`},
		{"malformed json", whatsappStatusReactionsUpdate(a), `not-json`},
		{"array body", whatsappWorkingMessageUpdate(a), `[1,2]`},
		{"string body", whatsappStatusReactionsUpdate(a), `"x"`},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			whatsappStatusCallErr(t, tc.h, tc.body, "invalid_request", 400)
		})
	}

	// No rejected body reached the store: defaults still hold.
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappStatusReactions(a), `{}`)); !strings.Contains(got, `"statusReactions":true`) {
		t.Fatalf("reactions after rejected updates = %s, want default true", got)
	}
}

func TestWhatsAppStatusUnknownWorkspace404(t *testing.T) {
	a, engine, _ := whatsappStatusLinkedAdapter(t)

	whatsappStatusCallErr(t, whatsappStatusReactionsUpdate(a), `{"workspaceId":"5511999999999","statusReactions":true}`, "not_found", 404)
	whatsappStatusCallErr(t, whatsappWorkingMessageUpdate(a), `{"workspaceId":"5511999999999","workingMessage":false}`, "not_found", 404)
	if _, err := engine.WhatsAppStatusPrefs(context.Background(), "5511999999999"); err == nil {
		t.Fatal("getter for unknown workspace succeeded, want not_found")
	} else {
		whatsappWiringCheckErr(t, err, "not_found", 404)
	}
}

func TestWhatsAppStatusNilEngineHonestShapes(t *testing.T) {
	a := NewWhatsAppEngineAdapter(nil)
	for name, h := range map[string]teamapi.Handler{
		"status-reactions": whatsappStatusReactions(a),
		"working-message":  whatsappWorkingMessage(a),
	} {
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, h, `{}`)); got != `{"numbers":[]}` {
			t.Fatalf("%s list with no engine = %s, want {\"numbers\":[]}", name, got)
		}
	}
	whatsappStatusCallErr(t, whatsappStatusReactionsUpdate(a), `{"workspaceId":"5511","statusReactions":true}`, "not_found", 404)
	whatsappStatusCallErr(t, whatsappWorkingMessageUpdate(a), `{"workspaceId":"5511","workingMessage":true}`, "not_found", 404)
}

// whatsappStatusFailStore fails loads and/or saves on cue.
type whatsappStatusFailStore struct {
	loadErr error
	saveErr error
	records map[string]map[string]string
}

func (s *whatsappStatusFailStore) LoadCredentials(context.Context) (map[string]map[string]string, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := make(map[string]map[string]string, len(s.records))
	for id, values := range s.records {
		cp := make(map[string]string, len(values))
		for k, v := range values {
			cp[k] = v
		}
		out[id] = cp
	}
	return out, nil
}

func (s *whatsappStatusFailStore) SaveCredentials(_ context.Context, connectionID string, values map[string]string) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	if s.records == nil {
		s.records = map[string]map[string]string{}
	}
	cp := make(map[string]string, len(values))
	for k, v := range values {
		cp[k] = v
	}
	s.records[connectionID] = cp
	return nil
}

func (s *whatsappStatusFailStore) DeleteCredentials(context.Context, string) error { return nil }

// whatsappStatusEngineWithStore builds a bare engine (account
// inserted directly) over the given credential store.
func whatsappStatusEngineWithStore(t *testing.T, creds MessagingCredentialStore) *WhatsAppEngine {
	t.Helper()
	engine := NewWhatsAppEngine(context.Background(), WhatsAppEngineOptions{Credentials: creds})
	t.Cleanup(func() { _ = engine.Shutdown(context.Background()) })
	engine.accounts[testWhatsAppNumber] = &whatsappAccountState{workspaceID: testWhatsAppNumber, enabled: true}
	return engine
}

func TestWhatsAppStatusNoCredentialStore(t *testing.T) {
	engine := whatsappStatusEngineWithStore(t, nil)
	ctx := context.Background()

	// Reads answer the Bun defaults; writes refuse honestly instead
	// of an in-memory flag a restart would silently drop.
	prefs, err := engine.WhatsAppStatusPrefs(ctx, testWhatsAppNumber)
	if err != nil || !prefs.WorkingMessage || !prefs.StatusReactions {
		t.Fatalf("prefs with no store = %+v, %v, want defaults", prefs, err)
	}
	whatsappStatusCallErr(t, whatsappStatusReactionsUpdate(NewWhatsAppEngineAdapter(engine)),
		`{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":false}`, "unsupported", 400)
	if err := engine.SetWhatsAppWorkingMessage(ctx, testWhatsAppNumber, false); err == nil {
		t.Fatal("SetWhatsAppWorkingMessage with no store succeeded, want unsupported")
	} else {
		whatsappWiringCheckErr(t, err, "unsupported", 400)
	}
}

func TestWhatsAppStatusStoreFailures(t *testing.T) {
	ctx := context.Background()
	record := map[string]string{"workspaceId": testWhatsAppNumber, "storeId": "s1", "whatsappStoreKey": "AA=="}
	connID := messagingConnectionID(Platform("whatsapp"), testWhatsAppNumber)

	// Save failure: host_error 500, nothing silently persisted.
	saveFail := &whatsappStatusFailStore{
		saveErr: errors.New("disk full"),
		records: map[string]map[string]string{connID: record},
	}
	engine := whatsappStatusEngineWithStore(t, saveFail)
	whatsappStatusCallErr(t, whatsappStatusReactionsUpdate(NewWhatsAppEngineAdapter(engine)),
		`{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":false}`, "host_error", 500)

	// Load failure: getter host_error; the list route keeps the
	// valid shape with Bun defaults instead of failing wholesale.
	loadFail := &whatsappStatusFailStore{loadErr: errors.New("unreadable seal")}
	engine2 := whatsappStatusEngineWithStore(t, loadFail)
	if _, err := engine2.WhatsAppStatusPrefs(ctx, testWhatsAppNumber); err == nil {
		t.Fatal("getter with failing load succeeded, want host_error")
	} else {
		whatsappWiringCheckErr(t, err, "host_error", 500)
	}
	want := `{"numbers":[{"workspaceId":"` + testWhatsAppNumber + `","statusReactions":true}]}`
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappStatusReactions(NewWhatsAppEngineAdapter(engine2)), `{}`)); got != want {
		t.Fatalf("list with failing load = %s, want %s", got, want)
	}
	whatsappStatusCallErr(t, whatsappWorkingMessageUpdate(NewWhatsAppEngineAdapter(engine2)),
		`{"workspaceId":"`+testWhatsAppNumber+`","workingMessage":false}`, "host_error", 500)
}

func TestWhatsAppStatusGateHelpers(t *testing.T) {
	a, engine, _ := whatsappStatusLinkedAdapter(t)
	ctx := context.Background()

	if !engine.whatsappStatusReactionsEnabled(ctx, testWhatsAppNumber) {
		t.Fatal("reactions gate off by default, want on (Bun default)")
	}
	if !engine.whatsappPostsStatus(ctx, testWhatsAppNumber, false) {
		t.Fatal("postsStatus DM off by default, want on")
	}
	// Bun postsStatus never posts the working status to groups.
	if engine.whatsappPostsStatus(ctx, testWhatsAppNumber, true) {
		t.Fatal("postsStatus group on, want off")
	}
	// Unknown workspace: doubt keeps both behaviors on (Bun
	// `=== false` block / values-absent default).
	if !engine.whatsappStatusReactionsEnabled(ctx, "unknown-ws") {
		t.Fatal("reactions gate off for unknown workspace, want on")
	}

	whatsappCapsCall(t, whatsappStatusReactionsUpdate(a), `{"workspaceId":"`+testWhatsAppNumber+`","statusReactions":false}`)
	if engine.whatsappStatusReactionsEnabled(ctx, testWhatsAppNumber) {
		t.Fatal("reactions gate on after set false, want off")
	}
	whatsappCapsCall(t, whatsappWorkingMessageUpdate(a), `{"workspaceId":"`+testWhatsAppNumber+`","workingMessage":false}`)
	if engine.whatsappPostsStatus(ctx, testWhatsAppNumber, false) {
		t.Fatal("postsStatus DM on after working=false, want off")
	}
}

func TestWhatsAppStatusRoutes(t *testing.T) {
	want := []struct {
		pattern    string
		capability string
	}{
		{"/v1/admin/connectors/whatsapp/status-reactions", CapabilityWhatsAppStatusReactions},
		{"/v1/admin/connectors/whatsapp/status-reactions/update", CapabilityWhatsAppStatusReactions},
		{"/v1/admin/connectors/whatsapp/working-message", CapabilityWhatsAppWorkingMessage},
		{"/v1/admin/connectors/whatsapp/working-message/update", CapabilityWhatsAppWorkingMessage},
	}
	check := func(name string, routes []teamapi.Route) {
		t.Helper()
		if len(routes) != len(want) {
			t.Fatalf("%s routes = %d, want %d", name, len(routes), len(want))
		}
		for i, route := range routes {
			if route.Method != "POST" || route.Pattern != want[i].pattern || route.Capability != want[i].capability {
				t.Errorf("%s route %d = %s %s (%s), want POST %s (%s)", name, i, route.Method, route.Pattern, route.Capability, want[i].pattern, want[i].capability)
			}
			if route.Handler == nil {
				t.Errorf("%s route %s has no handler", name, route.Pattern)
			}
			if !route.Admin {
				t.Errorf("%s route %s Admin=false, want true (Bun requireAdmin)", name, route.Pattern)
			}
		}
	}
	check("WhatsAppStatusRoutes", WhatsAppStatusRoutes(nil))
	check("Service.WithWhatsAppStatus", (&Service{WhatsApp: NewWhatsAppEngineAdapter(nil)}).WithWhatsAppStatus())
	var nilSvc *Service
	check("nil Service.WithWhatsAppStatus", nilSvc.WithWhatsAppStatus())
}
