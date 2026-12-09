package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"strings"
)

// Browser honest-empty surface — the parity target for the 12 MISSING
// browser modules of docs/go-parity-inventory.md §6 (browser rows),
// §10 runner-up and §11 L6 first item.
//
// The Bun headless host registers HeadlessBrowserHost
// (packages/server-headless/src/headless-browser-host.ts): on a host
// with no Chromium and no display, every browser *action* refuses with
// `browser tools are not available on the headless host (<name>)` and
// every browser *query* answers an honest empty state — `listTabs()`
// is [], `getControlState()` is {"sessions":[]} and
// `getDisplayState()` is {"tabs":[],"activeTabId":null} (the shapes
// route-browser.ts serves at GET /v1/browser/tabs|control|display).
// Parity for the Go host is the same honest-empty producer surface,
// NOT a real browser: this file serves the base browser routes and
// the optional-route families of route-browser.ts
// (src/main/team-api/route-browser.ts at the pin) plus the secret
// handoff routes of route-agents.ts, with the headless host's
// refusals and empty answers.
//
// The four ELECTRON-ONLY browser modules of inventory §7
// (browser-profiles, browser-profiles-events, browser-proxies,
// browser-egress) and client-browser-v1 are deliberately NOT served
// here: Bun headless gates them off (browserProfiles/clientBrowser
// options never passed, #servedCapabilities in team-api-server.ts)
// and no honest-empty producer exists for them. Their routes keep
// answering 404 in this host.
//
// Announcement policy (mirror Bun #servedCapabilities):
//   - Bun announces every browser capability below because none has a
//     special filter (fallthrough `return true`), EXCEPT
//     browser-secret-vault-v1, announced only when the vault option
//     is present. The headless host passes a vault, so Bun announces
//     it; the Go vault surface itself (vault-v1..v4) is not yet
//     announced in this host, so browser-secret-vault-v1 is served
//     honestly but stays UNANNOUNCED here (PARTIAL, like
//     agent-memory-source-v1) until the vault lane lands. Its sibling
//     browser-secret-handoff (no gate in Bun) is announced.
//   - The browser-view sub-capabilities (frame-point, clipboard,
//     cursor, viewport, frame-size, context-menu, page-copy, dialog)
//     are stream-negotiation markers with no HTTP routes of their
//     own; Bun announces them by fallthrough even though headless
//     passes no browserView (the session routes then answer
//     browserViewUnavailable). Same here: announced, routes answer
//     the unavailable text.
//   - browser-vault-skip-v1 is NOT announced: it has no HTTP routes
//     and its producer is a projection over pending browser-takeover
//     requests (restoreBrowserVaultSkip) in the turn/pending-inputs
//     pipeline, which emits no such requests yet (pending_inputs.go
//     hardcodes isSecret false). Announcing it would advertise a
//     projection this host cannot make; it stays with that lane.
//
// Gating mirrors route-browser.ts: the optional families refuse with
// their fixed 400 source text when the peer's claimed capabilities do
// not include the family capability (checked before the body is
// read). The Go frame adaptation follows the voice-transcription
// lane: a peer arriving without a capability list (local socket /
// in-process Dispatch) skips the claim check, because the bridge
// always carries the list for remote peers. Base routes
// (tabs/display/control and the open/activate/... actions) have no
// capability gate in Bun and none here.
//
// Refusal mapping: a headless action refusal is a plain Error in Bun,
// which its HTTP layer catches as a 500 with the masked
// "Request failed." text; the Go dispatcher precedent for service
// refusals (turns.go/turn_retry.go) is a 500 `host_error` carrying
// the producer's exact message. The parity target here is the
// producer text, so handlers answer 500 `host_error` with the exact
// `browser tools are not available on the headless host (<name>)`
// message (deviation from Bun's transport masking, noted). Validation
// that Bun runs before the host call (focus/direction/url/tabId,
// bounds, contract decoders) still answers first, with the Bun route
// texts; contract-decoder throws that Bun surfaces as masked 500s
// answer 400 with the decoder text (the Go lanes' usual mapping).
//
// Two route-structure subtleties are preserved:
//   - user-control release calls the host's releaseUserControl
//     Effect but route-browser.ts never runs it (no runCauseEffect),
//     then answers the tabIds snapshot: {"tabIds":[]} here, not a
//     refusal. Take DOES run it and refuses.
//   - teach stop / page-state stop / permissions answer / http-sign-
//     in answer / element-notes change+take / sign-in import(s) call
//     BrowserHost methods the headless class does not implement;
//     the Go host refuses them with the same patterned text
//     (startTeach, stopTeach, stop, answerPermission,
//     answerHttpSignIn, changeElementNotes, takeElementNotes,
//     importSignIn), matching Bun's 500 outcome class.
//
// The secret handoff routes (route-agents.ts) answer the headless
// outcome: no browser-secret request can be pending on a host whose
// browser host refuses beginTakeover, so every well-formed answer is
// inactive — 409 "This secure authentication request is no longer
// active." (Bun inactiveAsConflict). Bun's requireRequestAgent 404
// for an unknown agent is not reproduced (this attach carries no
// store; noted deviation — the answer is inactive either way).

