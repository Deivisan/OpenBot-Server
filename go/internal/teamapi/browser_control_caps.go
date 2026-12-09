package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// browser_control: the `browser-control` capability — a baseline
// literal (ALL_BOOTSTRAP, packages/contracts/src/team-protocol/
// current.ts:660 at the pin; member of TEAM_PROTOCOL_V1_CAPABILITIES,
// v1.ts:12), which is why it appears in dumps but not in inventory
// §browser (that section lists *-v1.ts codec modules; this one has
// no module file). It is NOT ELECTRON-ONLY: the Bun headless host
// announces it by fallthrough (no case in #servedCapabilities,
// team-api-server.ts) and serves its route with the honest-empty
// producer. Two faces:
//
//   - HTTP: GET /v1/browser/control (TEAM_API_ROUTES.browser.control)
//     -> {sessions: BrowserControlSession[]} (ipc-browser.ts). The
//     v1/provider-aware projections drop `detailAction`
//     (session keys id/threadId/turnId/callId/tabId/action/phase/
//     startedAt) and the validators (isV1BrowserControl) bound every
//     field: identifiers 1..128 UTF-16 units, tabId null|identifier,
//     action in the 12-value enum, phase acting|waiting, startedAt a
//     timestamp of at most 64 units. route-browser.ts answers
//     visibleControlState(getControlState(), hidden): sessions on
//     hidden tabs (private or blocked-agent owned, for non-admins)
//     are filtered out; tabId-null sessions always pass.
//   - Events: browser-changed and browser-control-changed map to
//     this capability (team-api-server.ts:4245), with the same
//     hidden-tab filtering in #eventFor. The Electron producer is
//     BrowserControlSessions (browser-control-sessions.ts): one
//     acting session per thread:turn tool call, waiting after
//     finish, dropped after a 1200ms idle grace. The headless host
//     never emits (onControlChanged is a no-op there).
//
// Go state before this lane: browser_empty.go already served the
// route hard-coded {"sessions":[]} with no Capability and no
// announcement (hence MISSING in the dump), and
// baseline_caps_ext.go declared the def unannounced on the event
// face alone. This lane closes the HTTP face properly: a validated
// state type, the producer seam with the honest-empty headless
// producer as default, hidden-tab filtering, and the announcement
// (route + producer + tests, mirroring the Bun headless
// fallthrough). The event builders and the tool->action mapping are
// shipped as pure seams for the future sessions producer; no Go
// producer emits browser-changed/browser-control-changed events yet
// (that needs a real browser tool-call host, as in Bun), so the
// builders are deliberately not wired to any emitter here.
//
// browser-vault-skip-v1 (the lane's second target): the projection
// (vault_skip_browsing.go), the pending registry carrying vaultSkip
// (browser_secret_registry.go) and the announcement gate
// (BrowserTailVaultSkipProducer, browser_tail_caps.go) all exist,
// but no production producer registers holds — the daemon wires the
// headless producer (Available=false), so the capability correctly
// stays unannounced. The adapter at the bottom of this file
// implements the gate over BrowserSecretFinalProducerBridge so the
// coordinator can flip it the moment a live browser host exists.

// Wire path (TEAM_API_ROUTES.browser.control).
const browserControlRoute = "/v1/browser/control"

// Event type names (ipc-agent-events.ts / team-api-server.ts).
const (
	BrowserControlChangedEventType = "browser-control-changed"
	browserChangedEventType        = "browser-changed"
)

// ErrInvalidBrowserControlState mirrors the Bun decode throw for a
// malformed control state ("Invalid remote browser control state.",
// remote-device-decoding.ts) reduced to the Go lanes' fixed text.
var ErrInvalidBrowserControlState = errors.New("Invalid browser control state.")

// BrowserControlActions is the session action vocabulary
// (BROWSER_CONTROL_ACTIONS, ipc-browser.ts), in contract order.
var BrowserControlActions = []string{
	"open", "list-tabs", "snapshot", "click", "type", "key",
	"scroll", "back", "forward", "reload", "screenshot", "close-tab",
}

