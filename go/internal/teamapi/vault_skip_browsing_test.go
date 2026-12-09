package teamapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- browser-vault-skip-v1 ----------------------------------------------------

func vaultSkipDecoded(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return value
}

func vaultSkipRecord(t *testing.T, value any) map[string]any {
	t.Helper()
	record, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value = %T, want record", value)
	}
	return record
}

// TestRestoreBrowserVaultSkipEvent covers the event surface: every
// valid reason copies onto the projected request, a source without
// vaultSkip leaves the target untouched, and an unknown reason is
// the Bun throw.
func TestRestoreBrowserVaultSkipEvent(t *testing.T) {
	for _, reason := range BrowserVaultSkipReasonList() {
		projected := vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"agentId":"a1","threadId":"t1","turnId":"u1","tabId":"tab1"}}`)
		source := vaultSkipDecoded(t, fmt.Sprintf(`{"type":"browser-takeover-requested","request":{"requestId":7,"vaultSkip":%q}}`, reason))
		out, err := RestoreBrowserVaultSkip(projected, source)
		if err != nil {
			t.Fatalf("reason %s: err = %v, want nil", reason, err)
		}
		request := vaultSkipRecord(t, vaultSkipRecord(t, out)["request"])
		if request["vaultSkip"] != reason {
			t.Errorf("reason %s: vaultSkip = %v, want %s", reason, request["vaultSkip"], reason)
		}
		// Input is never mutated.
		original := vaultSkipRecord(t, projected.(map[string]any)["request"])
		if _, present := original["vaultSkip"]; present {
			t.Errorf("reason %s: projected input mutated: %v", reason, original)
		}
	}

	projected := vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"tabId":"tab1"}}`)
	out, err := RestoreBrowserVaultSkip(projected, vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7}}`))
	if err != nil {
		t.Fatalf("no-skip err = %v, want nil", err)
	}
	if _, present := vaultSkipRecord(t, vaultSkipRecord(t, out)["request"])["vaultSkip"]; present {
		t.Fatalf("no-skip source produced a vaultSkip: %v", out)
	}

	_, err = RestoreBrowserVaultSkip(projected,
		vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"vaultSkip":"bogus"}}`))
	if !errors.Is(err, ErrInvalidBrowserVaultSkipReason) {
		t.Fatalf("invalid reason err = %v, want ErrInvalidBrowserVaultSkipReason", err)
	}
	if _, err := RestoreBrowserVaultSkip(projected,
		vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"vaultSkip":3}}`)); !errors.Is(err, ErrInvalidBrowserVaultSkipReason) {
		t.Fatalf("numeric reason err = %v, want ErrInvalidBrowserVaultSkipReason", err)
	}
}

// TestRestoreBrowserVaultSkipSnapshot covers the runtime-snapshot
// surface: entries restore by requestId match only, and a bad
// reason on a matched entry invalidates the whole restore.
func TestRestoreBrowserVaultSkipSnapshot(t *testing.T) {
	projected := vaultSkipDecoded(t, `{"type":"runtime-snapshot","snapshot":{"pendingBrowserTakeovers":[{"requestId":1,"tabId":"t1"},{"requestId":2,"tabId":"t2"}]}}`)
	source := vaultSkipDecoded(t, `{"type":"runtime-snapshot","snapshot":{"pendingBrowserTakeovers":[{"requestId":2,"vaultSkip":"no-secret"}]}}`)
	out, err := RestoreBrowserVaultSkip(projected, source)
	if err != nil {
		t.Fatalf("snapshot err = %v, want nil", err)
	}
	entries := vaultSkipRecord(t, out)["snapshot"].(map[string]any)["pendingBrowserTakeovers"].([]any)
	if _, present := entries[0].(map[string]any)["vaultSkip"]; present {
		t.Errorf("unmatched entry gained vaultSkip: %v", entries[0])
	}
	if got := entries[1].(map[string]any)["vaultSkip"]; got != "no-secret" {
		t.Errorf("matched entry vaultSkip = %v, want no-secret", got)
	}

	_, err = RestoreBrowserVaultSkip(projected,
		vaultSkipDecoded(t, `{"type":"runtime-snapshot","snapshot":{"pendingBrowserTakeovers":[{"requestId":1,"vaultSkip":"nope"}]}}`))
	if !errors.Is(err, ErrInvalidBrowserVaultSkipReason) {
		t.Fatalf("snapshot invalid err = %v, want ErrInvalidBrowserVaultSkipReason", err)
	}

	// Non-record shapes and unrelated event types pass through.
	for _, tc := range []struct {
		name      string
		projected any
		source    any
	}{
		{"projected not record", []any{1}, vaultSkipDecoded(t, `{}`)},
		{"source not record", vaultSkipDecoded(t, `{"type":"runtime-snapshot"}`), "x"},
		{"other event type", vaultSkipDecoded(t, `{"type":"turn-started"}`), vaultSkipDecoded(t, `{"type":"turn-started","vaultSkip":"no-secret"}`)},
		{"snapshot without takeovers", vaultSkipDecoded(t, `{"type":"runtime-snapshot","snapshot":{}}`), vaultSkipDecoded(t, `{"type":"runtime-snapshot","snapshot":{}}`)},
	} {
		got, err := RestoreBrowserVaultSkip(tc.projected, tc.source)
		if err != nil {
			t.Errorf("%s: err = %v, want nil", tc.name, err)
		}
		if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", tc.projected) {
			t.Errorf("%s: got %v, want projected unchanged", tc.name, got)
		}
	}
}

// TestRestoreBrowserVaultSkipForPeerGate pins the encode gate: a
// peer that did not claim the capability (non-nil list without it)
// receives the projected value unchanged; a nil list passes.
func TestRestoreBrowserVaultSkipForPeerGate(t *testing.T) {
	projected := vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"tabId":"t1"}}`)
	source := vaultSkipDecoded(t, `{"type":"browser-takeover-requested","request":{"requestId":7,"vaultSkip":"field-kind"}}`)

	out, err := RestoreBrowserVaultSkipForPeer(projected, source, []string{})
	if err != nil {
		t.Fatalf("no-cap err = %v, want nil", err)
	}
	if _, present := vaultSkipRecord(t, vaultSkipRecord(t, out)["request"])["vaultSkip"]; present {
		t.Fatalf("no-cap peer received vaultSkip: %v", out)
	}

	out, err = RestoreBrowserVaultSkipForPeer(projected, source, nil)
	if err != nil {
		t.Fatalf("nil-list err = %v, want nil", err)
	}
	if got := vaultSkipRecord(t, vaultSkipRecord(t, out)["request"])["vaultSkip"]; got != "field-kind" {
		t.Fatalf("nil-list vaultSkip = %v, want field-kind (local socket passes)", got)
	}

	out, err = RestoreBrowserVaultSkipForPeer(projected, source, []string{BrowserVaultSkipCapability})
	if err != nil {
		t.Fatalf("cap err = %v, want nil", err)
	}
	if got := vaultSkipRecord(t, vaultSkipRecord(t, out)["request"])["vaultSkip"]; got != "field-kind" {
		t.Fatalf("cap vaultSkip = %v, want field-kind", got)
	}
	if BrowserVaultSkipForPeer([]string{"other-v1"}) {
		t.Error("BrowserVaultSkipForPeer(other) = true, want false")
	}
}

