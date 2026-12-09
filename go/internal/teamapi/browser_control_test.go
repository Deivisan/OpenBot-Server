package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Hermetic tests for the browser-control lane
// (browser_control_caps.go): the GET /v1/browser/control producer
// seam, validation, hidden-tab filtering, the v1 projection, the
// event builders/mapping, the tool->action mapping, and the
// browser-vault-skip gate adapter. Shapes are the Bun pin's
// (ipc-browser.ts, route-browser.ts, v1.ts, browser-control.ts).

type browserControlFakeProducer struct {
	state BrowserControlState
	err   error
}

func (f *browserControlFakeProducer) GetControlState(context.Context) (BrowserControlState, error) {
	return f.state, f.err
}

func browserControlStrPtr(value string) *string { return &value }

func browserControlTestSession(id, tabID, startedAt string) BrowserControlSession {
	session := BrowserControlSession{
		ID:        id,
		ThreadID:  "thread-" + id,
		TurnID:    "turn-" + id,
		CallID:    "call-" + id,
		Action:    "click",
		Phase:     BrowserControlPhaseActing,
		StartedAt: startedAt,
	}
	if tabID != "" {
		session.TabID = browserControlStrPtr(tabID)
	}
	return session
}

func browserControlDecodeState(t *testing.T, result Result) BrowserControlState {
	t.Helper()
	var state BrowserControlState
	if err := json.Unmarshal([]byte(browserEmptyBodyText(t, result)), &state); err != nil {
		t.Fatalf("decode control body: %v (body %s)", err, browserEmptyBodyText(t, result))
	}
	return state
}

