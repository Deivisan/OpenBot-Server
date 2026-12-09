package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// Hermetic tests for the usage2 lane (usage_ext.go): routes, seams,
// sanitize/announce gating, the pure withX projections, context-usage
// projection, snapshot normalization and the credits adapter. Fixtures
// reuse the package fakes (newFakeStore) and decode helpers; no disk,
// no network, no real userData.

func usageExtF64(value float64) *float64 { return &value }
func usageExtStr(value string) *string   { return &value }
func usageExtBool(value bool) *bool      { return &value }

func usageExtWin(percent float64, mins, resetsAt *float64) *AccountUsageWindow {
	return &AccountUsageWindow{UsedPercent: percent, WindowDurationMins: mins, ResetsAt: resetsAt}
}

func usageExtErrorCode(t *testing.T, res Result) string {
	t.Helper()
	body := decodeUsageCreditsBody[map[string]any](t, res)
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body = %+v, want error object", body)
	}
	code, _ := errObj["code"].(string)
	return code
}

func TestUsageExtNilSeamsHonestEmptyUnannounced(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(store, "test")
	announced := router.WithUsageExt(store, UsageExtDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a snapshot seam", announced)
	}
	for _, name := range []string{
		UsageGroupsCapability, UsageTertiaryCapability, UsageReadFailedCapability,
		UsageReadFailedReasonCapability, ContextUsageCapability, OpenBotCreditsEventsCapability,
	} {
		if usageCreditsAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	for _, path := range []string{"/v1/agents/usage", "/v1/agents/a1/usage"} {
		res := usageCreditsDispatch(t, router, "GET", path, "")
		if res.Status != 200 {
			t.Fatalf("%s status = %d, want 200 (%v)", path, res.Status, res.Body)
		}
		if got := decodeUsageCreditsBody[AccountUsage](t, res); len(got.Limits) != 0 {
			t.Fatalf("%s limits = %+v, want honest empty", path, got.Limits)
		}
		encoded, _ := json.Marshal(res.Body)
		if !strings.Contains(string(encoded), `"limits":[]`) {
			t.Fatalf("%s wire = %s, want limits rendered []", path, encoded)
		}
	}

	// Unknown agent: 404 agent_not_found (Bun getUsage(agentId)).
	res := usageCreditsDispatch(t, router, "GET", "/v1/agents/ghost/usage", "")
	if res.Status != 404 || usageExtErrorCode(t, res) != "agent_not_found" {
		t.Fatalf("ghost status = %d code = %q, want 404 agent_not_found", res.Status, usageExtErrorCode(t, res))
	}
	// Malformed id: 400 (pathIdentifier / validIdentifier parity).
	res = usageCreditsDispatch(t, router, "GET", "/v1/agents/"+strings.Repeat("x", 200)+"/usage", "")
	if res.Status != 400 {
		t.Fatalf("long id status = %d, want 400", res.Status)
	}
	// Wrong method on a known path: 405.
	res = usageCreditsDispatch(t, router, "POST", "/v1/agents/usage", `{}`)
	if res.Status != 405 {
		t.Fatalf("POST usage status = %d, want 405", res.Status)
	}
}

func usageExtRichSnapshot() AccountUsage {
	return AccountUsage{Limits: []AccountUsageLimit{
		{
			ID:               "opencode",
			Primary:          usageExtWin(10, usageExtF64(300), usageExtF64(1893456000)),
			Tertiary:         usageExtWin(40, usageExtF64(43200), usageExtF64(1893456000)),
			CreditsAvailable: usageExtBool(true),
			Groups: []AccountUsageGroup{{
				Name:      "g1",
				Models:    []string{"m1"},
				Secondary: usageExtWin(5, usageExtF64(60), nil),
			}},
		},
		{
			ID:               "opencode",
			AccountID:        usageExtStr("a0123456789abcdef"),
			Primary:          usageExtWin(1, nil, nil),
			Secondary:        usageExtWin(2, nil, nil),
			CreditsAvailable: usageExtBool(false),
		},
		ReadFailedUsageLimit("codex", usageExtStr(UsageReadFailedReasonAccountVerification)),
	}}
}

func TestUsageExtSnapshotSeamsServeAndAnnounce(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	snapshot := func(ctx context.Context) (AccountUsage, error) {
		return usageExtRichSnapshot(), nil
	}
	router := NewRouter(store, "test")
	announced := router.WithUsageExt(store, UsageExtDeps{Snapshot: snapshot})
	wantAnnounced := []string{UsageGroupsCapability, UsageTertiaryCapability, UsageReadFailedCapability, UsageReadFailedReasonCapability}
	if len(announced) != len(wantAnnounced) {
		t.Fatalf("announced = %v, want %v", announced, wantAnnounced)
	}
	for i, name := range wantAnnounced {
		if announced[i] != name {
			t.Fatalf("announced[%d] = %q, want %q", i, announced[i], name)
		}
		if !usageCreditsAnnounced(router, name) {
			t.Fatalf("%s not announced with a snapshot seam", name)
		}
	}
	for _, name := range []string{ContextUsageCapability, OpenBotCreditsEventsCapability, UsageCreditsCapability, AgentUsageLimitCapability} {
		if usageCreditsAnnounced(router, name) {
			t.Fatalf("%s announced by WithUsageExt alone (other lanes own those gates)", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Global: sign-in rows only; readFailed + reason + tertiary + groups ride.
	res := usageCreditsDispatch(t, router, "GET", "/v1/agents/usage", "")
	if res.Status != 200 {
		t.Fatalf("global status = %d (%v)", res.Status, res.Body)
	}
	got := decodeUsageCreditsBody[AccountUsage](t, res)
	if len(got.Limits) != 2 {
		t.Fatalf("global limits = %d, want 2 (sign-in opencode + codex readFailed)", len(got.Limits))
	}
	first := got.Limits[0]
	if first.Tertiary == nil || first.Tertiary.UsedPercent != 40 {
		t.Fatalf("tertiary = %+v, want the 40%% window through", first.Tertiary)
	}
	if len(first.Groups) != 1 || first.Groups[0].Name != "g1" {
		t.Fatalf("groups = %+v, want g1 through", first.Groups)
	}
	if first.CreditsAvailable == nil || !*first.CreditsAvailable {
		t.Fatalf("creditsAvailable = %v, want true through", first.CreditsAvailable)
	}
	failed := got.Limits[1]
	if !failed.ReadFailed || failed.ReadFailedReason == nil || *failed.ReadFailedReason != UsageReadFailedReasonAccountVerification {
		t.Fatalf("readFailed row = %+v, want readFailed+reason through", failed)
	}
	if failed.Primary != nil || failed.Secondary != nil {
		t.Fatalf("readFailed windows = %v/%v, want null/null", failed.Primary, failed.Secondary)
	}

	// Scoped: the agent's snapshot rides without the sign-in filter.
	res = usageCreditsDispatch(t, router, "GET", "/v1/agents/a1/usage", "")
	if res.Status != 200 {
		t.Fatalf("scoped status = %d (%v)", res.Status, res.Body)
	}
	got = decodeUsageCreditsBody[AccountUsage](t, res)
	if len(got.Limits) != 3 {
		t.Fatalf("scoped limits = %d, want 3 (account row included)", len(got.Limits))
	}
	if got.Limits[1].AccountID == nil || *got.Limits[1].AccountID != "a0123456789abcdef" {
		t.Fatalf("scoped account row = %+v, want the account limit", got.Limits[1])
	}
}

func TestUsageExtSanitizesInvalidLimits(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	bad := AccountUsage{Limits: []AccountUsageLimit{
		{ID: "bad-account", AccountID: usageExtStr("nope")},
		{ID: "bad-window", Primary: &AccountUsageWindow{UsedPercent: math.NaN()}},
		{ID: "bad-reason", ReadFailedReason: usageExtStr(UsageReadFailedReasonAccountVerification)},
		{ID: "bad-group", Groups: []AccountUsageGroup{{
			Name: "g",
			Models: func() []string {
				m := make([]string, 17)
				for i := range m {
					m[i] = "x"
				}
				return m
			}(),
		}}},
		{ID: "good", Primary: usageExtWin(3, nil, nil)},
	}}
	snapshot := func(ctx context.Context) (AccountUsage, error) { return bad, nil }
	router := NewRouter(store, "test")
	router.WithUsageExt(store, UsageExtDeps{Snapshot: snapshot})

	res := usageCreditsDispatch(t, router, "GET", "/v1/agents/usage", "")
	got := decodeUsageCreditsBody[AccountUsage](t, res)
	if len(got.Limits) != 1 || got.Limits[0].ID != "good" {
		t.Fatalf("sanitized limits = %+v, want only the valid row", got.Limits)
	}
}

func TestUsageExtScopedSeamPrecedenceAndErrors(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	calls := 0
	var seenAgent string
	scoped := func(ctx context.Context, agentID string) (AccountUsage, error) {
		calls++
		seenAgent = agentID
		return AccountUsage{Limits: []AccountUsageLimit{{ID: "scoped-producer"}}}, nil
	}
	global := func(ctx context.Context) (AccountUsage, error) {
		return AccountUsage{Limits: []AccountUsageLimit{{ID: "global-producer"}}}, nil
	}
	router := NewRouter(store, "test")
	router.WithUsageExt(store, UsageExtDeps{Snapshot: global, SnapshotForAgent: scoped})

	res := usageCreditsDispatch(t, router, "GET", "/v1/agents/a1/usage", "")
	got := decodeUsageCreditsBody[AccountUsage](t, res)
	if len(got.Limits) != 1 || got.Limits[0].ID != "scoped-producer" || seenAgent != "a1" {
		t.Fatalf("scoped = %+v (agent %q), want scoped producer for a1", got.Limits, seenAgent)
	}
	// Ghost agent: existence gate runs before any producer.
	before := calls
	res = usageCreditsDispatch(t, router, "GET", "/v1/agents/ghost/usage", "")
	if res.Status != 404 || calls != before {
		t.Fatalf("ghost status = %d calls %d->%d, want 404 without producer call", res.Status, before, calls)
	}

	// SnapshotForAgent-only wiring still announces (producer exists)
	// but the global route has no snapshot of its own: honest empty.
	router2 := NewRouter(store, "test")
	announced := router2.WithUsageExt(store, UsageExtDeps{SnapshotForAgent: scoped})
	if len(announced) != 4 {
		t.Fatalf("scoped-only announced = %v, want the 4 projection capabilities", announced)
	}
	res = usageCreditsDispatch(t, router2, "GET", "/v1/agents/usage", "")
	if got := decodeUsageCreditsBody[AccountUsage](t, res); len(got.Limits) != 0 {
		t.Fatalf("scoped-only global limits = %+v, want empty", got.Limits)
	}

	// Producer errors surface: *Error keeps its status, generic errors
	// render host_error 500 without fabricated rows.
	failing := func(ctx context.Context) (AccountUsage, error) { return AccountUsage{}, errInvalid("producer failed") }
	router3 := NewRouter(store, "test")
	router3.WithUsageExt(store, UsageExtDeps{Snapshot: failing})
	res = usageCreditsDispatch(t, router3, "GET", "/v1/agents/usage", "")
	if res.Status != 400 {
		t.Fatalf("failing producer status = %d, want 400", res.Status)
	}
	broken := func(ctx context.Context) (AccountUsage, error) { return AccountUsage{}, errors.New("boom") }
	router4 := NewRouter(store, "test")
	router4.WithUsageExt(store, UsageExtDeps{Snapshot: broken})
	res = usageCreditsDispatch(t, router4, "GET", "/v1/agents/usage", "")
	if res.Status != 500 || usageExtErrorCode(t, res) != "host_error" {
		t.Fatalf("broken producer status = %d, want 500 host_error", res.Status)
	}
}

func TestUsageExtStripProjectionsWhenUnannounced(t *testing.T) {
	stripped := stripUsageExtProjections(usageExtRichSnapshot())
	if len(stripped.Limits) != 2 {
		t.Fatalf("stripped limits = %d, want 2 (readFailed row gone)", len(stripped.Limits))
	}
	for _, limit := range stripped.Limits {
		if limit.ReadFailed || limit.Tertiary != nil || limit.Groups != nil || limit.ReadFailedReason != nil {
			t.Fatalf("stripped limit = %+v, want no projection fields", limit)
		}
	}
	sent, send := UsageEventWithoutReadFailed(AccountUsage{Limits: []AccountUsageLimit{
		ReadFailedUsageLimit("codex", nil),
	}})
	if send || len(sent.Limits) != 0 {
		t.Fatalf("all-readFailed event = %+v send=%v, want suppressed", sent, send)
	}
	sent, send = UsageEventWithoutReadFailed(AccountUsage{Limits: []AccountUsageLimit{}})
	if !send || len(sent.Limits) != 0 {
		t.Fatalf("empty event = %+v send=%v, want sent empty", sent, send)
	}
}

func usageExtLimitsOf(t *testing.T, value any) []any {
	t.Helper()
	record, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("projected = %T, want record", value)
	}
	limits, ok := record["limits"].([]any)
	if !ok {
		t.Fatalf("limits = %T, want array", record["limits"])
	}
	return limits
}

func usageExtRow(t *testing.T, value any, index int) map[string]any {
	t.Helper()
	limits := usageExtLimitsOf(t, value)
	if index >= len(limits) {
		t.Fatalf("row %d missing in %+v", index, limits)
	}
	row, ok := limits[index].(map[string]any)
	if !ok {
		t.Fatalf("row %d = %T, want record", index, limits[index])
	}
	return row
}

func TestUsageExtWithProjections(t *testing.T) {
	projected := map[string]any{"limits": []any{
		map[string]any{"id": "opencode", "primary": nil, "secondary": nil},
		map[string]any{"id": "claude", "primary": map[string]any{"usedPercent": float64(1)}, "secondary": nil},
	}}
	source := map[string]any{"limits": []any{
		map[string]any{
			"id": "opencode",
			"groups": []any{map[string]any{
				"name": "g1", "models": []any{"m1"}, "primary": nil,
				"secondary": map[string]any{"usedPercent": float64(5), "windowDurationMins": float64(60), "resetsAt": float64(123)},
			}},
			"tertiary":         map[string]any{"usedPercent": float64(42), "windowDurationMins": float64(43200), "resetsAt": float64(1893456000)},
			"readFailed":       true,
			"readFailedReason": UsageReadFailedReasonAccountVerification,
		},
		map[string]any{"id": "claude", "groups": "bad", "tertiary": "bad", "readFailed": true},
	}}

	// Groups, sending: valid row gains groups; invalid row untouched.
	out, err := WithUsageGroups(projected, source, true)
	if err != nil {
		t.Fatalf("WithUsageGroups sending: %v", err)
	}
	if groups := usageExtRow(t, out, 0)["groups"]; groups == nil {
		t.Fatal("row 0 missing groups after projection")
	}
	if _, present := usageExtRow(t, out, 1)["groups"]; present {
		t.Fatal("row 1 gained invalid groups in sending mode")
	}
	// Groups, receiving: invalid groups throw the codec error.
	if _, err := WithUsageGroups(projected, source, false); err == nil || !strings.Contains(err.Error(), "Invalid usage groups.") {
		t.Fatalf("WithUsageGroups receiving err = %v, want Invalid usage groups.", err)
	}
	// The projected input is not mutated.
	if _, present := usageExtRow(t, projected, 0)["groups"]; present {
		t.Fatal("projection mutated its input")
	}

	// Tertiary, sending/receiving.
	out, err = WithUsageTertiary(projected, source, true)
	if err != nil {
		t.Fatalf("WithUsageTertiary sending: %v", err)
	}
	tertiary, ok := usageExtRow(t, out, 0)["tertiary"].(map[string]any)
	if !ok || tertiary["usedPercent"] != float64(42) || tertiary["windowDurationMins"] != float64(43200) {
		t.Fatalf("tertiary = %+v, want the picked 42/43200 window", tertiary)
	}
	if _, err := WithUsageTertiary(projected, source, false); err == nil || !strings.Contains(err.Error(), "Invalid usage window.") {
		t.Fatalf("WithUsageTertiary receiving err = %v, want Invalid usage window.", err)
	}

	// ReadFailed: attaches only beside null windows; row 1 (primary
	// present) is untouched while sending and throws receiving.
	out, err = WithUsageReadFailed(projected, source, true)
	if err != nil {
		t.Fatalf("WithUsageReadFailed sending: %v", err)
	}
	if usageExtRow(t, out, 0)["readFailed"] != true {
		t.Fatal("row 0 missing readFailed=true")
	}
	if _, present := usageExtRow(t, out, 1)["readFailed"]; present {
		t.Fatal("row 1 gained readFailed beside a non-null primary")
	}
	if _, err := WithUsageReadFailed(projected, source, false); err == nil || !strings.Contains(err.Error(), "Invalid usage read state.") {
		t.Fatalf("WithUsageReadFailed receiving err = %v, want Invalid usage read state.", err)
	}

	// Reason rides the readFailed mark only.
	out, err = WithUsageReadFailed(out, source, true)
	if err != nil {
		t.Fatalf("re-apply readFailed: %v", err)
	}
	out, err = WithUsageReadFailedReason(out, source)
	if err != nil {
		t.Fatalf("WithUsageReadFailedReason: %v", err)
	}
	if usageExtRow(t, out, 0)["readFailedReason"] != UsageReadFailedReasonAccountVerification {
		t.Fatalf("row 0 reason = %v, want accountVerification", usageExtRow(t, out, 0)["readFailedReason"])
	}
	if _, present := usageExtRow(t, out, 1)["readFailedReason"]; present {
		t.Fatal("row 1 gained a reason without readFailed")
	}

	// Id mismatch: never attaches, never throws.
	mismatched := map[string]any{"limits": []any{
		map[string]any{"id": "opencode", "primary": nil, "secondary": nil},
	}}
	other := map[string]any{"limits": []any{
		map[string]any{"id": "different", "readFailed": true},
	}}
	out, err = WithUsageReadFailed(mismatched, other, false)
	if err != nil {
		t.Fatalf("id mismatch err = %v, want nil", err)
	}
	if _, present := usageExtRow(t, out, 0)["readFailed"]; present {
		t.Fatal("id-mismatched row gained readFailed")
	}

	// Event wrappers: only usage-changed events project.
	event := map[string]any{"type": "usage-changed", "usage": projected}
	out, err = WithUsageEventGroups(event, map[string]any{"type": "usage-changed", "usage": source}, true)
	if err != nil {
		t.Fatalf("WithUsageEventGroups: %v", err)
	}
	eventRecord := out.(map[string]any)
	if _, present := usageExtRow(t, eventRecord["usage"], 0)["groups"]; !present {
		t.Fatal("event row 0 missing groups")
	}
	out, err = WithUsageEventTertiary(map[string]any{"type": "other", "usage": projected}, map[string]any{"usage": source}, false)
	if err != nil {
		t.Fatalf("non-usage event err = %v, want passthrough", err)
	}
	if _, present := usageExtRow(t, out.(map[string]any)["usage"], 0)["tertiary"]; present {
		t.Fatal("non-usage event was projected")
	}
}

func TestUsageExtContextUsageProjection(t *testing.T) {
	stateA := map[string]any{
		"botId": "b1", "threadId": "t1", "zzz": float64(1),
		"usage": map[string]any{
			"usedTokens": float64(10), "windowTokens": float64(100), "autoCompactAt": nil, "nativeManaged": true,
			"categories": []any{
				map[string]any{"category": "messages", "tokens": float64(3), "junk": true},
				map[string]any{"category": "bogusCat", "tokens": float64(1)},
			},
			"extraUsageKey": true,
		},
		"compaction": map[string]any{
			"id": "c1", "startedAt": float64(5), "status": "completed", "reason": "otherReason", "expectedMs": float64(2000),
		},
	}
	stateB := map[string]any{
		"botId": "b2", "threadId": "t2",
		"usage":      map[string]any{"usedTokens": float64(1), "windowTokens": float64(0), "autoCompactAt": nil, "nativeManaged": false},
		"compaction": nil,
	}
	projected := map[string]any{"type": "runtime-snapshot", "snapshot": map[string]any{"keep": true}}
	source := map[string]any{"type": "runtime-snapshot", "snapshot": map[string]any{
		"contextStates":       []any{stateA, stateB},
		"threadContextStates": []any{stateA},
	}}

	out, err := WithRuntimeSnapshotContextUsage(projected, source, true)
	if err != nil {
		t.Fatalf("sending projection: %v", err)
	}
	snapshot := out.(map[string]any)["snapshot"].(map[string]any)
	if snapshot["keep"] != true {
		t.Fatal("existing snapshot keys lost")
	}
	states := snapshot["contextStates"].([]any)
	if len(states) != 1 {
		t.Fatalf("sending states = %d, want 1 (windowTokens=0 dropped)", len(states))
	}
	row := states[0].(map[string]any)
	if _, present := row["zzz"]; present {
		t.Fatal("unknown state key survived picking")
	}
	usage := row["usage"].(map[string]any)
	if _, present := usage["extraUsageKey"]; present {
		t.Fatal("unknown usage key survived picking")
	}
	categories := usage["categories"].([]any)
	if len(categories) != 1 {
		t.Fatalf("categories = %d, want 1 (bogusCat dropped)", len(categories))
	}
	cat := categories[0].(map[string]any)
	if cat["category"] != "messages" || len(cat) != 2 {
		t.Fatalf("category row = %+v, want picked {category,tokens}", cat)
	}
	compaction := row["compaction"].(map[string]any)
	if _, present := compaction["reason"]; present {
		t.Fatal("unknown compaction reason survived")
	}
	if compaction["expectedMs"] != float64(2000) {
		t.Fatalf("expectedMs = %v, want kept", compaction["expectedMs"])
	}
	if threadStates := snapshot["threadContextStates"].([]any); len(threadStates) != 1 {
		t.Fatalf("thread states = %d, want 1", len(threadStates))
	}

	// Receiving keeps the invalid state; non-array states throw.
	out, err = WithRuntimeSnapshotContextUsage(projected, source, false)
	if err != nil {
		t.Fatalf("receiving projection: %v", err)
	}
	if states := out.(map[string]any)["snapshot"].(map[string]any)["contextStates"].([]any); len(states) != 2 {
		t.Fatalf("receiving states = %d, want 2", len(states))
	}
	badSource := map[string]any{"snapshot": map[string]any{"contextStates": "nope"}}
	if _, err := WithRuntimeSnapshotContextUsage(projected, badSource, true); err == nil || !strings.Contains(err.Error(), "Invalid context states.") {
		t.Fatalf("non-array states err = %v, want Invalid context states.", err)
	}
	// Non-snapshot events pass through untouched.
	other := map[string]any{"type": "conversation"}
	out, err = WithRuntimeSnapshotContextUsage(other, source, true)
	if err != nil || out.(map[string]any)["type"] != "conversation" {
		t.Fatalf("passthrough = %v err %v", out, err)
	}

	// Typed validator mirrors isV1ContextState.
	valid := ContextState{
		BotID: "b1", ThreadID: "t1",
		Usage:      &ContextUsage{UsedTokens: 1, WindowTokens: 10, NativeManaged: true},
		Compaction: &ContextCompaction{ID: "c1", StartedAt: 1, Status: "running"},
	}
	if !valid.Valid() {
		t.Fatal("typed valid state rejected")
	}
	valid.Usage.WindowTokens = 0
	if valid.Valid() {
		t.Fatal("windowTokens=0 accepted")
	}
	valid.Usage.WindowTokens = 10
	valid.Usage.Categories = []ContextUsageCategory{
		{Category: "messages", Tokens: 1},
		{Category: "messages", Tokens: 2},
	}
	if valid.Valid() {
		t.Fatal("duplicate categories accepted")
	}
}

func TestUsageExtNormalizeAccountUsage(t *testing.T) {
	longName := strings.Repeat("n", 200)
	input := map[string]any{
		"rateLimits": map[string]any{
			"limitId":   "opencode",
			"primary":   map[string]any{"usedPercent": float64(120), "windowDurationMins": float64(300), "resetsAt": float64(111)},
			"secondary": nil,
			"credits":   map[string]any{"available": true},
		},
		"groups": []any{map[string]any{
			"name":      longName,
			"models":    []any{"m1", "m2"},
			"primary":   nil,
			"secondary": map[string]any{"usedPercent": float64(5)},
		}},
		"tertiary":        map[string]any{"usedPercent": float64(9)},
		"sharedQuotaWith": "claude",
	}
	usage := NormalizeAccountUsage(input, "")
	if len(usage.Limits) != 1 {
		t.Fatalf("limits = %d, want 1", len(usage.Limits))
	}
	limit := usage.Limits[0]
	if limit.ID != "opencode" {
		t.Fatalf("id = %q, want limitId opencode", limit.ID)
	}
	if limit.Primary == nil || limit.Primary.UsedPercent != 100 {
		t.Fatalf("primary = %+v, want percent clamped to 100", limit.Primary)
	}
	if limit.CreditsAvailable == nil || !*limit.CreditsAvailable {
		t.Fatalf("creditsAvailable = %v, want true", limit.CreditsAvailable)
	}
	if len(limit.Groups) != 1 || utf16Len(limit.Groups[0].Name) != 128 {
		t.Fatalf("groups = %+v, want one group with name truncated to 128 UTF-16 units", limit.Groups)
	}
	if limit.Tertiary == nil || limit.Tertiary.UsedPercent != 9 {
		t.Fatalf("tertiary = %+v, want attached", limit.Tertiary)
	}
	if limit.SharedQuotaWith == nil || *limit.SharedQuotaWith != "claude" {
		t.Fatalf("sharedQuotaWith = %v, want claude", limit.SharedQuotaWith)
	}

	// credits present but empty defines creditsAvailable=false.
	usage = NormalizeAccountUsage(map[string]any{
		"rateLimits": map[string]any{"primary": nil, "credits": map[string]any{}},
	}, "")
	if len(usage.Limits) != 1 || usage.Limits[0].ID != "codex" {
		t.Fatalf("fallback limits = %+v, want codex fallback id", usage.Limits)
	}
	if usage.Limits[0].CreditsAvailable == nil || *usage.Limits[0].CreditsAvailable {
		t.Fatalf("creditsAvailable = %v, want defined false", usage.Limits[0].CreditsAvailable)
	}

	// Null rateLimits answers the empty snapshot (Bun NO_USAGE path).
	usage = NormalizeAccountUsage(nil, "")
	if len(usage.Limits) != 0 {
		t.Fatalf("nil input limits = %+v, want empty", usage.Limits)
	}
	usage = NormalizeAccountUsage(map[string]any{"rateLimits": nil}, "")
	if len(usage.Limits) != 0 {
		t.Fatalf("null rateLimits limits = %+v, want empty", usage.Limits)
	}

	// Model selection over rateLimitsByLimitId (selectModelRateLimits).
	usage = NormalizeAccountUsage(map[string]any{
		"rateLimitsByLimitId": map[string]any{
			"codex": map[string]any{"limitName": " GPT-X ", "primary": map[string]any{"usedPercent": float64(7)}},
			"other": map[string]any{"primary": map[string]any{"usedPercent": float64(8)}},
		},
	}, "gpt-x")
	if len(usage.Limits) != 1 || usage.Limits[0].ID != "codex" || usage.Limits[0].Primary.UsedPercent != 7 {
		t.Fatalf("model-selected limits = %+v, want the GPT-X entry", usage.Limits)
	}
}

func TestUsageExtOpenCodeGoUsage(t *testing.T) {
	body := map[string]any{"usage": map[string]any{
		"rolling": map[string]any{"percent": float64(10), "resetsAt": "2026-12-09T16:00:00Z"},
		"weekly":  map[string]any{"percent": float64(50), "resetsAt": "2026-12-15T00:00:00Z"},
		"monthly": map[string]any{"percent": float64(50), "resetsAt": "2027-01-01T00:00:00Z"},
	}}
	usage := OpenCodeGoUsage(body)
	if len(usage.Limits) != 1 {
		t.Fatalf("limits = %d, want 1", len(usage.Limits))
	}
	limit := usage.Limits[0]
	if limit.ID != "opencode" {
		t.Fatalf("id = %q, want opencode", limit.ID)
	}
	if limit.Primary == nil || *limit.Primary.WindowDurationMins != 300 || limit.Primary.UsedPercent != 10 {
		t.Fatalf("primary = %+v, want rolling 10/300", limit.Primary)
	}
	wantReset, _ := time.Parse(time.RFC3339, "2026-12-09T16:00:00Z")
	if limit.Primary.ResetsAt == nil || *limit.Primary.ResetsAt != float64(wantReset.UnixMilli())/1000 {
		t.Fatalf("resetsAt = %v, want epoch seconds", limit.Primary.ResetsAt)
	}
	// Tie at 50: bindingWindow keeps weekly as secondary, monthly tertiary.
	if limit.Secondary == nil || *limit.Secondary.WindowDurationMins != 10080 {
		t.Fatalf("secondary = %+v, want weekly (10080)", limit.Secondary)
	}
	if limit.Tertiary == nil || *limit.Tertiary.WindowDurationMins != 43200 {
		t.Fatalf("tertiary = %+v, want monthly (43200)", limit.Tertiary)
	}

	// Both full: the later reset binds.
	body2 := map[string]any{"usage": map[string]any{
		"weekly":  map[string]any{"percent": float64(100), "resetsAt": "2026-12-10T00:00:00Z"},
		"monthly": map[string]any{"percent": float64(100), "resetsAt": "2026-12-20T00:00:00Z"},
	}}
	limit = OpenCodeGoUsage(body2).Limits[0]
	if limit.Secondary == nil || *limit.Secondary.WindowDurationMins != 43200 {
		t.Fatalf("both-full secondary = %+v, want monthly (later reset)", limit.Secondary)
	}
	if limit.Tertiary == nil || *limit.Tertiary.WindowDurationMins != 10080 {
		t.Fatalf("both-full tertiary = %+v, want weekly", limit.Tertiary)
	}

	// Clamp + no-usage shapes.
	clamped := OpenCodeGoUsage(map[string]any{"usage": map[string]any{
		"rolling": map[string]any{"percent": float64(150)},
	}})
	if len(clamped.Limits) != 1 || clamped.Limits[0].Primary.UsedPercent != 100 {
		t.Fatalf("clamped = %+v, want percent 100", clamped.Limits)
	}
	for name, input := range map[string]any{
		"nil body":    nil,
		"empty usage": map[string]any{"usage": map[string]any{}},
		"bad percent": map[string]any{"usage": map[string]any{"rolling": map[string]any{"percent": "x"}}},
	} {
		if got := OpenCodeGoUsage(input); len(got.Limits) != 0 {
			t.Errorf("%s limits = %+v, want empty (NO_USAGE)", name, got.Limits)
		}
	}
}

func TestUsageExtCreditsAdapter(t *testing.T) {
	limits := []AccountUsageLimit{
		{ID: "opencode", CreditsAvailable: usageExtBool(true)},
		{ID: "claude"},
		{ID: "opencode", AccountID: usageExtStr("a0123456789abcdef"), CreditsAvailable: usageExtBool(false)},
	}
	rows := CreditsOfLimits(limits, false)
	if len(rows) != 1 || rows[0] != (UsageCreditAccount{Provider: "opencode", AccountID: "default", Available: true}) {
		t.Fatalf("sign-in rows = %+v, want only opencode/default/true", rows)
	}
	rows = CreditsOfLimits(limits, true)
	if len(rows) != 2 || rows[1].AccountID != "a0123456789abcdef" || rows[1].Available {
		t.Fatalf("all rows = %+v, want the account row second", rows)
	}

	// The adapter feeds the existing usage-credits route + gate.
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	snapshot := func(ctx context.Context) (AccountUsage, error) {
		return AccountUsage{Limits: limits}, nil
	}
	router := NewRouter(store, "test")
	router.WithUsageCredits(UsageCreditsDeps{Credits: UsageCreditsFuncFromSnapshot(snapshot, false)})
	router.WithUsageExt(store, UsageExtDeps{Snapshot: snapshot})
	if !usageCreditsAnnounced(router, UsageCreditsCapability) {
		t.Fatal("usage-credits-v1 not announced with the adapter seam wired")
	}
	res := usageCreditsDispatch(t, router, "POST", "/v1/usage-credits/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("credits list status = %d (%v)", res.Status, res.Body)
	}
	type creditsWire struct {
		Accounts []UsageCreditAccount `json:"accounts"`
	}
	got := decodeUsageCreditsBody[creditsWire](t, res)
	if len(got.Accounts) != 1 || got.Accounts[0].Provider != "opencode" || !got.Accounts[0].Available {
		t.Fatalf("credits accounts = %+v, want the sign-in row", got.Accounts)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with both attaches: %v", err)
	}
}

func TestUsageExtCreditEvents(t *testing.T) {
	ev, err := ParseOpenBotCreditsChangedEvent([]byte(`{"type":"openbot-credits-changed","extra":1}`))
	if err != nil || ev.Type != EventOpenBotCreditsChanged {
		t.Fatalf("parse openbot = %+v err %v", ev, err)
	}
	for _, bad := range []string{`{"type":"usage-changed"}`, `[1]`, `nope`} {
		if _, err := ParseOpenBotCreditsChangedEvent([]byte(bad)); err == nil {
			t.Fatalf("parse %q accepted, want error", bad)
		}
	}
	ev2, err := ParseUsageCreditsChangedEvent([]byte(`{"type":"usage-credits-changed"}`))
	if err != nil || ev2.Type != EventUsageCreditsChanged {
		t.Fatalf("parse usage credits = %+v err %v", ev2, err)
	}
	if _, err := ParseUsageCreditsChangedEvent([]byte(`{"type":"openbot-credits-changed"}`)); err == nil {
		t.Fatal("cross-type event accepted, want error")
	}
	if NewOpenBotCreditsChangedEvent().Type != "openbot-credits-changed" {
		t.Fatal("constructor type mismatch")
	}
	if NewUsageCreditsChangedEvent().Type != "usage-credits-changed" {
		t.Fatal("constructor type mismatch")
	}
}