// Capability names (the pinned browser contracts).
const (
	BrowserNavigationCapability      = "browser-navigation"
	BrowserUserControlCapability     = "browser-user-control"
	BrowserTeachCapability           = "browser-teach-v1"
	BrowserPageStateCapability       = "browser-page-state"
	BrowserPermissionsCapability     = "browser-permissions"
	BrowserHttpSignInCapability      = "browser-http-sign-in"
	BrowserElementNotesCapability    = "browser-element-notes"
	BrowserSignInCapability          = "browser-sign-in"
	BrowserSignInStorageCapability   = "browser-sign-in-storage-v1"
	BrowserSecretVaultCapability     = "browser-secret-vault-v1"
	BrowserSecretHandoffCapability   = "browser-secret-handoff"
	BrowserViewCapability            = "browser-view"
	BrowserViewFramePointCapability  = "browser-view-frame-point"
	BrowserViewClipboardCapability   = "browser-view-clipboard"
	BrowserViewCursorCapability      = "browser-view-cursor"
	BrowserViewViewportCapability    = "browser-view-viewport"
	BrowserViewFrameSizeCapability   = "browser-view-frame-size"
	BrowserViewContextMenuCapability = "browser-view-context-menu"
	BrowserViewPageCopyCapability    = "browser-view-page-copy-v1"
	BrowserViewDialogCapability      = "browser-view-dialog-v1"
)

// Fixed route texts (Bun source texts, error.backend.* / error.team.*
// in packages/i18n/src/messages/en).
const (
	browserEmptyUserControlUnsupportedText  = "This remote host does not support taking control of a browser tab."
	browserEmptyTeachUnsupportedText        = "This remote host does not support the recording of a task."
	browserEmptyStopUnsupportedText         = "This remote host cannot stop a page load."
	browserEmptyPermissionsUnsupportedText  = "This remote host cannot answer location requests."
	browserEmptyLocationRequiredText        = "Send the location of the device to allow the request."
	browserEmptyHttpSignInUnsupportedText   = "This remote host cannot take a site sign-in."
	browserEmptyElementNotesUnavailableText = "Notes on page elements are not available on this tab or host."
	browserEmptySignInUnsupportedText       = "This remote host cannot take a sign-in from this computer."
	browserEmptyViewUnavailableText         = "The live browser view is unavailable."
	browserEmptySecureAuthUnsupportedText   = "Secure authentication is not supported by this client."
	browserEmptyVaultUnsupportedText        = "This server cannot open its Vault from here. Update OpenBot on the host."
	browserEmptyAuthInactiveText            = "This secure authentication request is no longer active."
	browserEmptyInvalidJSONText             = "A valid JSON object is required."
)

// Wire limits (INPUT_LIMITS in packages/contracts/src/input-limits.ts
// and the browser contract modules).
const (
	browserEmptyIdentifierLimit   = 128
	browserEmptyURLLimit          = 8_192
	browserEmptyLocationAccuracy  = 100_000
	browserEmptyHttpUsernameLimit = 1024
	browserEmptyHttpPasswordLimit = 4096
	browserEmptySecretLimit       = 4096
	browserEmptyLabelTextLimit    = 120
	browserEmptyCookieTextLimit   = 4096
	browserEmptyCookieDomainLimit = 253
	browserEmptyCookiePathLimit   = 1024
	browserEmptyCookieCountLimit  = 150
	browserEmptyStorageTextLimit  = 256 * 1024
	browserEmptyStorageEntryLimit = 1000
	browserEmptyOriginLimit       = 300
)