func TestBrowserControlEmptyProducer(t *testing.T) {
	state, err := BrowserControlEmptyProducer{}.GetControlState(context.Background())
	if err != nil {
		t.Fatalf("empty producer err = %v, want nil", err)
	}
	if state.Sessions == nil || len(state.Sessions) != 0 {
		t.Fatalf("sessions = %v, want non-nil empty", state.Sessions)
	}
	if err := state.Validate(); err != nil {
		t.Fatalf("empty state Validate() = %v, want nil", err)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"sessions":[]}` {
		t.Fatalf("empty state marshals %s, want {\"sessions\":[]}", encoded)
	}
}

func TestBrowserControlAttachAnnouncesAndServesEmpty(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithBrowserControlCapabilities(BrowserControlOptions{})
	if len(announced) != 1 || announced[0] != BrowserControlCapability {
		t.Fatalf("announced = %v, want [%s]", announced, BrowserControlCapability)
	}
	if !browserTailContains(router.Capabilities(), BrowserControlCapability) {
		t.Fatalf("capabilities = %v, want %s announced", router.Capabilities(), BrowserControlCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v after attach", err)
	}
	result := router.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 200, `{"sessions":[]}`)
	if body := browserEmptyBodyText(t, result); body != `{"sessions":[]}` {
		t.Errorf("body = %s, want exactly {\"sessions\":[]}", body)
	}

	// After WithBrowserEmpty the attach replaces its hard-coded
	// control handler in place: same bytes, capability now set.
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithBrowserEmpty()
	announced = router2.WithBrowserControlCapabilities(BrowserControlOptions{})
	if len(announced) != 1 || announced[0] != BrowserControlCapability {
		t.Fatalf("post-empty announced = %v, want [%s]", announced, BrowserControlCapability)
	}
	result = router2.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 200, `{"sessions":[]}`)

	// Idempotent: a second attach announces again without
	// duplicating the route or breaking the answer.
	announced = router2.WithBrowserControlCapabilities(BrowserControlOptions{})
	if len(announced) != 1 {
		t.Fatalf("second attach announced = %v, want 1", announced)
	}
	result = router2.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 200, `{"sessions":[]}`)
}

func TestBrowserControlTypedNilProducerFallsBack(t *testing.T) {
	var fake *browserControlFakeProducer
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithBrowserControlCapabilities(BrowserControlOptions{Producer: fake})
	if len(announced) != 1 || announced[0] != BrowserControlCapability {
		t.Fatalf("announced = %v, want [%s] (typed-nil falls back to empty)", announced, BrowserControlCapability)
	}
	result := router.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 200, `{"sessions":[]}`)
}

func TestBrowserControlServesProducerStateSorted(t *testing.T) {
	late := browserControlTestSession("late", "tab-2", "2026-12-09T12:00:01.000Z")
	late.Phase = BrowserControlPhaseWaiting
	early := browserControlTestSession("early", "tab-1", "2026-12-09T12:00:00.000Z")
	early.Action = "key"
	early.DetailAction = browserControlStrPtr("press")
	producer := &browserControlFakeProducer{state: BrowserControlState{Sessions: []BrowserControlSession{late, early}}}
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserControlCapabilities(BrowserControlOptions{Producer: producer})

	result := router.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	if result.Status != 200 {
		t.Fatalf("status = %d, want 200 (body %s)", result.Status, browserEmptyBodyText(t, result))
	}
	state := browserControlDecodeState(t, result)
	if len(state.Sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(state.Sessions))
	}
	if state.Sessions[0].ID != "early" || state.Sessions[1].ID != "late" {
		t.Fatalf("order = [%s %s], want startedAt order [early late]", state.Sessions[0].ID, state.Sessions[1].ID)
	}
	// The route serves the full ipc shape: detailAction rides along.
	if state.Sessions[0].DetailAction == nil || *state.Sessions[0].DetailAction != "press" {
		t.Fatalf("detailAction = %v, want press on the full shape", state.Sessions[0].DetailAction)
	}
	if state.Sessions[1].TabID == nil || *state.Sessions[1].TabID != "tab-2" {
		t.Fatalf("tabId = %v, want tab-2", state.Sessions[1].TabID)
	}
}

func TestBrowserControlInvalidProducerStateMasked500(t *testing.T) {
	bad := browserControlTestSession("marker-session", "tab-1", "2026-12-09T12:00:00.000Z")
	bad.Action = "explode-marker"
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserControlCapabilities(BrowserControlOptions{Producer: &browserControlFakeProducer{
		state: BrowserControlState{Sessions: []BrowserControlSession{bad}},
	}})
	result := router.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 500, "internal error")
	if body := browserEmptyBodyText(t, result); strings.Contains(body, "marker") {
		t.Errorf("500 body leaks producer state: %s", body)
	}

	router2 := NewRouter(newFakeStore(), "test")
	router2.WithBrowserControlCapabilities(BrowserControlOptions{Producer: &browserControlFakeProducer{
		err: errors.New("boom-marker detail"),
	}})
	result = router2.Dispatch(context.Background(), "GET", "/v1/browser/control", nil)
	browserEmptyExpect(t, result, 500, "internal error")
	if body := browserEmptyBodyText(t, result); strings.Contains(body, "boom-marker") {
		t.Errorf("500 body leaks producer error: %s", body)
	}
}

func TestBrowserControlHiddenFiltering(t *testing.T) {
	hidden := browserControlTestSession("hidden-one", "tab-hidden", "2026-12-09T12:00:00.000Z")
	open := browserControlTestSession("open-one", "tab-open", "2026-12-09T12:00:01.000Z")
	noTab := browserControlTestSession("notab-one", "", "2026-12-09T12:00:02.000Z")
	state := BrowserControlState{Sessions: []BrowserControlSession{hidden, open, noTab}}
	isHidden := func(tabID string) bool { return tabID == "tab-hidden" }

	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserControlCapabilities(BrowserControlOptions{
		Producer:  &browserControlFakeProducer{state: state},
		HiddenTab: isHidden,
	})

	// A plain member loses the hidden-tab session; the tabId-null
	// session always passes (visibleControlState).
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	result := router.DispatchPeer(context.Background(), "GET", "/v1/browser/control", member, nil)
	served := browserControlDecodeState(t, result)
	if len(served.Sessions) != 2 {
		t.Fatalf("member sessions = %d, want 2 (body %s)", len(served.Sessions), browserEmptyBodyText(t, result))
	}
	for _, session := range served.Sessions {
		if session.ID == "hidden-one" {
			t.Fatalf("member received hidden-tab session: %v", served.Sessions)
		}
	}

	// An admin peer sees every session (hiddenTabTest never hides
	// for canAdministerServer roles).
	admin := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleAdmin}
	result = router.DispatchPeer(context.Background(), "GET", "/v1/browser/control", admin, nil)
	served = browserControlDecodeState(t, result)
	if len(served.Sessions) != 3 {
		t.Fatalf("admin sessions = %d, want 3", len(served.Sessions))
	}

	// Pure projection: nil predicate hides nothing; an always-true
	// predicate keeps only the tabId-null session.
	if got := VisibleBrowserControlState(state, nil); len(got.Sessions) != 3 {
		t.Errorf("nil hidden kept %d, want 3", len(got.Sessions))
	}
	if got := VisibleBrowserControlState(state, func(string) bool { return true }); len(got.Sessions) != 1 || got.Sessions[0].ID != "notab-one" {
		t.Errorf("all-hidden kept %v, want only notab-one", got.Sessions)
	}
}

func TestBrowserControlStateValidation(t *testing.T) {
	valid := browserControlTestSession("s1", "tab-1", "2026-12-09T12:00:00.000Z")
	if err := (BrowserControlState{Sessions: []BrowserControlSession{valid}}).Validate(); err != nil {
		t.Fatalf("valid session rejected: %v", err)
	}
	if err := (BrowserControlState{}).Validate(); err != nil {
		t.Fatalf("empty state rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*BrowserControlSession)
	}{
		{"empty id", func(s *BrowserControlSession) { s.ID = "" }},
		{"id over 128 utf16 units (65 emoji)", func(s *BrowserControlSession) { s.ID = strings.Repeat("😀", 65) }},
		{"empty threadId", func(s *BrowserControlSession) { s.ThreadID = "" }},
		{"empty turnId", func(s *BrowserControlSession) { s.TurnID = "" }},
		{"empty callId", func(s *BrowserControlSession) { s.CallID = "" }},
		{"empty tabId pointer", func(s *BrowserControlSession) { s.TabID = browserControlStrPtr("") }},
		{"detail-only action", func(s *BrowserControlSession) { s.Action = "navigate" }},
		{"unknown action", func(s *BrowserControlSession) { s.Action = "explode" }},
		{"unknown phase", func(s *BrowserControlSession) { s.Phase = "done" }},
		{"empty phase", func(s *BrowserControlSession) { s.Phase = "" }},
		{"bogus detailAction", func(s *BrowserControlSession) { s.DetailAction = browserControlStrPtr("bogus") }},
		{"non-timestamp startedAt", func(s *BrowserControlSession) { s.StartedAt = "not-a-date" }},
		{"empty startedAt", func(s *BrowserControlSession) { s.StartedAt = "" }},
		{"overlong startedAt", func(s *BrowserControlSession) { s.StartedAt = strings.Repeat("2026-12-09T12:00:00.000Z", 4) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session := valid
			tc.mutate(&session)
			err := (BrowserControlState{Sessions: []BrowserControlSession{session}}).Validate()
			if !errors.Is(err, ErrInvalidBrowserControlState) {
				t.Fatalf("Validate() = %v, want ErrInvalidBrowserControlState", err)
			}
		})
	}

	ok := []struct {
		name   string
		mutate func(*BrowserControlSession)
	}{
		{"null tabId", func(s *BrowserControlSession) { s.TabID = nil }},
		{"waiting phase", func(s *BrowserControlSession) { s.Phase = BrowserControlPhaseWaiting }},
		{"detailAction press", func(s *BrowserControlSession) { s.DetailAction = browserControlStrPtr("press") }},
		{"list-tabs action", func(s *BrowserControlSession) { s.Action = "list-tabs" }},
		{"plain RFC3339 startedAt", func(s *BrowserControlSession) { s.StartedAt = "2026-12-09T12:00:00Z" }},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			session := valid
			tc.mutate(&session)
			if err := (BrowserControlState{Sessions: []BrowserControlSession{session}}).Validate(); err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestBrowserControlV1ProjectionStripsDetailAction(t *testing.T) {
	session := browserControlTestSession("s1", "tab-1", "2026-12-09T12:00:00.000Z")
	session.DetailAction = browserControlStrPtr("navigate")
	state := BrowserControlState{Sessions: []BrowserControlSession{session}}

	projected := BrowserControlV1State(state)
	if len(projected.Sessions) != 1 {
		t.Fatalf("projected sessions = %d, want 1", len(projected.Sessions))
	}
	if projected.Sessions[0].DetailAction != nil {
		t.Fatalf("projected detailAction = %v, want nil (v1 drops it)", *projected.Sessions[0].DetailAction)
	}
	if err := projected.Validate(); err != nil {
		t.Fatalf("projected Validate() = %v, want nil", err)
	}
	// The projection is a copy: mutating it must not reach the input.
	*projected.Sessions[0].TabID = "mutated"
	if *state.Sessions[0].TabID != "tab-1" {
		t.Fatalf("input mutated through projection: tabId = %s", *state.Sessions[0].TabID)
	}
	if state.Sessions[0].DetailAction == nil {
		t.Fatal("input lost its detailAction through projection")
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "detailAction") {
		t.Fatalf("projected wire carries detailAction: %s", encoded)
	}
}

func TestBrowserControlChangedEventAndCapabilityMap(t *testing.T) {
	state := BrowserControlState{Sessions: []BrowserControlSession{
		browserControlTestSession("s1", "tab-1", "2026-12-09T12:00:00.000Z"),
	}}
	event, err := BrowserControlChangedEvent(state)
	if err != nil {
		t.Fatalf("event err = %v, want nil", err)
	}
	if event["type"] != BrowserControlChangedEventType {
		t.Fatalf("event type = %v, want %s", event["type"], BrowserControlChangedEventType)
	}
	wireState, ok := event["state"].(map[string]any)
	if !ok {
		t.Fatalf("event state = %T, want map", event["state"])
	}
	sessions, ok := wireState["sessions"].([]any)
	if !ok || len(sessions) != 1 {
		t.Fatalf("event sessions = %v, want 1 entry", wireState["sessions"])
	}

	bad := state
	bad.Sessions = []BrowserControlSession{browserControlTestSession("", "", "2026-12-09T12:00:00.000Z")}
	if _, err := BrowserControlChangedEvent(bad); !errors.Is(err, ErrInvalidBrowserControlState) {
		t.Fatalf("invalid event err = %v, want ErrInvalidBrowserControlState", err)
	}

	for _, eventType := range []string{"browser-changed", "browser-control-changed"} {
		capability, ok := BrowserControlCapabilityForEventType(eventType)
		if !ok || capability != BrowserControlCapability {
			t.Errorf("event %s -> (%q, %v), want (%s, true)", eventType, capability, ok, BrowserControlCapability)
		}
	}
	if capability, ok := BrowserControlCapabilityForEventType("turn-started"); ok || capability != "" {
		t.Errorf("turn-started -> (%q, %v), want (\"\", false)", capability, ok)
	}
}

func TestBrowserControlToolMapping(t *testing.T) {
	cases := []struct {
		name string
		call BrowserControlToolCall
		want string
	}{
		{"open", BrowserControlToolCall{Tool: "open"}, "open"},
		{"list_tabs", BrowserControlToolCall{Tool: "list_tabs"}, "list-tabs"},
		{"status", BrowserControlToolCall{Tool: "status"}, "list-tabs"},
		{"snapshot", BrowserControlToolCall{Tool: "snapshot"}, "snapshot"},
		{"screenshot", BrowserControlToolCall{Tool: "screenshot"}, "screenshot"},
		{"close_tab", BrowserControlToolCall{Tool: "close_tab"}, "close-tab"},
		{"handle_dialog", BrowserControlToolCall{Tool: "handle_dialog"}, "click"},
		{"navigate back", BrowserControlToolCall{Tool: "navigate", Direction: "back"}, "back"},
		{"navigate forward", BrowserControlToolCall{Tool: "navigate", Direction: "forward"}, "forward"},
		{"navigate reload", BrowserControlToolCall{Tool: "navigate", Direction: "reload"}, "reload"},
		{"navigate other", BrowserControlToolCall{Tool: "navigate"}, "open"},
		{"click", BrowserControlToolCall{Tool: "click"}, "click"},
		{"type", BrowserControlToolCall{Tool: "type"}, "type"},
		{"fill_fields", BrowserControlToolCall{Tool: "fill_fields"}, "type"},
		{"press", BrowserControlToolCall{Tool: "press"}, "key"},
		{"hover", BrowserControlToolCall{Tool: "hover"}, "click"},
		{"scroll", BrowserControlToolCall{Tool: "scroll"}, "scroll"},
		{"select_option", BrowserControlToolCall{Tool: "select_option"}, "click"},
		{"set_checked", BrowserControlToolCall{Tool: "set_checked"}, "click"},
		{"drag", BrowserControlToolCall{Tool: "drag"}, "click"},
		{"upload_files", BrowserControlToolCall{Tool: "upload_files"}, "type"},
		{"wait_for", BrowserControlToolCall{Tool: "wait_for"}, "snapshot"},
		{"evaluate", BrowserControlToolCall{Tool: "evaluate"}, "snapshot"},
		{"set_environment", BrowserControlToolCall{Tool: "set_environment"}, "snapshot"},
		{"recording_start", BrowserControlToolCall{Tool: "recording_start"}, "screenshot"},
		{"recording_stop", BrowserControlToolCall{Tool: "recording_stop"}, "screenshot"},
		{"act passthrough", BrowserControlToolCall{Tool: "act", ActionType: "scroll"}, "scroll"},
		{"run_script", BrowserControlToolCall{Tool: "run_script"}, "click"},
		{"unknown tool", BrowserControlToolCall{Tool: "whatsit"}, "snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BrowserControlActionForToolCall(tc.call); got != tc.want {
				t.Fatalf("action(%+v) = %q, want %q", tc.call, got, tc.want)
			}
		})
	}

	details := []struct {
		tool string
		want string
		ok   bool
	}{
		{"status", "status", true},
		{"navigate", "navigate", true},
		{"press", "press", true},
		{"hover", "hover", true},
		{"drag", "drag", true},
		{"select_option", "select-option", true},
		{"set_checked", "set-checked", true},
		{"upload_files", "upload-files", true},
		{"wait_for", "wait-for", true},
		{"evaluate", "evaluate", true},
		{"set_environment", "set-environment", true},
		{"recording_start", "recording-start", true},
		{"recording_stop", "recording-stop", true},
		{"click", "", false},
		{"open", "", false},
	}
	for _, tc := range details {
		got, ok := BrowserControlDetailActionForTool(tc.tool)
		if got != tc.want || ok != tc.ok {
			t.Errorf("detail(%s) = (%q, %v), want (%q, %v)", tc.tool, got, ok, tc.want, tc.ok)
		}
		if ok && !IsBrowserControlDetailAction(got) {
			t.Errorf("detail(%s) = %q not in the wire enum", tc.tool, got)
		}
	}

	if got := BrowserControlSessionID("thread-1", "turn-2"); got != "thread-1:turn-2" {
		t.Errorf("session id = %q, want thread-1:turn-2", got)
	}
}

type browserControlLiveProducer struct{}

func (browserControlLiveProducer) Available() bool { return true }

func (browserControlLiveProducer) PrepareSecret(context.Context, BrowserSecretFinalToolCall) (BrowserSecretFinalPreparedSecret, error) {
	return BrowserSecretFinalPreparedSecret{}, nil
}

type browserControlFakeSaver struct{}

func (browserControlFakeSaver) SaveTypedLogin(context.Context, BrowserSecretTypedLoginSave) (BrowserSecretVaultSaveResult, error) {
	return BrowserSecretVaultSaveResult{}, nil
}

func TestBrowserControlVaultSkipGate(t *testing.T) {
	if got := BrowserControlVaultSkipProducerFor(nil); got != nil {
		t.Fatalf("nil bridge producer = %v, want nil interface", got)
	}
	if (BrowserControlVaultSkipProducer{}).HasBrowserVaultSkipProducer() {
		t.Fatal("zero adapter (nil bridge) reports a live producer")
	}

	// The production shape today: headless producer -> no producer.
	headless := NewBrowserSecretFinalProducerBridge(
		NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: browserControlFakeSaver{}}),
		BrowserSecretFinalHeadlessProducer{},
	)
	if BrowserControlVaultSkipProducerFor(headless).HasBrowserVaultSkipProducer() {
		t.Fatal("headless bridge reports a live vault-skip producer")
	}

	// A live producer over a saver-less registry still cannot fill
	// vaultSkip from a vault: gate stays closed.
	saverless := NewBrowserSecretFinalProducerBridge(
		NewBrowserSecretRegistry(BrowserSecretRegistryOptions{}),
		browserControlLiveProducer{},
	)
	if BrowserControlVaultSkipProducerFor(saverless).HasBrowserVaultSkipProducer() {
		t.Fatal("saver-less live bridge reports a vault-skip producer")
	}

	// Live producer + vault saver: the gate opens (the coordinator
	// re-attaches WithBrowserTailCapabilities with this adapter).
	live := NewBrowserSecretFinalProducerBridge(
		NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: browserControlFakeSaver{}}),
		browserControlLiveProducer{},
	)
	if !BrowserControlVaultSkipProducerFor(live).HasBrowserVaultSkipProducer() {
		t.Fatal("live vault-backed bridge does not report a vault-skip producer")
	}
}
