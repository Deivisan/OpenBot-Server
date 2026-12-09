package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Hermetic tests for the browser honest-empty surface
// (browser_empty.go). The shapes asserted here are the Bun headless
// host's production shapes: HeadlessBrowserHost listTabs/control/
// display empties, the route-browser.ts snapshot bodies, and the
// refuse() texts for the action routes.

func newBrowserEmptyRouter() *Router {
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	return router
}

func browserEmptyBodyText(t *testing.T, result Result) string {
	t.Helper()
	encoded, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func browserEmptyExpect(t *testing.T, result Result, status int, want string) {
	t.Helper()
	if result.Status != status {
		t.Fatalf("status %d, want %d (body %s)", result.Status, status, browserEmptyBodyText(t, result))
	}
	if body := browserEmptyBodyText(t, result); !strings.Contains(body, want) {
		t.Errorf("body = %s, want it to contain %q", body, want)
	}
}

func browserEmptyPeer(capabilities ...string) PeerContext {
	// Non-nil even when empty: the gate reads a present-but-empty
	// claim list, while a nil list means "no list carried" (local).
	claimed := make([]string, 0, len(capabilities))
	claimed = append(claimed, capabilities...)
	return PeerContext{SessionID: "s1", MemberID: "m1", Capabilities: claimed}
}

func TestBrowserEmptyUnattachedIs404(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil before attach", err)
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/v1/browser/tabs"},
		{"GET", "/v1/browser/display"},
		{"GET", "/v1/browser/control"},
		{"POST", "/v1/browser/page-state"},
		{"POST", "/v1/browser/open"},
	} {
		result := router.Dispatch(context.Background(), route.method, route.path, json.RawMessage(`{"url":"https://example.com","tabId":"t1"}`))
		if result.Status != 404 {
			t.Errorf("%s %s unattached: status %d, want 404 (body %s)", route.method, route.path, result.Status, browserEmptyBodyText(t, result))
		}
	}
	for _, capability := range router.Capabilities() {
		if strings.HasPrefix(capability, "browser-") {
			t.Errorf("capabilities announce %q before WithBrowserEmpty", capability)
		}
	}
}

// TestBrowserEmptyQueriesExactShapes pins the honest-empty answers
// byte for byte: every query is the exact JSON its Bun contract
// decoder accepts (tabs array, sessions array, tabIds/requests
// arrays, display with a null activeTabId).
func TestBrowserEmptyQueriesExactShapes(t *testing.T) {
	router := newBrowserEmptyRouter()
	cases := []struct {
		name, path, want string
	}{
		{"tabs", "/v1/browser/tabs", "[]"},
		{"control", "/v1/browser/control", `{"sessions":[]}`},
		{"display", "/v1/browser/display", `{"tabs":[],"activeTabId":null}`},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "GET", tc.path, nil)
		if result.Status != 200 {
			t.Fatalf("%s: status %d (body %s), want 200", tc.name, result.Status, browserEmptyBodyText(t, result))
		}
		if body := browserEmptyBodyText(t, result); body != tc.want {
			t.Errorf("%s body = %s, want exact %s", tc.name, body, tc.want)
		}
	}

	// The display shape must decode like decodeBrowserDisplayResponse:
	// tabs is an array and activeTabId is null (not absent, not "").
	result := router.Dispatch(context.Background(), "GET", "/v1/browser/display", nil)
	var display struct {
		Tabs        []json.RawMessage `json:"tabs"`
		ActiveTabID *string           `json:"activeTabId"`
	}
	if err := json.Unmarshal([]byte(browserEmptyBodyText(t, result)), &display); err != nil {
		t.Fatal(err)
	}
	if display.Tabs == nil || len(display.Tabs) != 0 || display.ActiveTabID != nil {
		t.Errorf("display = %+v, want empty tabs and null activeTabId", display)
	}

	postCases := []struct {
		name, path, want string
	}{
		{"page-state", "/v1/browser/page-state", `{"tabs":[]}`},
		{"user-control", "/v1/browser/user-control", `{"tabIds":[]}`},
		{"permissions", "/v1/browser/permissions", `{"requests":[]}`},
		{"http-sign-in", "/v1/browser/http-sign-in", `{"tabs":[]}`},
		{"element-notes", "/v1/browser/element-notes", `{"tabs":[]}`},
	}
	for _, tc := range postCases {
		result := router.Dispatch(context.Background(), "POST", tc.path, json.RawMessage(`{}`))
		if result.Status != 200 {
			t.Fatalf("%s: status %d (body %s), want 200", tc.name, result.Status, browserEmptyBodyText(t, result))
		}
		if body := browserEmptyBodyText(t, result); body != tc.want {
			t.Errorf("%s body = %s, want exact %s", tc.name, body, tc.want)
		}
		// A bodyless POST (nil body) reads as {} for the state routes.
		result = router.Dispatch(context.Background(), "POST", tc.path, nil)
		if result.Status != 200 {
			t.Errorf("%s with nil body: status %d, want 200", tc.name, result.Status)
		}
	}
}