// WithBrowserEmpty attaches the honest-empty browser surface (base
// routes + optional families + secret handoff + view sessions) and
// announces the capabilities Bun headless announces (see the policy
// above; browser-secret-vault-v1 stays unannounced). Call it once at
// startup, after NewRouter. It is self-contained: it appends routes
// and manifest entries the core table does not declare and fills the
// handler of any declared-but-unserved browser route. Until it is
// called the routes do not exist and answer 404 (the table declares
// no browser routes). It returns the capability names it announced,
// for the daemon to log.
func (r *Router) WithBrowserEmpty() []string {
	routes := []Route{
		// Base protocol routes (TEAM_API_ROUTES.browser): tabs,
		// display and control are queries; the rest are actions the
		// headless host refuses. No capability gate in Bun.
		{Method: "GET", Pattern: "/v1/browser/tabs", Capability: BrowserNavigationCapability, Handler: browserEmptyTabs},
		{Method: "GET", Pattern: "/v1/browser/display", Capability: BrowserNavigationCapability, Handler: browserEmptyDisplay},
		{Method: "GET", Pattern: "/v1/browser/control", Handler: browserEmptyControl},
		{Method: "POST", Pattern: "/v1/browser/open", Handler: browserEmptyOpen},
		{Method: "POST", Pattern: "/v1/browser/activate", Handler: browserEmptyTabAction("activate")},
		{Method: "POST", Pattern: "/v1/browser/navigate", Handler: browserEmptyNavigate},
		{Method: "POST", Pattern: "/v1/browser/load", Capability: BrowserNavigationCapability, Handler: browserEmptyLoad},
		{Method: "POST", Pattern: "/v1/browser/reload", Handler: browserEmptyTabAction("reload")},
		{Method: "POST", Pattern: "/v1/browser/close", Handler: browserEmptyTabAction("close")},
		{Method: "POST", Pattern: "/v1/browser/preview", Handler: browserEmptyTabAction("capturePreview")},
		{Method: "POST", Pattern: "/v1/browser/visible", Handler: browserEmptyVisible},
		// browser-user-control (POST state/take/release).
		{Method: "POST", Pattern: "/v1/browser/user-control", Capability: BrowserUserControlCapability, Handler: browserEmptyUserControlState},
		{Method: "POST", Pattern: "/v1/browser/user-control/take", Capability: BrowserUserControlCapability, Handler: browserEmptyUserControlTake},
		{Method: "POST", Pattern: "/v1/browser/user-control/release", Capability: BrowserUserControlCapability, Handler: browserEmptyUserControlRelease},
		// browser-teach-v1 (POST start/stop).
		{Method: "POST", Pattern: "/v1/browser/teach/start", Capability: BrowserTeachCapability, Handler: browserEmptyTeachStart},
		{Method: "POST", Pattern: "/v1/browser/teach/stop", Capability: BrowserTeachCapability, Handler: browserEmptyTeachStop},
		// browser-page-state (POST state/stop).
		{Method: "POST", Pattern: "/v1/browser/page-state", Capability: BrowserPageStateCapability, Handler: browserEmptyPageState},
		{Method: "POST", Pattern: "/v1/browser/stop", Capability: BrowserPageStateCapability, Handler: browserEmptyPageStop},
		// browser-permissions (POST state/answer).
		{Method: "POST", Pattern: "/v1/browser/permissions", Capability: BrowserPermissionsCapability, Handler: browserEmptyPermissionsState},
		{Method: "POST", Pattern: "/v1/browser/permissions/answer", Capability: BrowserPermissionsCapability, Handler: browserEmptyPermissionsAnswer},
		// browser-http-sign-in (POST state/answer).
		{Method: "POST", Pattern: "/v1/browser/http-sign-in", Capability: BrowserHttpSignInCapability, Handler: browserEmptyHttpSignInState},
		{Method: "POST", Pattern: "/v1/browser/http-sign-in/answer", Capability: BrowserHttpSignInCapability, Handler: browserEmptyHttpSignInAnswer},
		// browser-element-notes (POST state/change/take).
		{Method: "POST", Pattern: "/v1/browser/element-notes", Capability: BrowserElementNotesCapability, Handler: browserEmptyElementNotesState},
		{Method: "POST", Pattern: "/v1/browser/element-notes/change", Capability: BrowserElementNotesCapability, Handler: browserEmptyElementNotesChange},
		{Method: "POST", Pattern: "/v1/browser/element-notes/take", Capability: BrowserElementNotesCapability, Handler: browserEmptyElementNotesTake},
		// browser-sign-in / browser-sign-in-storage-v1 (POST import).
		{Method: "POST", Pattern: "/v1/browser/sign-in", Capability: BrowserSignInCapability, Handler: browserEmptySignInImport},
		{Method: "POST", Pattern: "/v1/browser/sign-in/storage", Capability: BrowserSignInStorageCapability, Handler: browserEmptySignInStorageImport},
		// browser-secret-handoff / browser-secret-vault-v1
		// (route-agents.ts): every well-formed answer is inactive.
		{Method: "POST", Pattern: "/v1/browser-secrets/respond", Capability: BrowserSecretHandoffCapability, Handler: browserEmptySecretRespond(false)},
		{Method: "POST", Pattern: "/v1/browser-secrets/respond-and-save", Capability: BrowserSecretVaultCapability, Handler: browserEmptySecretRespond(true)},
		// browser-view: no browserView gateway on this host.
		{Method: "POST", Pattern: "/v1/browser/view/sessions", Capability: BrowserViewCapability, Handler: browserEmptyViewUnavailable},
		{Method: "DELETE", Pattern: "/v1/browser/view/sessions/{sessionId}", Capability: BrowserViewCapability, Handler: browserEmptyViewUnavailable},
		{Method: "GET", Pattern: "/v1/browser/view/sessions/{sessionId}/stream", Capability: BrowserViewCapability, Handler: browserEmptyViewUnavailable},
	}
	defs := []CapabilityDef{
		{Name: BrowserNavigationCapability, Routes: []RouteRef{
			{Method: "GET", Path: "/v1/browser/tabs"},
			{Method: "GET", Path: "/v1/browser/display"},
			{Method: "POST", Path: "/v1/browser/load"},
		}, Announced: true},
		{Name: BrowserUserControlCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/user-control"},
			{Method: "POST", Path: "/v1/browser/user-control/take"},
			{Method: "POST", Path: "/v1/browser/user-control/release"},
		}, Announced: true},
		{Name: BrowserTeachCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/teach/start"},
			{Method: "POST", Path: "/v1/browser/teach/stop"},
		}, Announced: true},
		{Name: BrowserPageStateCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/page-state"},
			{Method: "POST", Path: "/v1/browser/stop"},
		}, Announced: true},
		{Name: BrowserPermissionsCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/permissions"},
			{Method: "POST", Path: "/v1/browser/permissions/answer"},
		}, Announced: true},
		{Name: BrowserHttpSignInCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/http-sign-in"},
			{Method: "POST", Path: "/v1/browser/http-sign-in/answer"},
		}, Announced: true},
		{Name: BrowserElementNotesCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/element-notes"},
			{Method: "POST", Path: "/v1/browser/element-notes/change"},
			{Method: "POST", Path: "/v1/browser/element-notes/take"},
		}, Announced: true},
		{Name: BrowserSignInCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/sign-in"},
		}, Announced: true},
		{Name: BrowserSignInStorageCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/sign-in/storage"},
		}, Announced: true},
		{Name: BrowserSecretHandoffCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser-secrets/respond"},
		}, Announced: true},
		// Served but unannounced: Bun gates this capability on the
		// vault option, and the Go vault surface is not announced
		// yet (see the header policy).
		{Name: BrowserSecretVaultCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser-secrets/respond-and-save"},
		}, Announced: false},
		{Name: BrowserViewCapability, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/browser/view/sessions"},
			{Method: "DELETE", Path: "/v1/browser/view/sessions/{sessionId}"},
			{Method: "GET", Path: "/v1/browser/view/sessions/{sessionId}/stream"},
		}, Announced: true},
		// Stream-negotiation markers: no HTTP routes of their own.
		{Name: BrowserViewFramePointCapability, Announced: true},
		{Name: BrowserViewClipboardCapability, Announced: true},
		{Name: BrowserViewCursorCapability, Announced: true},
		{Name: BrowserViewViewportCapability, Announced: true},
		{Name: BrowserViewFrameSizeCapability, Announced: true},
		{Name: BrowserViewContextMenuCapability, Announced: true},
		{Name: BrowserViewPageCopyCapability, Announced: true},
		{Name: BrowserViewDialogCapability, Announced: true},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range routes {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				found = true
				r.routes[i].Capability = route.Capability
				r.routes[i].Handler = route.Handler
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}
	announced := []string{}
	for _, def := range defs {
		found := false
		for i := range r.defs {
			if r.defs[i].Name == def.Name {
				found = true
				if def.Announced {
					r.defs[i].Announced = true
				}
			}
		}
		if !found {
			r.defs = append(r.defs, def)
		}
		if def.Announced {
			announced = append(announced, def.Name)
		}
	}
	return announced
}