// BrowserControlDetailActions is the optional detail-action
// vocabulary (BROWSER_CONTROL_DETAIL_ACTIONS, ipc-browser.ts).
var BrowserControlDetailActions = []string{
	"status", "navigate", "press", "hover", "select-option",
	"set-checked", "drag", "upload-files", "wait-for", "evaluate",
	"set-environment", "recording-start", "recording-stop",
}

// IsBrowserControlAction reports whether action is in the contract
// session-action vocabulary.
func IsBrowserControlAction(action string) bool {
	return browserControlOneOf(BrowserControlActions, action)
}

// IsBrowserControlDetailAction reports whether action is in the
// contract detail-action vocabulary.
func IsBrowserControlDetailAction(action string) bool {
	return browserControlOneOf(BrowserControlDetailActions, action)
}

func browserControlOneOf(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// BrowserControlPhase constants (BrowserControlPhase).
const (
	BrowserControlPhaseActing  = "acting"
	BrowserControlPhaseWaiting = "waiting"
)

// BrowserControlSession is one active/waiting browser tool-control
// session (BrowserControlSession, ipc-browser.ts). TabID nil is the
// wire null; DetailAction nil is the wire-absent optional field.
type BrowserControlSession struct {
	ID           string  `json:"id"`
	ThreadID     string  `json:"threadId"`
	TurnID       string  `json:"turnId"`
	CallID       string  `json:"callId"`
	TabID        *string `json:"tabId"`
	Action       string  `json:"action"`
	DetailAction *string `json:"detailAction,omitempty"`
	Phase        string  `json:"phase"`
	StartedAt    string  `json:"startedAt"`
}

// BrowserControlState is the GET /v1/browser/control answer and the
// browser-control-changed event's state (BrowserControlState).
type BrowserControlState struct {
	Sessions []BrowserControlSession `json:"sessions"`
}

// BrowserControlSessionID mirrors controlSessionId: `${threadId}:${turnId}`.
func BrowserControlSessionID(threadID, turnID string) string {
	return threadID + ":" + turnID
}

// browserControlIdentifier mirrors isV1Identifier: a string of
// 1..128 UTF-16 units (JS .length).
func browserControlIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= 128
}