// TestBrowserEmptyTabsNeverNull: the empty tab list must marshal as
// [] (a null would break the client's tabs.some/filter decoders —
// the exact crash the headless host's comment documents).
func TestBrowserEmptyTabsNeverNull(t *testing.T) {
	router := newBrowserEmptyRouter()
	for _, path := range []string{"/v1/browser/tabs", "/v1/browser/display", "/v1/browser/control"} {
		result := router.Dispatch(context.Background(), "GET", path, nil)
		if body := browserEmptyBodyText(t, result); strings.Contains(body, "null") && path != "/v1/browser/display" {
			t.Errorf("%s body = %s, want no nulls outside display.activeTabId", path, body)
		}
	}
}

func TestBrowserEmptyBaseActionRefusals(t *testing.T) {
	router := newBrowserEmptyRouter()
	refuse := func(name string) string {
		return "browser tools are not available on the headless host (" + name + ")"
	}
	cases := []struct {
		name, path, body, want string
	}{
		{"open", "/v1/browser/open", `{"url":"https://example.com","ownerThreadId":null,"ownerAgentId":null,"focus":false}`, refuse("open")},
		{"activate", "/v1/browser/activate", `{"tabId":"t1"}`, refuse("activate")},
		{"navigate back", "/v1/browser/navigate", `{"tabId":"t1","direction":"back"}`, refuse("navigate")},
		{"navigate forward", "/v1/browser/navigate", `{"tabId":"t1","direction":"forward"}`, refuse("navigate")},
		{"load", "/v1/browser/load", `{"tabId":"t1","url":"https://example.com"}`, refuse("loadUrl")},
		{"reload", "/v1/browser/reload", `{"tabId":"t1"}`, refuse("reload")},
		{"close", "/v1/browser/close", `{"tabId":"t1"}`, refuse("close")},
		{"preview", "/v1/browser/preview", `{"tabId":"t1"}`, refuse("capturePreview")},
		{"visible", "/v1/browser/visible", `{"visible":true}`, refuse("setVisible")},
		{"visible bounds", "/v1/browser/visible", `{"visible":false,"bounds":{"x":0,"y":0,"width":800,"height":600}}`, refuse("setVisible")},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "POST", tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 500, tc.want)
	}
}

func TestBrowserEmptyBaseValidationPrecedesRefusal(t *testing.T) {
	router := newBrowserEmptyRouter()
	cases := []struct {
		name, path, body, want string
	}{
		{"open bad focus", "/v1/browser/open", `{"url":"https://example.com","focus":"yes"}`, "focus must be a boolean."},
		{"open missing url", "/v1/browser/open", `{"focus":false}`, "url is required."},
		{"open blank url", "/v1/browser/open", `{"url":"  "}`, "url is required."},
		{"activate missing tabId", "/v1/browser/activate", `{}`, "tabId is required."},
		{"navigate bad direction", "/v1/browser/navigate", `{"tabId":"t1","direction":"sideways"}`, "Invalid browser navigation direction."},
		{"navigate missing direction", "/v1/browser/navigate", `{"tabId":"t1"}`, "direction is required."},
		{"load missing url", "/v1/browser/load", `{"tabId":"t1"}`, "url is required."},
		{"visible missing flag", "/v1/browser/visible", `{}`, "visible is required."},
		{"visible non-bool flag", "/v1/browser/visible", `{"visible":"true"}`, "visible is required."},
		{"visible bad bounds", "/v1/browser/visible", `{"visible":true,"bounds":{"x":0,"y":0,"width":"800","height":600}}`, "Invalid browser bounds."},
		{"not an object", "/v1/browser/activate", `["t1"]`, "A valid JSON object is required."},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "POST", tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 400, tc.want)
	}
}