// --- shared gate / refusal / body helpers ----------------------------------

// browserEmptyCapGate mirrors the route-browser.ts capability check:
// when the peer carries a claimed-capability list and it does not
// include the family capability, the route answers 400 with the
// family's fixed unsupported text. A nil list (local socket /
// in-process Dispatch) skips the check (the voice lane's Go-frame
// adaptation).
func browserEmptyCapGate(req Request, capability, unsupportedText string) error {
	if req.Peer.Capabilities == nil {
		return nil
	}
	for _, claimed := range req.Peer.Capabilities {
		if claimed == capability {
			return nil
		}
	}
	return errUnsupported(unsupportedText)
}

// browserEmptyRefuse is the HeadlessBrowserHost refusal: the exact
// producer text at 500 `host_error` (see the header mapping note).
func browserEmptyRefuse(name string) error {
	return &Error{
		Code:    "host_error",
		Message: "browser tools are not available on the headless host (" + name + ")",
		Status:  500,
	}
}

// browserEmptyInactive is the secret-handoff outcome: no pending
// browser-secret request can exist on this host, so every
// well-formed answer is inactive (Bun inactiveAsConflict, 409).
func browserEmptyInactive() error {
	return &Error{Code: "conflict", Message: browserEmptyAuthInactiveText, Status: 409}
}

// browserEmptyObject decodes a request body as a JSON object. An
// empty body counts as {} (admin routes take an empty body); invalid
// JSON or a non-object answers the Bun readJson 400 text.
func browserEmptyObject(body json.RawMessage) (map[string]json.RawMessage, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, errInvalid(browserEmptyInvalidJSONText)
	}
	return raw, nil
}

// browserEmptyStringField mirrors Bun stringField: required,
// non-blank, at most limit UTF-16 units, with its exact texts.
func browserEmptyStringField(raw map[string]json.RawMessage, key string, limit int) (string, error) {
	encoded, ok := raw[key]
	if !ok {
		return "", errInvalid(key + " is required.")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || strings.TrimSpace(value) == "" {
		return "", errInvalid(key + " is required.")
	}
	if utf16Len(value) > limit {
		return "", errInvalid(key + " is too long.")
	}
	return value, nil
}

// browserEmptyTabID reads the tabId field the way route-browser.ts
// does (stringField with the identifier limit; the hidden-tab check
// never fires on an empty tab list).
func browserEmptyTabID(raw map[string]json.RawMessage) (string, error) {
	return browserEmptyStringField(raw, "tabId", browserEmptyIdentifierLimit)
}

// browserEmptyNullableString mirrors Bun nullableString: absent,
// null and "" read as no value.
func browserEmptyNullableString(raw map[string]json.RawMessage, key string) (*string, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " must be a string.")
	}
	if value == "" {
		return nil, nil
	}
	if utf16Len(value) > browserEmptyIdentifierLimit {
		return nil, errInvalid(key + " is too long.")
	}
	return &value, nil
}