// browserControlTimestamp mirrors isV1Timestamp: at most 64 UTF-16
// units and Date.parse-able. The Go producer writes ISO-8601
// (toISOString shape), so RFC3339 parsing is the check; JS-parsable
// non-ISO strings are not produced by any host.
func browserControlTimestamp(value string) bool {
	if value == "" || utf16Len(value) > 64 {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// Validate reports whether the session satisfies every field bound
// of isV1BrowserControl / isProviderAwareBrowserControl (plus the
// detail-action enum when present, ipc-browser.ts).
func (s BrowserControlSession) Validate() error {
	if !browserControlIdentifier(s.ID) ||
		!browserControlIdentifier(s.ThreadID) ||
		!browserControlIdentifier(s.TurnID) ||
		!browserControlIdentifier(s.CallID) {
		return ErrInvalidBrowserControlState
	}
	if s.TabID != nil && !browserControlIdentifier(*s.TabID) {
		return ErrInvalidBrowserControlState
	}
	if !IsBrowserControlAction(s.Action) {
		return ErrInvalidBrowserControlState
	}
	if s.DetailAction != nil && !IsBrowserControlDetailAction(*s.DetailAction) {
		return ErrInvalidBrowserControlState
	}
	if s.Phase != BrowserControlPhaseActing && s.Phase != BrowserControlPhaseWaiting {
		return ErrInvalidBrowserControlState
	}
	if !browserControlTimestamp(s.StartedAt) {
		return ErrInvalidBrowserControlState
	}
	return nil
}

// Validate reports whether every session is valid (the
// isV1BrowserControl every()). A nil Sessions slice is the valid
// empty state.
func (s BrowserControlState) Validate() error {
	for _, session := range s.Sessions {
		if err := session.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func cloneBrowserControlSession(s BrowserControlSession) BrowserControlSession {
	if s.TabID != nil {
		tabID := *s.TabID
		s.TabID = &tabID
	}
	if s.DetailAction != nil {
		detail := *s.DetailAction
		s.DetailAction = &detail
	}
	return s
}

func cloneBrowserControlSessions(sessions []BrowserControlSession) []BrowserControlSession {
	out := make([]BrowserControlSession, len(sessions))
	for i, session := range sessions {
		out[i] = cloneBrowserControlSession(session)
	}
	return out
}

// Sorted returns a copy ordered by startedAt ascending, mirroring
// BrowserControlSessions.state() (startedAt localeCompare; for
// ISO-8601 stamps lexical order is chronological). Nil sessions
// normalize to the empty non-nil slice.
func (s BrowserControlState) Sorted() BrowserControlState {
	out := BrowserControlState{Sessions: cloneBrowserControlSessions(s.Sessions)}
	sort.SliceStable(out.Sessions, func(i, j int) bool {
		return out.Sessions[i].StartedAt < out.Sessions[j].StartedAt
	})
	return out
}

// VisibleBrowserControlState mirrors visibleControlState
// (route-browser.ts): sessions whose non-null tab is hidden are
// dropped; other sessions (including tabId-null ones) pass. A nil
// hidden predicate hides nothing. Returns a copy.
func VisibleBrowserControlState(state BrowserControlState, hidden func(tabID string) bool) BrowserControlState {
	out := BrowserControlState{Sessions: make([]BrowserControlSession, 0, len(state.Sessions))}
	for _, session := range state.Sessions {
		if hidden != nil && session.TabID != nil && hidden(*session.TabID) {
			continue
		}
		out.Sessions = append(out.Sessions, cloneBrowserControlSession(session))
	}
	return out
}

// BrowserControlV1State projects the state the way the v1 and
// provider-aware codecs do (projectV1BrowserControl /
// projectProviderAwareBrowserControl): the detailAction field is
// dropped from every session. The input is assumed valid (the
// codecs project before validating); callers serving untrusted
// producer output validate first (the handler does).
func BrowserControlV1State(state BrowserControlState) BrowserControlState {
	out := BrowserControlState{Sessions: make([]BrowserControlSession, 0, len(state.Sessions))}
	for _, session := range state.Sessions {
		projected := cloneBrowserControlSession(session)
		projected.DetailAction = nil
		out.Sessions = append(out.Sessions, projected)
	}
	return out
}

// BrowserControlProducer is the getControlState seam: the live
// browser control sessions. The only in-tree implementation today
// is BrowserControlEmptyProducer (the HeadlessBrowserHost honest
// empty); a future Go browser host (BrowserControlSessions twin)
// implements the same interface and the attach serves its state.
type BrowserControlProducer interface {
	GetControlState(ctx context.Context) (BrowserControlState, error)
}

// BrowserControlProducerFunc adapts a plain function to
// BrowserControlProducer.
type BrowserControlProducerFunc func(ctx context.Context) (BrowserControlState, error)

// GetControlState implements BrowserControlProducer.
func (f BrowserControlProducerFunc) GetControlState(ctx context.Context) (BrowserControlState, error) {
	if f == nil {
		return BrowserControlState{Sessions: []BrowserControlSession{}}, nil
	}
	return f(ctx)
}

// BrowserControlEmptyProducer is the headless honest-empty producer:
// HeadlessBrowserHost.getControlState() == {sessions: []}. It never
// changes and never errors.
type BrowserControlEmptyProducer struct{}

var _ BrowserControlProducer = BrowserControlEmptyProducer{}

// GetControlState implements BrowserControlProducer.
func (BrowserControlEmptyProducer) GetControlState(context.Context) (BrowserControlState, error) {
	return BrowserControlState{Sessions: []BrowserControlSession{}}, nil
}

// BrowserControlOptions carries the attach inputs. Every field is
// optional: a nil (or typed-nil) Producer falls back to
// BrowserControlEmptyProducer — a complete producer on a headless
// host — and a nil HiddenTab disables hidden-tab filtering.
type BrowserControlOptions struct {
	Producer  BrowserControlProducer
	HiddenTab func(tabID string) bool
}

// WithBrowserControlCapabilities attaches GET /v1/browser/control
// over the producer seam and announces browser-control. Call it
// once at startup, AFTER WithBrowserEmpty (it replaces that attach's
// hard-coded control handler in place; the served bytes are
// identical for the empty producer). The capability announces
// because the route and a complete producer exist here: the Bun
// headless host announces by the same fallthrough and answers the
// same empty state. Idempotent; it never un-announces.
func (r *Router) WithBrowserControlCapabilities(opts BrowserControlOptions) []string {
	producer := opts.Producer
	if !browserTailPresent(producer) {
		producer = BrowserControlEmptyProducer{}
	}
	handler := browserControlHandler(producer, opts.HiddenTab)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(BrowserControlCapability, []RouteRef{
		{Method: "GET", Path: browserControlRoute},
	})
	found := false
	for i := range r.routes {
		if r.routes[i].Method == "GET" && r.routes[i].Pattern == browserControlRoute {
			r.routes[i].Capability = BrowserControlCapability
			r.routes[i].Handler = handler
			found = true
		}
	}
	if !found {
		r.routes = append(r.routes, Route{
			Method:     "GET",
			Pattern:    browserControlRoute,
			Capability: BrowserControlCapability,
			Handler:    handler,
		})
	}
	r.setAnnouncedLocked(BrowserControlCapability)
	return []string{BrowserControlCapability}
}

// browserControlHandler serves the producer's state: validated
// (an invalid producer state is a masked 500, never served
// half-valid), sorted by startedAt like BrowserControlSessions,
// hidden-filtered for non-admin peers (route-browser.ts), then the
// full ipc shape (detailAction included when present; the v1
// projection is the codec layer's, BrowserControlV1State).
func browserControlHandler(producer BrowserControlProducer, hiddenTab func(tabID string) bool) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		state, err := producer.GetControlState(ctx)
		if err != nil {
			return Result{}, fmt.Errorf("browser_control: get control state: %w", err)
		}
		if err := state.Validate(); err != nil {
			return Result{}, fmt.Errorf("browser_control: %w", ErrInvalidBrowserControlState)
		}
		state = state.Sorted()
		if !CanAdministerServer(req.Peer.Role) {
			state = VisibleBrowserControlState(state, hiddenTab)
		}
		// Body is the state object itself (Result.Body is any): the
		// dispatcher marshals it to {"sessions":[...]}. Returning a
		// marshaled []byte here would surface as a base64 string.
		return Result{Status: 200, Body: state}, nil
	}
}

// BrowserControlCapabilityForEventType mirrors capabilityForEvent
// (team-api-server.ts:4245): both browser events gate on
// browser-control. The second return is false for every other type.
func BrowserControlCapabilityForEventType(eventType string) (string, bool) {
	switch eventType {
	case BrowserControlChangedEventType, browserChangedEventType:
		return BrowserControlCapability, true
	}
	return "", false
}

// browserControlStateWire renders a validated state as plain JSON
// values for the event builder.
func browserControlStateWire(state BrowserControlState) (map[string]any, error) {
	encoded, err := json.Marshal(state.Sorted())
	if err != nil {
		return nil, ErrInvalidBrowserControlState
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		return nil, ErrInvalidBrowserControlState
	}
	return wire, nil
}

// BrowserControlChangedEvent builds the
// {type:"browser-control-changed", state} event (ipc-agent-events.ts)
// over a validated state. Invalid states answer
// ErrInvalidBrowserControlState and build nothing. No emitter calls
// this yet — it is the seam the future sessions producer emits
// through (with VisibleBrowserControlState filtering per peer, as
// #eventFor does).
func BrowserControlChangedEvent(state BrowserControlState) (map[string]any, error) {
	if err := state.Validate(); err != nil {
		return nil, err
	}
	wire, err := browserControlStateWire(state)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"type":  BrowserControlChangedEventType,
		"state": wire,
	}, nil
}

// --- producer-side tool mapping (browser-control.ts) ----------------

// BrowserControlToolCall is the mapping input: the tool name plus
// the two args fields the Bun mapping reads (args.direction for
// navigate, args.action.type for act).
type BrowserControlToolCall struct {
	Tool       string
	Direction  string
	ActionType string
}

// BrowserControlActionForToolCall mirrors browserControlAction:
// the session action a tool call acts as.
func BrowserControlActionForToolCall(call BrowserControlToolCall) string {
	switch call.Tool {
	case "open":
		return "open"
	case "list_tabs":
		return "list-tabs"
	case "snapshot":
		return "snapshot"
	case "screenshot":
		return "screenshot"
	case "close_tab":
		return "close-tab"
	case "handle_dialog":
		return "click"
	case "status":
		return "list-tabs"
	case "navigate":
		switch call.Direction {
		case "back":
			return "back"
		case "forward":
			return "forward"
		case "reload":
			return "reload"
		}
		return "open"
	case "click":
		return "click"
	case "type", "fill_fields":
		return "type"
	case "press":
		return "key"
	case "hover":
		return "click"
	case "scroll":
		return "scroll"
	case "select_option":
		return "click"
	case "set_checked":
		return "click"
	case "drag":
		return "click"
	case "upload_files":
		return "type"
	case "wait_for":
		return "snapshot"
	case "evaluate":
		return "snapshot"
	case "set_environment":
		return "snapshot"
	case "recording_start":
		return "screenshot"
	case "recording_stop":
		return "screenshot"
	case "act":
		return call.ActionType
	case "run_script":
		return "click"
	}
	return "snapshot"
}

// BrowserControlDetailActionForTool mirrors
// browserControlDetailAction: the optional detail action for a
// tool name; the second return is false when the tool carries none.
func BrowserControlDetailActionForTool(tool string) (string, bool) {
	switch tool {
	case "status", "navigate", "press", "hover", "drag":
		return tool, true
	case "select_option":
		return "select-option", true
	case "set_checked":
		return "set-checked", true
	case "upload_files":
		return "upload-files", true
	case "wait_for":
		return "wait-for", true
	case "evaluate":
		return "evaluate", true
	case "set_environment":
		return "set-environment", true
	case "recording_start":
		return "recording-start", true
	case "recording_stop":
		return "recording-stop", true
	}
	return "", false
}

// --- browser-vault-skip-v1 gate adapter ------------------------------

// BrowserControlVaultSkipProducer adapts a
// BrowserSecretFinalProducerBridge to BrowserTailVaultSkipProducer
// (the browser_tail announcement gate): the marker announces only
// when pending takeover holds can actually be produced — a live
// bridge producer (Available) over a vault-backed registry
// (HasVaultSaver), mirroring Bun's #fillFromVault. With the
// headless bridge the daemon wires today this reports false and
// browser-vault-skip-v1 stays unannounced, exactly as before.
type BrowserControlVaultSkipProducer struct {
	Bridge *BrowserSecretFinalProducerBridge
}

var _ BrowserTailVaultSkipProducer = BrowserControlVaultSkipProducer{}

// HasBrowserVaultSkipProducer implements BrowserTailVaultSkipProducer.
func (p BrowserControlVaultSkipProducer) HasBrowserVaultSkipProducer() bool {
	return p.Bridge.Available() && p.Bridge.HasVaultSaver()
}

// BrowserControlVaultSkipProducerFor returns the gate adapter over
// bridge, or a nil interface when bridge is nil (typed-nil hygiene,
// the BrowserSecretVaultSaverFor precedent).
func BrowserControlVaultSkipProducerFor(bridge *BrowserSecretFinalProducerBridge) BrowserTailVaultSkipProducer {
	if bridge == nil {
		return nil
	}
	return BrowserControlVaultSkipProducer{Bridge: bridge}
}