// TestWireBrowserTakeoverRequest covers the producer-side wire
// builder: full and minimal shapes, and every validation the
// isBrowserTakeoverRequest contract applies.
func TestWireBrowserTakeoverRequest(t *testing.T) {
	full, err := WireBrowserTakeoverRequest(BrowserTakeoverRequestWire{
		RequestID: json.RawMessage("7"),
		AgentID:   "a1", ThreadID: "t1", TurnID: "u1", TabID: "tab1",
		Secret:    &BrowserSecretWire{Method: "password", Origin: "https://example.com", Digits: 6, RequiresReload: true},
		Reason:    "sign-in-blocked",
		VaultSkip: "agent-script",
	})
	if err != nil {
		t.Fatalf("full wire err = %v, want nil", err)
	}
	if full["vaultSkip"] != "agent-script" || full["reason"] != "sign-in-blocked" || full["tabId"] != "tab1" {
		t.Fatalf("full wire = %v", full)
	}
	secret, _ := full["secret"].(map[string]any)
	if secret["method"] != "password" || secret["origin"] != "https://example.com" || secret["digits"] != 6 || secret["requiresReload"] != true {
		t.Fatalf("secret wire = %v", secret)
	}
	if raw := string(full["requestId"].(json.RawMessage)); raw != "7" {
		t.Fatalf("requestId wire = %s, want numeric 7 verbatim", raw)
	}

	minimal, err := WireBrowserTakeoverRequest(BrowserTakeoverRequestWire{
		RequestID: json.RawMessage(`"req-9"`),
		AgentID:   "a1", ThreadID: "t1", TurnID: "u1", TabID: "tab1",
		Secret: &BrowserSecretWire{Method: "otp", Origin: "https://example.com", Digits: 6},
	})
	if err != nil {
		t.Fatalf("minimal wire err = %v, want nil", err)
	}
	for _, absent := range []string{"reason", "vaultSkip"} {
		if _, present := minimal[absent]; present {
			t.Errorf("minimal wire carries %s: %v", absent, minimal)
		}
	}
	if _, present := minimal["secret"].(map[string]any)["requiresReload"]; present {
		t.Errorf("minimal secret carries requiresReload=false key: %v", minimal["secret"])
	}

	base := BrowserTakeoverRequestWire{
		RequestID: json.RawMessage("7"),
		AgentID:   "a1", ThreadID: "t1", TurnID: "u1", TabID: "tab1",
	}
	invalid := []struct {
		name   string
		mutate func(req *BrowserTakeoverRequestWire)
	}{
		{"empty tabId", func(req *BrowserTakeoverRequestWire) { req.TabID = "" }},
		{"oversize agentId", func(req *BrowserTakeoverRequestWire) { req.AgentID = strings.Repeat("a", 129) }},
		{"missing requestId", func(req *BrowserTakeoverRequestWire) { req.RequestID = nil }},
		{"bool requestId", func(req *BrowserTakeoverRequestWire) { req.RequestID = json.RawMessage("true") }},
		{"bad vaultSkip", func(req *BrowserTakeoverRequestWire) { req.VaultSkip = "other-username" }},
		{"bad reason", func(req *BrowserTakeoverRequestWire) { req.Reason = "whatever" }},
		{"secret bad method", func(req *BrowserTakeoverRequestWire) {
			req.Secret = &BrowserSecretWire{Method: "sms", Origin: "https://example.com", Digits: 6}
		}},
		{"secret digits out of range", func(req *BrowserTakeoverRequestWire) {
			req.Secret = &BrowserSecretWire{Method: "otp", Origin: "https://example.com", Digits: 3}
		}},
		{"secret http origin", func(req *BrowserTakeoverRequestWire) {
			req.Secret = &BrowserSecretWire{Method: "password", Origin: "http://example.com", Digits: 6}
		}},
		{"secret origin with path", func(req *BrowserTakeoverRequestWire) {
			req.Secret = &BrowserSecretWire{Method: "password", Origin: "https://example.com/login", Digits: 6}
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.mutate(&req)
			if _, err := WireBrowserTakeoverRequest(req); err == nil {
				t.Fatalf("wire = nil error, want validation failure")
			}
		})
	}
}