// browserEmptyBoolValue reports whether the encoded value is a JSON
// boolean, and its value. Null is not a boolean.
func browserEmptyBoolValue(encoded json.RawMessage) (bool, bool) {
	switch string(encoded) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// browserEmptyIdentifierValue mirrors the contracts' identifier
// decoder: a string of 1..128 UTF-16 units.
func browserEmptyIdentifierValue(encoded json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", false
	}
	if value == "" || utf16Len(value) > browserEmptyIdentifierLimit {
		return "", false
	}
	return value, true
}

// browserEmptyBoundedStringValue mirrors the contracts' string(limit)
// decoder.
func browserEmptyBoundedStringValue(encoded json.RawMessage, limit int) (string, bool) {
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", false
	}
	if utf16Len(value) > limit {
		return "", false
	}
	return value, true
}

// browserEmptyNumberValue reads a finite JSON number.
func browserEmptyNumberValue(encoded json.RawMessage) (float64, bool) {
	if string(encoded) == "null" {
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(encoded, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

// browserEmptyKeysSubset reports whether every key of raw is in the
// allowed set (the exact-key checks the Bun decoders add on top of
// the lenient fields()).
func browserEmptyKeysSubset(raw map[string]json.RawMessage, allowed ...string) bool {
	set := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		set[key] = true
	}
	for key := range raw {
		if !set[key] {
			return false
		}
	}
	return true
}

// --- base routes -------------------------------------------------------------

func browserEmptyTabs(_ context.Context, _ Request) (Result, error) {
	return Result{Status: 200, Body: json.RawMessage("[]")}, nil
}

func browserEmptyDisplay(_ context.Context, _ Request) (Result, error) {
	// decodeBrowserDisplayResponse (browser-navigation-v1.ts): tabs
	// array + activeTabId null or identifier.
	return Result{Status: 200, Body: json.RawMessage(`{"tabs":[],"activeTabId":null}`)}, nil
}

func browserEmptyControl(_ context.Context, _ Request) (Result, error) {
	// HeadlessBrowserHost.getControlState: {sessions: []}.
	return Result{Status: 200, Body: json.RawMessage(`{"sessions":[]}`)}, nil
}

func browserEmptyOpen(_ context.Context, req Request) (Result, error) {
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	// Bun order: focus boolean, ownerAgentId (blocked check), url,
	// ownerThreadId, then the refusing open.
	if encoded, ok := raw["focus"]; ok {
		if _, isBool := browserEmptyBoolValue(encoded); !isBool {
			return Result{}, errInvalid("focus must be a boolean.")
		}
	}
	ownerAgentID, err := browserEmptyNullableString(raw, "ownerAgentId")
	if err != nil {
		return Result{}, err
	}
	if ownerAgentID != nil && req.HiddenAgents[*ownerAgentID] {
		return Result{}, errAgentNotFound()
	}
	if _, err := browserEmptyStringField(raw, "url", browserEmptyURLLimit); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyNullableString(raw, "ownerThreadId"); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("open")
}

// browserEmptyTabAction serves activate/reload/close/preview: a
// tabId in, the headless refusal out.
func browserEmptyTabAction(name string) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		raw, err := browserEmptyObject(req.Body)
		if err != nil {
			return Result{}, err
		}
		if _, err := browserEmptyTabID(raw); err != nil {
			return Result{}, err
		}
		return Result{}, browserEmptyRefuse(name)
	}
}

func browserEmptyNavigate(_ context.Context, req Request) (Result, error) {
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	// Bun validates direction before tabId.
	direction, err := browserEmptyStringField(raw, "direction", browserEmptyIdentifierLimit)
	if err != nil {
		return Result{}, err
	}
	if direction != "back" && direction != "forward" {
		return Result{}, errInvalid("Invalid browser navigation direction.")
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("navigate")
}

func browserEmptyLoad(_ context.Context, req Request) (Result, error) {
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyStringField(raw, "url", browserEmptyURLLimit); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("loadUrl")
}

func browserEmptyVisible(_ context.Context, req Request) (Result, error) {
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	encoded, ok := raw["visible"]
	if !ok {
		return Result{}, errInvalid("visible is required.")
	}
	if _, isBool := browserEmptyBoolValue(encoded); !isBool {
		return Result{}, errInvalid("visible is required.")
	}
	if bounds, present := raw["bounds"]; present {
		if !browserEmptyValidBounds(bounds) {
			return Result{}, errInvalid("Invalid browser bounds.")
		}
	}
	return Result{}, browserEmptyRefuse("setVisible")
}

// browserEmptyValidBounds mirrors parseBrowserBounds: an object with
// finite numeric x/y/width/height.
func browserEmptyValidBounds(encoded json.RawMessage) bool {
	var bounds map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &bounds); err != nil {
		return false
	}
	for _, key := range []string{"x", "y", "width", "height"} {
		value, ok := bounds[key]
		if !ok {
			return false
		}
		if _, isNumber := browserEmptyNumberValue(value); !isNumber {
			return false
		}
	}
	return true
}