// TestBrowserEmptyCapabilityGates mirrors route-browser.ts: a peer
// whose claimed capabilities lack the family capability gets the
// family's fixed 400 text before any body handling; base routes are
// ungated.
func TestBrowserEmptyCapabilityGates(t *testing.T) {
	router := newBrowserEmptyRouter()
	cases := []struct {
		name, path, body, want string
	}{
		{"user-control state", "/v1/browser/user-control", `{}`, browserEmptyUserControlUnsupportedText},
		{"user-control take", "/v1/browser/user-control/take", `{"tabId":"t1"}`, browserEmptyUserControlUnsupportedText},
		{"teach start", "/v1/browser/teach/start", `{"tabId":"t1"}`, browserEmptyTeachUnsupportedText},
		{"teach stop", "/v1/browser/teach/stop", `{"tabId":"t1","save":true}`, browserEmptyTeachUnsupportedText},
		{"page-state", "/v1/browser/page-state", `{}`, browserEmptyStopUnsupportedText},
		{"page stop", "/v1/browser/stop", `{"tabId":"t1"}`, browserEmptyStopUnsupportedText},
		{"permissions", "/v1/browser/permissions", `{}`, browserEmptyPermissionsUnsupportedText},
		{"permissions answer", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":false}`, browserEmptyPermissionsUnsupportedText},
		{"http-sign-in", "/v1/browser/http-sign-in", `{}`, browserEmptyHttpSignInUnsupportedText},
		{"http-sign-in answer", "/v1/browser/http-sign-in/answer", `{"tabId":"t1","cancel":true}`, browserEmptyHttpSignInUnsupportedText},
		{"element-notes", "/v1/browser/element-notes", `{}`, browserEmptyElementNotesUnavailableText},
		{"sign-in", "/v1/browser/sign-in", `{"tabId":"t1","cookies":[]}`, browserEmptySignInUnsupportedText},
		{"sign-in storage", "/v1/browser/sign-in/storage", `{"tabId":"t1","cookies":[],"storage":null}`, browserEmptySignInUnsupportedText},
	}
	// A peer with an empty (but present) capability list, and a peer
	// claiming an unrelated capability, are both gated.
	for _, peer := range []PeerContext{
		browserEmptyPeer(),
		browserEmptyPeer("some-other-v1"),
	} {
		for _, tc := range cases {
			result := router.DispatchPeer(context.Background(), "POST", tc.path, peer, json.RawMessage(tc.body))
			browserEmptyExpect(t, result, 400, tc.want)
		}
		// Base routes carry no gate.
		result := router.DispatchPeer(context.Background(), "GET", "/v1/browser/tabs", peer, nil)
		browserEmptyExpect(t, result, 200, "[]")
		result = router.DispatchPeer(context.Background(), "POST", "/v1/browser/activate", peer, json.RawMessage(`{"tabId":"t1"}`))
		browserEmptyExpect(t, result, 500, "browser tools are not available on the headless host (activate)")
	}
	// A peer claiming the family capability passes the gate.
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser/user-control", browserEmptyPeer(BrowserUserControlCapability), json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 200, `{"tabIds":[]}`)
}

func TestBrowserEmptyOptionalActionsRefuse(t *testing.T) {
	router := newBrowserEmptyRouter()
	refuse := func(name string) string {
		return "browser tools are not available on the headless host (" + name + ")"
	}
	cases := []struct {
		name, path, body, want string
	}{
		{"take control", "/v1/browser/user-control/take", `{"tabId":"t1"}`, refuse("takeUserControl")},
		{"teach start", "/v1/browser/teach/start", `{"tabId":"t1"}`, refuse("startTeach")},
		{"teach stop", "/v1/browser/teach/stop", `{"tabId":"t1","save":true}`, refuse("stopTeach")},
		{"page stop", "/v1/browser/stop", `{"tabId":"t1"}`, refuse("stop")},
		{"permission answer with location", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":true,"location":{"latitude":-23.5,"longitude":-46.6,"accuracyMeters":null}}`, refuse("answerPermission")},
		{"permission deny", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":false}`, refuse("answerPermission")},
		{"http sign-in cancel", "/v1/browser/http-sign-in/answer", `{"tabId":"t1","cancel":true}`, refuse("answerHttpSignIn")},
		{"http sign-in credentials", "/v1/browser/http-sign-in/answer", `{"tabId":"t1","username":"u","password":"p"}`, refuse("answerHttpSignIn")},
		{"element notes change stop", "/v1/browser/element-notes/change", `{"tabId":"t1","kind":"stop"}`, refuse("changeElementNotes")},
		{"element notes change start", "/v1/browser/element-notes/change", `{"tabId":"t1","kind":"start","labels":{"placeholder":"p","add":"a","save":"s","remove":"r","close":"c","parent":"pa","openNote":"o"}}`, refuse("changeElementNotes")},
		{"element notes take", "/v1/browser/element-notes/take", `{"tabId":"t1"}`, refuse("takeElementNotes")},
		{"sign-in import", "/v1/browser/sign-in", `{"tabId":"t1","cookies":[{"name":"a","value":"b","domain":"example.com","path":"/","secure":true,"httpOnly":false,"sameSite":"lax","expirationDate":null}]}`, refuse("importSignIn")},
		{"sign-in storage import", "/v1/browser/sign-in/storage", `{"tabId":"t1","cookies":[],"storage":{"origin":"https://example.com","entries":[{"name":"k","value":"v"}]}}`, refuse("importSignIn")},
		{"sign-in storage null", "/v1/browser/sign-in/storage", `{"tabId":"t1","cookies":[],"storage":null}`, refuse("importSignIn")},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "POST", tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 500, tc.want)
	}

	// Release is the one action that does NOT refuse: Bun never runs
	// the release Effect and answers the empty snapshot.
	result := router.Dispatch(context.Background(), "POST", "/v1/browser/user-control/release", json.RawMessage(`{"tabId":"t1"}`))
	if result.Status != 200 {
		t.Fatalf("release: status %d (body %s), want 200", result.Status, browserEmptyBodyText(t, result))
	}
	if body := browserEmptyBodyText(t, result); body != `{"tabIds":[]}` {
		t.Errorf("release body = %s, want exactly %s", body, `{"tabIds":[]}`)
	}
}

func TestBrowserEmptyOptionalValidation(t *testing.T) {
	router := newBrowserEmptyRouter()
	cases := []struct {
		name, path, body, want string
	}{
		{"teach stop missing save", "/v1/browser/teach/stop", `{"tabId":"t1"}`, "save is required."},
		{"teach start extra key", "/v1/browser/teach/start", `{"tabId":"t1","save":true}`, "Invalid browser teach request."},
		{"page stop extra key", "/v1/browser/stop", `{"tabId":"t1","direction":"back"}`, "Invalid browser page state request."},
		{"permission allow without location", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":true}`, browserEmptyLocationRequiredText},
		{"permission bad allow", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":"yes"}`, "Invalid browser permission answer."},
		{"permission location without allow", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":false,"location":{"latitude":0,"longitude":0,"accuracyMeters":null}}`, "Invalid browser permission answer."},
		{"permission latitude out of range", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":true,"location":{"latitude":91,"longitude":0,"accuracyMeters":null}}`, "Invalid browser permission answer."},
		{"permission always without allow", "/v1/browser/permissions/answer", `{"tabId":"t1","requestId":"r1","allow":false,"always":true}`, "Invalid browser permission answer."},
		{"http answer cancel plus credentials", "/v1/browser/http-sign-in/answer", `{"tabId":"t1","cancel":true,"username":"u","password":"p"}`, "Invalid browser HTTP sign-in answer."},
		{"http answer missing password", "/v1/browser/http-sign-in/answer", `{"tabId":"t1","username":"u"}`, "Invalid browser HTTP sign-in answer."},
		{"notes change bad kind", "/v1/browser/element-notes/change", `{"tabId":"t1","kind":"explode"}`, "Invalid browser element notes request."},
		{"notes change start missing labels", "/v1/browser/element-notes/change", `{"tabId":"t1","kind":"start"}`, "Invalid browser element notes request."},
		{"notes change remove missing noteId", "/v1/browser/element-notes/change", `{"tabId":"t1","kind":"remove"}`, "Invalid browser element notes request."},
		{"sign-in bad sameSite", "/v1/browser/sign-in", `{"tabId":"t1","cookies":[{"name":"a","value":"b","domain":"example.com","path":"/","secure":true,"httpOnly":false,"sameSite":"sometimes","expirationDate":null}]}`, "Invalid browser sign-in request."},
		{"sign-in missing cookies", "/v1/browser/sign-in", `{"tabId":"t1"}`, "Invalid browser sign-in request."},
		{"storage bad origin", "/v1/browser/sign-in/storage", `{"tabId":"t1","cookies":[],"storage":{"origin":"https://example.com/path","entries":[]}}`, "Invalid browser sign-in storage."},
		{"storage missing storage key", "/v1/browser/sign-in/storage", `{"tabId":"t1","cookies":[]}`, "Invalid browser sign-in request."},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "POST", tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 400, tc.want)
	}
}

func TestBrowserEmptySecretRoutes(t *testing.T) {
	router := newBrowserEmptyRouter()
	submit := `{"requestId":"req-1","agentId":"a1","decision":"submit","secret":"hunter2"}`

	// respond with the handoff claim: validated, then inactive 409 —
	// no secret request can be pending on this host.
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond", browserEmptyPeer(BrowserSecretHandoffCapability), json.RawMessage(submit))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond", browserEmptyPeer(BrowserSecretHandoffCapability), json.RawMessage(`{"requestId":7,"agentId":"a1","decision":"cancel"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)

	// Without the handoff claim: the secure-auth unsupported text.
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond", browserEmptyPeer(), json.RawMessage(submit))
	browserEmptyExpect(t, result, 400, browserEmptySecureAuthUnsupportedText)

	// respond-and-save additionally needs the vault claim.
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", browserEmptyPeer(BrowserSecretHandoffCapability), json.RawMessage(submit))
	browserEmptyExpect(t, result, 400, browserEmptyVaultUnsupportedText)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability), json.RawMessage(submit))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)

	// Malformed answers are rejected before the inactive answer.
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond", browserEmptyPeer(BrowserSecretHandoffCapability), json.RawMessage(`{"requestId":"r1","agentId":"a1","decision":"submit"}`))
	browserEmptyExpect(t, result, 400, "Invalid secure authentication response.")
}

func TestBrowserEmptyViewUnavailable(t *testing.T) {
	router := newBrowserEmptyRouter()
	cases := []struct{ method, path, body string }{
		{"POST", "/v1/browser/view/sessions", `{"tabId":"t1"}`},
		{"DELETE", "/v1/browser/view/sessions/s1", ``},
		{"GET", "/v1/browser/view/sessions/s1/stream", ``},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), tc.method, tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 404, browserEmptyViewUnavailableText)
	}
}

// TestBrowserEmptyAnnouncesServedOnly pins the announcement policy:
// everything Bun headless announces is announced once the honest
// host is attached, browser-secret-vault-v1 stays unannounced (Go
// vault gate), and the ELECTRON-ONLY modules plus vault-skip are
// never announced nor served.
func TestBrowserEmptyAnnouncesServedOnly(t *testing.T) {
	router := newBrowserEmptyRouter()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil (announced routes are served)", err)
	}
	announced := map[string]bool{}
	for _, capability := range router.Capabilities() {
		announced[capability] = true
	}
	for _, capability := range []string{
		BrowserNavigationCapability,
		BrowserUserControlCapability,
		BrowserTeachCapability,
		BrowserPageStateCapability,
		BrowserPermissionsCapability,
		BrowserHttpSignInCapability,
		BrowserElementNotesCapability,
		BrowserSignInCapability,
		BrowserSignInStorageCapability,
		BrowserSecretHandoffCapability,
		BrowserViewCapability,
		BrowserViewFramePointCapability,
		BrowserViewClipboardCapability,
		BrowserViewCursorCapability,
		BrowserViewViewportCapability,
		BrowserViewFrameSizeCapability,
		BrowserViewContextMenuCapability,
		BrowserViewPageCopyCapability,
		BrowserViewDialogCapability,
	} {
		if !announced[capability] {
			t.Errorf("capabilities = %v, want %q announced", router.Capabilities(), capability)
		}
	}
	for _, capability := range []string{
		BrowserSecretVaultCapability,
		"browser-vault-skip-v1",
		"browser-profiles-v1",
		"browser-profiles-events-v1",
		"browser-proxies-v1",
		"browser-egress-v1",
		"client-browser-v1",
	} {
		if announced[capability] {
			t.Errorf("capabilities announce %q, want it unannounced", capability)
		}
	}

	// The ELECTRON-ONLY surfaces are not served at all.
	for _, route := range []struct{ method, path string }{
		{"POST", "/v1/admin/browser-profiles"},
		{"POST", "/v1/admin/browser-profiles/create"},
		{"POST", "/v1/admin/browser-proxies/save"},
		{"POST", "/v1/client-browser/presence"},
	} {
		result := router.Dispatch(context.Background(), route.method, route.path, json.RawMessage(`{}`))
		if result.Status != 404 {
			t.Errorf("%s %s: status %d, want 404 (electron-only, excluded)", route.method, route.path, result.Status)
		}
	}
}

func TestBrowserEmptyAttachIsIdempotent(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	first := router.WithBrowserEmpty()
	second := router.WithBrowserEmpty()
	if len(first) == 0 || len(second) != len(first) {
		t.Fatalf("announced %v then %v, want the same non-empty list", first, second)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v after double attach, want nil", err)
	}
	result := router.Dispatch(context.Background(), "GET", "/v1/browser/tabs", nil)
	browserEmptyExpect(t, result, 200, "[]")
}