// TestPendingBrowserTakeoversOverCurrentHolds pins the producer
// state honestly: today's ACP holds (approval + question) carry no
// tab/secret/vault signal, so the projection is empty — nothing is
// announced and nothing is fabricated.
func TestPendingBrowserTakeoversOverCurrentHolds(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a1"),
		questionHold("8", "a1"),
	}}
	if got := PendingBrowserTakeovers(src); len(got) != 0 {
		t.Fatalf("takeovers over ACP holds = %v, want empty (no tab/secret/vault signal yet)", got)
	}
	if got := PendingBrowserTakeovers(nil); got != nil {
		t.Fatalf("takeovers over nil source = %v, want nil", got)
	}
}

// TestDeclareBrowserVaultSkipCapabilityUnannounced pins the
// announcement policy: declared, idempotent, never announced until
// a producer exists (Bun announces it by fallthrough once one does).
func TestDeclareBrowserVaultSkipCapabilityUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	names := router.DeclareBrowserVaultSkipCapability()
	if len(names) != 1 || names[0] != BrowserVaultSkipCapability {
		t.Fatalf("declared = %v, want [%s]", names, BrowserVaultSkipCapability)
	}
	router.DeclareBrowserVaultSkipCapability()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate = %v, want nil (no routes to serve)", err)
	}
	for _, capability := range router.Capabilities() {
		if capability == BrowserVaultSkipCapability {
			t.Fatalf("capability announced without a producer: %v", router.Capabilities())
		}
	}
	count := 0
	for _, def := range router.defs {
		if def.Name == BrowserVaultSkipCapability {
			count++
			if def.Announced {
				t.Errorf("def announced = true, want false until producer lands")
			}
		}
	}
	if count != 1 {
		t.Fatalf("manifest entries for %s = %d, want exactly 1 (idempotent declare)", BrowserVaultSkipCapability, count)
	}

	// Reason list is a copy; mutating it cannot corrupt the canon.
	list := BrowserVaultSkipReasonList()
	list[0] = "mutated"
	if BrowserVaultSkipReasonList()[0] != "agent-script" || IsBrowserVaultSkipReason("mutated") {
		t.Fatal("reason canon corrupted through the returned slice")
	}
	if !IsBrowserVaultSkipReason("vault-unreadable") || IsBrowserVaultSkipReason("other-username") {
		t.Fatal("IsBrowserVaultSkipReason disagrees with the Bun enum")
	}
}