// --- browser-user-control ----------------------------------------------------

func browserEmptyUserControlState(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserUserControlCapability, browserEmptyUserControlUnsupportedText); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyObject(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: json.RawMessage(`{"tabIds":[]}`)}, nil
}

func browserEmptyUserControlTake(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserUserControlCapability, browserEmptyUserControlUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("takeUserControl")
}

func browserEmptyUserControlRelease(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserUserControlCapability, browserEmptyUserControlUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	// Bun calls releaseUserControl but never runs its Effect, then
	// answers the (empty) held-tab snapshot: honest-empty, no refusal.
	return Result{Status: 200, Body: json.RawMessage(`{"tabIds":[]}`)}, nil
}

// --- browser-teach-v1 --------------------------------------------------------

func browserEmptyTeachStart(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserTeachCapability, browserEmptyTeachUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if !browserEmptyKeysSubset(raw, "tabId") {
		return Result{}, errInvalid("Invalid browser teach request.")
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("startTeach")
}

func browserEmptyTeachStop(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserTeachCapability, browserEmptyTeachUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if !browserEmptyKeysSubset(raw, "tabId", "save") {
		return Result{}, errInvalid("Invalid browser teach request.")
	}
	// Bun checks save before tabId.
	encoded, ok := raw["save"]
	if !ok {
		return Result{}, errInvalid("save is required.")
	}
	if _, isBool := browserEmptyBoolValue(encoded); !isBool {
		return Result{}, errInvalid("save is required.")
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("stopTeach")
}

// --- browser-page-state ------------------------------------------------------

func browserEmptyPageState(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserPageStateCapability, browserEmptyStopUnsupportedText); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyObject(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: json.RawMessage(`{"tabs":[]}`)}, nil
}

func browserEmptyPageStop(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserPageStateCapability, browserEmptyStopUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if !browserEmptyKeysSubset(raw, "tabId") {
		return Result{}, errInvalid("Invalid browser page state request.")
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("stop")
}

// --- browser-permissions -----------------------------------------------------

func browserEmptyPermissionsState(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserPermissionsCapability, browserEmptyPermissionsUnsupportedText); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyObject(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: json.RawMessage(`{"requests":[]}`)}, nil
}

func browserEmptyPermissionsAnswer(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserPermissionsCapability, browserEmptyPermissionsUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	allow, hasLocation, valid := browserEmptyDecodePermissionAnswer(raw)
	if !valid {
		return Result{}, errInvalid("Invalid browser permission answer.")
	}
	if allow && !hasLocation {
		return Result{}, errInvalid(browserEmptyLocationRequiredText)
	}
	return Result{}, browserEmptyRefuse("answerPermission")
}

// browserEmptyDecodePermissionAnswer mirrors
// decodeBrowserPermissionAnswer (browser-permissions-v1.ts): exact
// key set, identifier tabId/requestId, boolean allow, always only
// with allow, location only with allow and in bounds.
func browserEmptyDecodePermissionAnswer(raw map[string]json.RawMessage) (allow, hasLocation, valid bool) {
	if !browserEmptyKeysSubset(raw, "tabId", "requestId", "allow", "always", "location") {
		return false, false, false
	}
	if _, ok := browserEmptyIdentifierValue(raw["tabId"]); !ok {
		return false, false, false
	}
	if _, ok := browserEmptyIdentifierValue(raw["requestId"]); !ok {
		return false, false, false
	}
	allowValue, isBool := browserEmptyBoolValue(raw["allow"])
	if !isBool {
		return false, false, false
	}
	if encoded, present := raw["always"]; present {
		always, isBool := browserEmptyBoolValue(encoded)
		if !isBool || (always && !allowValue) {
			return false, false, false
		}
	}
	if _, present := raw["location"]; present {
		if !allowValue || !browserEmptyValidLocation(raw["location"]) {
			return false, false, false
		}
		hasLocation = true
	}
	return allowValue, hasLocation, true
}

// browserEmptyValidLocation mirrors decodeBrowserLocation.
func browserEmptyValidLocation(encoded json.RawMessage) bool {
	var location map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &location); err != nil {
		return false
	}
	if !browserEmptyKeysSubset(location, "latitude", "longitude", "accuracyMeters") {
		return false
	}
	latitude, ok := browserEmptyNumberValue(location["latitude"])
	if !ok || latitude < -90 || latitude > 90 {
		return false
	}
	longitude, ok := browserEmptyNumberValue(location["longitude"])
	if !ok || longitude < -180 || longitude > 180 {
		return false
	}
	accuracy := location["accuracyMeters"]
	if string(accuracy) == "null" {
		return true
	}
	value, ok := browserEmptyNumberValue(accuracy)
	return ok && value >= 0 && value <= browserEmptyLocationAccuracy
}

// --- browser-http-sign-in ----------------------------------------------------

func browserEmptyHttpSignInState(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserHttpSignInCapability, browserEmptyHttpSignInUnsupportedText); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyObject(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: json.RawMessage(`{"tabs":[]}`)}, nil
}

func browserEmptyHttpSignInAnswer(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserHttpSignInCapability, browserEmptyHttpSignInUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	if !browserEmptyValidHttpSignInAnswer(raw) {
		return Result{}, errInvalid("Invalid browser HTTP sign-in answer.")
	}
	return Result{}, browserEmptyRefuse("answerHttpSignIn")
}

// browserEmptyValidHttpSignInAnswer mirrors the answerRequest codec:
// either {tabId, cancel:true} with no other keys, or
// {tabId, username, password} within the contract limits.
func browserEmptyValidHttpSignInAnswer(raw map[string]json.RawMessage) bool {
	if encoded, present := raw["cancel"]; present {
		cancel, isBool := browserEmptyBoolValue(encoded)
		return isBool && cancel && browserEmptyKeysSubset(raw, "tabId", "cancel")
	}
	if !browserEmptyKeysSubset(raw, "tabId", "username", "password") {
		return false
	}
	if _, ok := browserEmptyBoundedStringValue(raw["username"], browserEmptyHttpUsernameLimit); !ok {
		return false
	}
	_, ok := browserEmptyBoundedStringValue(raw["password"], browserEmptyHttpPasswordLimit)
	return ok
}

// --- browser-element-notes ---------------------------------------------------

func browserEmptyElementNotesState(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserElementNotesCapability, browserEmptyElementNotesUnavailableText); err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyObject(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: json.RawMessage(`{"tabs":[]}`)}, nil
}

func browserEmptyElementNotesChange(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserElementNotesCapability, browserEmptyElementNotesUnavailableText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	if !browserEmptyValidElementNotesChange(raw) {
		return Result{}, errInvalid("Invalid browser element notes request.")
	}
	return Result{}, browserEmptyRefuse("changeElementNotes")
}

func browserEmptyElementNotesTake(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserElementNotesCapability, browserEmptyElementNotesUnavailableText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("takeElementNotes")
}

// browserEmptyValidElementNotesChange mirrors
// decodeBrowserElementNotesChange: the start/stop/remove/open
// variants, with the seven picker labels bounded on start.
func browserEmptyValidElementNotesChange(raw map[string]json.RawMessage) bool {
	kindEncoded, present := raw["kind"]
	if !present {
		return false
	}
	var kind string
	if err := json.Unmarshal(kindEncoded, &kind); err != nil {
		return false
	}
	switch kind {
	case "start":
		if !browserEmptyKeysSubset(raw, "tabId", "kind", "labels") {
			return false
		}
		var labels map[string]json.RawMessage
		if err := json.Unmarshal(raw["labels"], &labels); err != nil {
			return false
		}
		for _, key := range []string{"placeholder", "add", "save", "remove", "close", "parent", "openNote"} {
			encoded, ok := labels[key]
			if !ok {
				return false
			}
			if _, ok := browserEmptyBoundedStringValue(encoded, browserEmptyLabelTextLimit); !ok {
				return false
			}
		}
		return true
	case "stop":
		return browserEmptyKeysSubset(raw, "tabId", "kind")
	case "remove", "open":
		if !browserEmptyKeysSubset(raw, "tabId", "kind", "noteId") {
			return false
		}
		_, ok := browserEmptyIdentifierValue(raw["noteId"])
		return ok
	}
	return false
}

// --- browser-sign-in / browser-sign-in-storage -------------------------------

func browserEmptySignInImport(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserSignInCapability, browserEmptySignInUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	if !browserEmptyKeysSubset(raw, "tabId", "cookies") {
		return Result{}, errInvalid("Invalid browser sign-in request.")
	}
	if err := browserEmptyValidateCookies(raw); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("importSignIn")
}

func browserEmptySignInStorageImport(_ context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, BrowserSignInStorageCapability, browserEmptySignInUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := browserEmptyObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	if _, err := browserEmptyTabID(raw); err != nil {
		return Result{}, err
	}
	if !browserEmptyKeysSubset(raw, "tabId", "cookies", "storage") {
		return Result{}, errInvalid("Invalid browser sign-in request.")
	}
	if err := browserEmptyValidateCookies(raw); err != nil {
		return Result{}, err
	}
	storageEncoded, present := raw["storage"]
	if !present {
		return Result{}, errInvalid("Invalid browser sign-in request.")
	}
	if err := browserEmptyValidateSignInStorage(storageEncoded); err != nil {
		return Result{}, err
	}
	return Result{}, browserEmptyRefuse("importSignIn")
}