// --- browsing-memory recording -----------------------------------------------

func newBrowsingLogForTest(t *testing.T, now *int64) *UserBrowsingLogStore {
	t.Helper()
	return &UserBrowsingLogStore{
		Path: filepath.Join(t.TempDir(), BrowsingStepsFileName),
		Now:  func() int64 { return *now },
	}
}

func browsingPageInput(host, path, title string) UserBrowsingStepInput {
	in := UserBrowsingStepInput{Kind: "page", Host: host, Path: path}
	if title != "" {
		in.Title = strPtr(title)
	}
	return in
}

func browsingClickInput(host, path, role, name string) UserBrowsingStepInput {
	in := UserBrowsingStepInput{Kind: "click", Host: host, Path: path}
	if role != "" {
		in.Role = strPtr(role)
	}
	if name != "" {
		in.Name = strPtr(name)
	}
	return in
}

func mustRecord(t *testing.T, s *UserBrowsingLogStore, agentID string, in UserBrowsingStepInput, wantChanged bool) {
	t.Helper()
	changed, err := s.Record(agentID, in)
	if err != nil {
		t.Fatalf("Record(%s) err = %v, want nil", in.Kind, err)
	}
	if changed != wantChanged {
		t.Fatalf("Record(%s %s) changed = %v, want %v", in.Kind, in.Path, changed, wantChanged)
	}
}