// browserEmptyValidateCookies mirrors decodeBrowserSignInImport's
// cookie list (browser-sign-in-v1.ts): at most 150 cookies, each
// with the eight contract fields in bounds.
func browserEmptyValidateCookies(raw map[string]json.RawMessage) error {
	invalid := errInvalid("Invalid browser sign-in request.")
	encoded, present := raw["cookies"]
	if !present {
		return invalid
	}
	var cookies []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &cookies); err != nil || cookies == nil {
		return invalid
	}
	if len(cookies) > browserEmptyCookieCountLimit {
		return invalid
	}
	sameSite := map[string]bool{"unspecified": true, "no_restriction": true, "lax": true, "strict": true}
	for _, cookie := range cookies {
		if _, ok := browserEmptyBoundedStringValue(cookie["name"], browserEmptyCookieTextLimit); !ok {
			return invalid
		}
		if _, ok := browserEmptyBoundedStringValue(cookie["value"], browserEmptyCookieTextLimit); !ok {
			return invalid
		}
		if _, ok := browserEmptyBoundedStringValue(cookie["domain"], browserEmptyCookieDomainLimit); !ok {
			return invalid
		}
		if _, ok := browserEmptyBoundedStringValue(cookie["path"], browserEmptyCookiePathLimit); !ok {
			return invalid
		}
		if _, isBool := browserEmptyBoolValue(cookie["secure"]); !isBool {
			return invalid
		}
		if _, isBool := browserEmptyBoolValue(cookie["httpOnly"]); !isBool {
			return invalid
		}
		var site string
		if err := json.Unmarshal(cookie["sameSite"], &site); err != nil || !sameSite[site] {
			return invalid
		}
		expiration := cookie["expirationDate"]
		if string(expiration) != "null" {
			value, ok := browserEmptyNumberValue(expiration)
			if !ok || value < 0 || math.Trunc(value) != value {
				return invalid
			}
		}
	}
	return nil
}

// browserEmptyValidateSignInStorage mirrors the storage half of
// decodeBrowserSignInStorageImport: null, or {origin, entries} with
// a valid http/https origin and bounded entries.
func browserEmptyValidateSignInStorage(encoded json.RawMessage) error {
	invalid := errInvalid("Invalid browser sign-in storage.")
	if string(encoded) == "null" {
		return nil
	}
	var storage map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &storage); err != nil {
		return invalid
	}
	origin, ok := browserEmptyBoundedStringValue(storage["origin"], browserEmptyOriginLimit)
	if !ok || !browserEmptyValidSignInOrigin(origin) {
		return invalid
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(storage["entries"], &entries); err != nil || entries == nil {
		return invalid
	}
	if len(entries) > browserEmptyStorageEntryLimit {
		return invalid
	}
	total := 0
	for _, entry := range entries {
		name, ok := browserEmptyBoundedStringValue(entry["name"], browserEmptyStorageTextLimit)
		if !ok {
			return invalid
		}
		value, ok := browserEmptyBoundedStringValue(entry["value"], browserEmptyStorageTextLimit)
		if !ok {
			return invalid
		}
		total += utf16Len(name) + utf16Len(value)
		if total > browserEmptyStorageTextLimit {
			return invalid
		}
	}
	return nil
}

// browserEmptyValidSignInOrigin mirrors isBrowserSignInOrigin: an
// http/https origin with nothing after the host.
func browserEmptyValidSignInOrigin(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	if parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	return value == parsed.Scheme+"://"+parsed.Host
}

// --- browser-secret handoff (route-agents.ts) --------------------------------

// browserEmptySecretRespond serves /v1/browser-secrets/respond and,
// with vault=true, /respond-and-save (decision forced to submit).
// Both gates mirror Bun: the handoff claim first, then (vault route
// only) the vault capability claim. No secret request can be pending
// on this host, so validated answers are inactive (409).
func browserEmptySecretRespond(vault bool) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, BrowserSecretHandoffCapability, browserEmptySecureAuthUnsupportedText); err != nil {
			return Result{}, err
		}
		if vault {
			if err := browserEmptyCapGate(req, BrowserSecretVaultCapability, browserEmptyVaultUnsupportedText); err != nil {
				return Result{}, err
			}
		}
		raw, err := browserEmptyObject(req.Body)
		if err != nil {
			return Result{}, err
		}
		if !browserEmptyValidSecretResponse(raw, vault) {
			return Result{}, errInvalid("Invalid secure authentication response.")
		}
		return Result{}, browserEmptyInactive()
	}
}

// browserEmptyValidSecretResponse mirrors parseBrowserSecretResponse
// (ipc-browser-secret.ts): requestId identifier-or-number, agentId
// identifier, and a secret on submit (forced on the vault route).
func browserEmptyValidSecretResponse(raw map[string]json.RawMessage, forceSubmit bool) bool {
	requestID, present := raw["requestId"]
	if !present {
		return false
	}
	if _, ok := browserEmptyIdentifierValue(requestID); !ok {
		if _, isNumber := browserEmptyNumberValue(requestID); !isNumber {
			return false
		}
	}
	if _, ok := browserEmptyIdentifierValue(raw["agentId"]); !ok {
		return false
	}
	decision := "submit"
	if !forceSubmit {
		var value string
		if err := json.Unmarshal(raw["decision"], &value); err != nil {
			return false
		}
		decision = value
	}
	switch decision {
	case "cancel", "takeover":
		return true
	case "submit":
		secret, ok := browserEmptyBoundedStringValue(raw["secret"], browserEmptySecretLimit)
		return ok && secret != ""
	}
	return false
}

// --- browser-view --------------------------------------------------------------

// browserEmptyViewUnavailable: this host passes no browserView
// gateway (headless main.ts), so session create/delete answer the
// Bun 404 text before any body or session lookup, and the stream
// route has no gateway to upgrade to (Bun residual 404; the
// unavailable text is the honest Go-frame answer).
func browserEmptyViewUnavailable(_ context.Context, _ Request) (Result, error) {
	return Result{}, errNotFound(browserEmptyViewUnavailableText)
}