// TestBrowsingStepText covers the Bun stepText collapse/truncate.
func TestBrowsingStepText(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		limit int
		want  string
	}{
		{"collapse and trim", "  hello \n\t  world  ", 80, "hello world"},
		{"short untouched", "settings", 80, "settings"},
		{"empty", "   ", 80, ""},
		{"exactly at limit", strings.Repeat("a", 80), 80, strings.Repeat("a", 80)},
		{"over limit ellipsizes", strings.Repeat("a", 81), 80, strings.Repeat("a", 79) + "…"},
		{"small limit", "hello world", 5, "hell…"},
		{"limit below one", "hello", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BrowsingStepText(tc.text, tc.limit); got != tc.want {
				t.Fatalf("BrowsingStepText = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBrowsingStepPlace covers stepPlace: scheme/host gate, ":id"
// collapse for code-like segments, and the 120-unit caps.
func TestBrowsingStepPlace(t *testing.T) {
	cases := []struct {
		name     string
		rawURL   string
		wantHost string
		wantPath string
		wantOK   bool
	}{
		{"plain https", "https://example.com/settings/profile", "example.com", "/settings/profile", true},
		{"empty path reads as slash", "https://example.com", "example.com", "/", true},
		{"http ok", "http://example.com/a", "example.com", "/a", true},
		{"long segment collapses", "https://example.com/u/" + strings.Repeat("ab12", 10), "example.com", "/u/:id", true},
		{"hex id segment collapses", "https://example.com/t/9f3ab21c", "example.com", "/t/:id", true},
		{"mixed id segment collapses", "https://example.com/t/abc123def456ghi7", "example.com", "/t/:id", true},
		{"word segment kept", "https://example.com/t/settings-page", "example.com", "/t/settings-page", true},
		{"ftp refused", "ftp://example.com/a", "", "", false},
		{"no host refused", "https:///a", "", "", false},
		{"garbage refused", "not a url", "", "", false},
		{"relative refused", "/settings", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, path, ok := BrowsingStepPlace(tc.rawURL)
			if ok != tc.wantOK || host != tc.wantHost || path != tc.wantPath {
				t.Fatalf("place(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.rawURL, host, path, ok, tc.wantHost, tc.wantPath, tc.wantOK)
			}
		})
	}
}

// TestBrowsingStepAllowed flips every Bun recording-gate condition.
func TestBrowsingStepAllowed(t *testing.T) {
	allowed := BrowsingStepGate{
		OwnerAgentID:          "a1",
		TakeoverOrUserControl: true,
		AgentMemoryActive:     true,
	}
	cases := []struct {
		name    string
		mutate  func(g *BrowsingStepGate)
		enabled bool
		want    bool
	}{
		{"all conditions met", func(g *BrowsingStepGate) {}, true, true},
		{"preference off", func(g *BrowsingStepGate) {}, false, false},
		{"no owner agent", func(g *BrowsingStepGate) { g.OwnerAgentID = "" }, true, false},
		{"secret tab", func(g *BrowsingStepGate) { g.SecretTab = true }, true, false},
		{"private tab", func(g *BrowsingStepGate) { g.PrivateTab = true }, true, false},
		{"destroyed tab", func(g *BrowsingStepGate) { g.Destroyed = true }, true, false},
		{"plain tab (no takeover/user-control)", func(g *BrowsingStepGate) { g.TakeoverOrUserControl = false }, true, false},
		{"teach recording owns the tab", func(g *BrowsingStepGate) { g.TeachRecording = true }, true, false},
		{"builtin memory inactive", func(g *BrowsingStepGate) { g.AgentMemoryActive = false }, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := allowed
			tc.mutate(&gate)
			if got := BrowsingStepAllowed(gate, tc.enabled); got != tc.want {
				t.Fatalf("allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUserBrowsingRecordPendingPersist covers the happy path: page
// and click steps stamp from the clock, persist in the Bun file
// shape, and reload identically. Pending returns a defensive copy.
func TestUserBrowsingRecordPendingPersist(t *testing.T) {
	var now int64 = 1_700_000_000_000
	log := newBrowsingLogForTest(t, &now)

	mustRecord(t, log, "a1", browsingPageInput("example.com", "/settings", "Settings"), true)
	now += 1000
	mustRecord(t, log, "a1", browsingClickInput("example.com", "/settings", "button", "Save"), true)
	mustRecord(t, log, "a2", browsingPageInput("other.example", "/", ""), true)

	steps := log.Pending("a1")
	if len(steps) != 2 {
		t.Fatalf("pending a1 = %v, want 2 steps", steps)
	}
	if steps[0].Kind != "page" || steps[0].At != 1_700_000_000_000 || steps[0].Title == nil || *steps[0].Title != "Settings" {
		t.Fatalf("page step = %+v", steps[0])
	}
	if steps[1].Kind != "click" || steps[1].At != 1_700_000_001_000 || steps[1].Role == nil || *steps[1].Role != "button" || steps[1].Name == nil || *steps[1].Name != "Save" {
		t.Fatalf("click step = %+v", steps[1])
	}

	// Defensive copy: mutating the returned slice/pointers cannot
	// corrupt the store.
	*steps[0].Title = "mutated"
	steps[1].Kind = "mutated"
	again := log.Pending("a1")
	if *again[0].Title != "Settings" || again[1].Kind != "click" {
		t.Fatalf("store corrupted through Pending copy: %+v", again)
	}

	// On-disk shape is the Bun v1 file; a fresh store reloads it.
	var f browsingStepsFile
	if err := store.ReadJSON(log.Path, &f); err != nil {
		t.Fatalf("read steps file: %v", err)
	}
	if f.Version != 1 || len(f.Agents) != 2 {
		t.Fatalf("steps file = %+v, want v1 with 2 agents", f)
	}
	reloaded := &UserBrowsingLogStore{Path: log.Path, Now: func() int64 { return now }}
	if got := reloaded.Pending("a1"); len(got) != 2 || got[1].Name == nil || *got[1].Name != "Save" {
		t.Fatalf("reloaded pending = %+v, want the 2 persisted steps", got)
	}
	if got := len(reloaded.Pending("nobody")); got != 0 {
		t.Fatalf("pending unknown agent = %d steps, want 0", got)
	}
}

// TestUserBrowsingPageCoalesce pins the Bun dedup rule and that
// clicks never coalesce — and that no other kind (e.g. a form
// fill/typing step) is recordable at all.
func TestUserBrowsingPageCoalesce(t *testing.T) {
	var now int64 = 1000
	log := newBrowsingLogForTest(t, &now)

	mustRecord(t, log, "a1", browsingPageInput("example.com", "/a", "First"), true)
	// Same place, no new title: no-op.
	mustRecord(t, log, "a1", browsingPageInput("example.com", "/a", ""), false)
	// Same place, same title: no-op.
	mustRecord(t, log, "a1", browsingPageInput("example.com", "/a", "First"), false)
	// Same place, new title: replaces the last step in place.
	now = 2000
	mustRecord(t, log, "a1", browsingPageInput("example.com", "/a", "Second"), true)
	steps := log.Pending("a1")
	if len(steps) != 1 || steps[0].Title == nil || *steps[0].Title != "Second" || steps[0].At != 2000 {
		t.Fatalf("coalesced = %+v, want one step titled Second at 2000", steps)
	}
	// A click at the same place always appends.
	mustRecord(t, log, "a1", browsingClickInput("example.com", "/a", "link", "Go"), true)
	// And a page after a click appends (last step is not a page).
	mustRecord(t, log, "a1", browsingPageInput("example.com", "/a", "Second"), true)
	if got := len(log.Pending("a1")); got != 3 {
		t.Fatalf("pending = %d steps, want 3", got)
	}

	// Only page/click exist: Bun records no form fills or typing.
	for _, kind := range []string{"type", "fill", "submit", "scroll", ""} {
		if _, err := log.Record("a1", UserBrowsingStepInput{Kind: kind, Host: "example.com", Path: "/a"}); err == nil {
			t.Errorf("kind %q recorded, want refusal (Bun records page/click only)", kind)
		}
	}
	if _, err := log.Record("", browsingPageInput("example.com", "/b", "")); err == nil {
		t.Error("empty agent recorded, want refusal")
	}
	if _, err := log.Record("a1", browsingPageInput("", "/b", "")); err == nil {
		t.Error("empty host recorded, want refusal")
	}
	if got := len(log.Pending("a1")); got != 3 {
		t.Fatalf("pending after refusals = %d, want still 3", got)
	}
}

// TestUserBrowsingCapAndRetention pins the 80-step tail cap and the
// 30-day retention (pending filter and prune-on-change).
func TestUserBrowsingCapAndRetention(t *testing.T) {
	var now int64 = 10_000
	log := newBrowsingLogForTest(t, &now)
	for i := 0; i < 85; i++ {
		mustRecord(t, log, "a1", browsingClickInput("example.com", fmt.Sprintf("/p%d", i), "link", ""), true)
	}
	steps := log.Pending("a1")
	if len(steps) != BrowsingStepsPerAgent {
		t.Fatalf("pending = %d steps, want cap %d", len(steps), BrowsingStepsPerAgent)
	}
	if steps[0].Path != "/p5" || steps[len(steps)-1].Path != "/p84" {
		t.Fatalf("tail window = %s..%s, want /p5../p84", steps[0].Path, steps[len(steps)-1].Path)
	}

	// Retention: beyond 30 days nothing is pending, and the next
	// record prunes the expired agent from the file entirely.
	now += UserBrowsingRetentionMS + 1
	if got := len(log.Pending("a1")); got != 0 {
		t.Fatalf("pending after retention = %d, want 0", got)
	}
	mustRecord(t, log, "a2", browsingPageInput("fresh.example", "/", ""), true)
	var f browsingStepsFile
	if err := store.ReadJSON(log.Path, &f); err != nil {
		t.Fatalf("read after prune: %v", err)
	}
	for _, agent := range f.Agents {
		if agent.AgentID == "a1" {
			t.Fatalf("expired agent survived prune in file: %+v", f.Agents)
		}
	}
}

// TestUserBrowsingReviewedForgetClear covers the consumption-side
// operations: reviewed watermark, forgetAgent, and the
// preference-off clear (file deletion).
func TestUserBrowsingReviewedForgetClear(t *testing.T) {
	var now int64 = 100
	log := newBrowsingLogForTest(t, &now)
	for _, at := range []int64{100, 200, 300} {
		now = at
		mustRecord(t, log, "a1", browsingClickInput("example.com", fmt.Sprintf("/at%d", at), "link", ""), true)
	}
	mustRecord(t, log, "a2", browsingClickInput("example.com", "/keep", "link", ""), true)

	if err := log.Reviewed("a1", 200); err != nil {
		t.Fatalf("Reviewed err = %v, want nil", err)
	}
	steps := log.Pending("a1")
	if len(steps) != 1 || steps[0].Path != "/at300" {
		t.Fatalf("after reviewed(200) pending = %+v, want only /at300", steps)
	}
	// Idempotent: same watermark again is a no-op success.
	if err := log.Reviewed("a1", 200); err != nil {
		t.Fatalf("Reviewed again err = %v, want nil", err)
	}
	if err := log.Reviewed("nobody", 9999); err != nil {
		t.Fatalf("Reviewed unknown err = %v, want nil", err)
	}

	if err := log.ForgetAgent("a2"); err != nil {
		t.Fatalf("ForgetAgent err = %v, want nil", err)
	}
	if got := len(log.Pending("a2")); got != 0 {
		t.Fatalf("pending a2 after forget = %d, want 0", got)
	}

	if err := log.Clear(); err != nil {
		t.Fatalf("Clear err = %v, want nil", err)
	}
	if got := len(log.Pending("a1")); got != 0 {
		t.Fatalf("pending a1 after clear = %d, want 0", got)
	}
	if _, err := os.Stat(log.Path); !os.IsNotExist(err) {
		t.Fatalf("steps file after clear: stat err = %v, want not-exist", err)
	}
	// The log stays usable after a clear (same loaded instance).
	mustRecord(t, log, "a1", browsingPageInput("example.com", "/back", ""), true)
}

// TestUserBrowsingCorruptAndSchemaCap pins the damaged-file
// behavior (empty log, next write replaces it) and the 120-unit
// schema cap the store enforces on every text field.
func TestUserBrowsingCorruptAndSchemaCap(t *testing.T) {
	var now int64 = 5000
	dir := t.TempDir()
	path := filepath.Join(dir, BrowsingStepsFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := &UserBrowsingLogStore{Path: path, Now: func() int64 { return now }}
	if got := len(log.Pending("a1")); got != 0 {
		t.Fatalf("pending over corrupt file = %d, want 0 (damaged starts empty)", got)
	}
	longTitle := strings.Repeat("t", 200)
	mustRecord(t, log, "a1", browsingPageInput(strings.Repeat("h", 200), "/x", longTitle), true)
	steps := log.Pending("a1")
	if utf16Len(steps[0].Host) != 120 {
		t.Fatalf("host units = %d, want schema cap 120", utf16Len(steps[0].Host))
	}
	if steps[0].Title == nil || utf16Len(*steps[0].Title) != 120 {
		t.Fatalf("title units = %d, want schema cap 120", utf16Len(*steps[0].Title))
	}

	// A non-v1 file reads as empty too (documented deviation: Bun
	// keeps a newer version's file untouched; this host has no
	// newer writer yet).
	future := filepath.Join(dir, "future.json")
	if err := os.WriteFile(future, []byte(`{"version":2,"agents":[{"agentId":"a1","steps":[{"at":1,"kind":"page","host":"h","path":"/"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	futureLog := &UserBrowsingLogStore{Path: future, Now: func() int64 { return now }}
	if got := len(futureLog.Pending("a1")); got != 0 {
		t.Fatalf("pending over v2 file = %d, want 0", got)
	}
}
