package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// --- computer-activity-v1 ---------------------------------------------------

// computerActivityTestPeer is an authenticated desktop peer claiming
// computer-activity-v1.
func computerActivityTestPeer(sessionID, memberID string) PeerContext {
	return PeerContext{
		SessionID:    sessionID,
		MemberID:     memberID,
		Protocol:     10,
		Capabilities: []string{ComputerActivityCapability},
	}
}

// clientUseWireError extracts the {code, message} of an error Result.
func clientUseWireError(t *testing.T, res Result) (string, string) {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body = %T %v, want error object", res.Body, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body = %v, want {error:{...}}", body)
	}
	code, _ := errObj["code"].(string)
	message, _ := errObj["message"].(string)
	return code, message
}

type wireComputerActivity struct {
	Phones bool `json:"phones"`
}

func dispatchComputerActivity(t *testing.T, router *Router, peer PeerContext, body string) Result {
	t.Helper()
	return router.DispatchPeer(context.Background(), "POST", ComputerActivityRoute, peer, json.RawMessage(body))
}

func TestComputerActivityReportAndPhones(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1_000_000)
	tracker := NewComputerActivityTracker(0, func() int64 { return nowMs.Load() })
	router := NewRouter(newFakeStore(), "test")
	_, announced := router.WithComputerActivity(ComputerActivityDeps{
		Tracker: tracker,
		Phones:  func(memberID string) bool { return memberID == "member-1" },
	})
	if len(announced) != 1 || announced[0] != ComputerActivityCapability {
		t.Fatalf("announced = %v, want [%s]", announced, ComputerActivityCapability)
	}
	if !hostCapabilityAnnounced(router, ComputerActivityCapability) {
		t.Fatalf("%s not in Capabilities() after wiring", ComputerActivityCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	peer := computerActivityTestPeer("desktop-1", "member-1")
	res := dispatchComputerActivity(t, router, peer, `{"idleSeconds":0}`)
	if res.Status != 200 {
		t.Fatalf("report status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireComputerActivity](t, res); !got.Phones {
		t.Fatalf("phones = false, want true (member-1 has a phone)")
	}
	// The input time was ingested under the desktop session.
	at, ok := tracker.LastUseElsewhere("member-1", "phone-1")
	if !ok || at != 1_000_000 {
		t.Fatalf("LastUseElsewhere = %d,%v, want 1000000,true", at, ok)
	}

	// A member without a phone gets phones:false and still records.
	other := computerActivityTestPeer("desktop-2", "member-2")
	res = dispatchComputerActivity(t, router, other, `{"idleSeconds":5}`)
	if res.Status != 200 {
		t.Fatalf("report(member-2) status = %d, want 200", res.Status)
	}
	if got := decodeMemoryBody[wireComputerActivity](t, res); got.Phones {
		t.Fatalf("phones = true for member-2, want false")
	}
	at, ok = tracker.LastUseElsewhere("member-2", "phone-9")
	if !ok || at != 1_000_000-5_000 {
		t.Fatalf("LastUseElsewhere(member-2) = %d,%v, want 995000,true", at, ok)
	}
}

func TestComputerActivityAnnounceOnlyWithPhones(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	tracker, announced := router.WithComputerActivity(ComputerActivityDeps{})
	if tracker == nil {
		t.Fatalf("tracker = nil, want the built tracker")
	}
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without Phones", announced)
	}
	if hostCapabilityAnnounced(router, ComputerActivityCapability) {
		t.Fatalf("%s announced without a Phones producer", ComputerActivityCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Declared-unserved mapping: honest 400, nothing recorded.
	res := dispatchComputerActivity(t, router, computerActivityTestPeer("d1", "m1"), `{"idleSeconds":0}`)
	if res.Status != 400 {
		t.Fatalf("status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if _, ok := tracker.LastUseElsewhere("m1", "other"); ok {
		t.Fatalf("input recorded without a Phones producer")
	}
}

func TestComputerActivityGates(t *testing.T) {
	phones := func(string) bool { return true }
	router := NewRouter(newFakeStore(), "test")
	router.WithComputerActivity(ComputerActivityDeps{Phones: phones})

	// Unauthenticated peer: 401 (the push-registration precedent).
	res := router.DispatchPeer(context.Background(), "POST", ComputerActivityRoute,
		PeerContext{}, json.RawMessage(`{"idleSeconds":0}`))
	if res.Status != 401 {
		t.Fatalf("unauthenticated status = %d, want 401 (%v)", res.Status, res.Body)
	}
	if code, _ := clientUseWireError(t, res); code != "unauthenticated" {
		t.Fatalf("unauthenticated code = %q, want unauthenticated", code)
	}

	// Claimed list without the capability: Bun's "unmatched" 404.
	unclaimed := computerActivityTestPeer("d1", "m1")
	unclaimed.Capabilities = []string{"some-other-v1"}
	res = dispatchComputerActivity(t, router, unclaimed, `{"idleSeconds":0}`)
	if res.Status != 404 {
		t.Fatalf("unclaimed status = %d, want 404 (%v)", res.Status, res.Body)
	}
	if code, message := clientUseWireError(t, res); code != "not_found" || message != "Route not found." {
		t.Fatalf("unclaimed error = %q %q, want not_found Route not found.", code, message)
	}

	// Nil claimed list (local socket frame): passes the gate.
	noList := computerActivityTestPeer("d1", "m1")
	noList.Capabilities = nil
	res = dispatchComputerActivity(t, router, noList, `{"idleSeconds":0}`)
	if res.Status != 200 {
		t.Fatalf("nil-list status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestComputerActivityDecode(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithComputerActivity(ComputerActivityDeps{Phones: func(string) bool { return true }})
	peer := computerActivityTestPeer("d1", "m1")

	invalid := []string{
		`{}`,
		`{"idleSeconds":-1}`,
		`{"idleSeconds":1.5}`,
		`{"idleSeconds":"0"}`,
		`{"idleSeconds":null}`,
		`{"idleSeconds":true}`,
		`{"idleSeconds":9007199254740992}`,
		`{"idleSeconds":0,"extra":1}`,
		`[]`,
		`not json`,
	}
	for _, body := range invalid {
		res := dispatchComputerActivity(t, router, peer, body)
		if res.Status != 400 {
			t.Fatalf("body %s: status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
	for _, body := range []string{`{"idleSeconds":0}`, `{"idleSeconds":3600}`, `{"idleSeconds":1e3}`} {
		res := dispatchComputerActivity(t, router, peer, body)
		if res.Status != 200 {
			t.Fatalf("body %s: status = %d, want 200 (%v)", body, res.Status, res.Body)
		}
	}
	// The count decoder's own text rides the value failures.
	res := dispatchComputerActivity(t, router, peer, `{"idleSeconds":-1}`)
	if _, message := clientUseWireError(t, res); message != "Invalid admin count." {
		t.Fatalf("message = %q, want Invalid admin count.", message)
	}
}

func TestComputerActivityTrackerRetention(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1_000_000)
	// Away window 2s (the e2e shape): kept = max(2000, 600000).
	tracker := NewComputerActivityTracker(2_000, func() int64 { return nowMs.Load() })

	tracker.Record("s1", "m1", 0)
	nowMs.Store(1_599_999)
	tracker.Record("s2", "m1", 0)
	// s1 is 599999ms old: still inside the kept window.
	at, ok := tracker.LastUseElsewhere("m1", "s2")
	if !ok || at != 1_000_000 {
		t.Fatalf("LastUseElsewhere(m1,s2) = %d,%v, want 1000000,true", at, ok)
	}
	at, ok = tracker.LastUseElsewhere("m1", "s3")
	if !ok || at != 1_599_999 {
		t.Fatalf("LastUseElsewhere(m1,s3) = %d,%v, want 1599999,true", at, ok)
	}
	if _, ok := tracker.LastUseElsewhere("m2", "s2"); ok {
		t.Fatalf("member m2 saw m1 input")
	}

	nowMs.Store(1_600_000)
	tracker.Record("s3", "m1", 0)
	// The report pruned s1 (age == kept window).
	if len(tracker.input) != 2 {
		t.Fatalf("tracked sessions = %d, want 2 (s1 pruned)", len(tracker.input))
	}

	// An idle time at/past the kept window drops the session itself.
	tracker.Record("s2", "m1", 600)
	if len(tracker.input) != 1 {
		t.Fatalf("tracked sessions = %d, want 1 (s2 dropped at idle 600s)", len(tracker.input))
	}

	// Session end removes the entry (Bun remove()).
	tracker.Record("s9", "m1", 0)
	tracker.Remove("s9")
	if len(tracker.input) != 1 {
		t.Fatalf("tracked sessions = %d, want 1 (only s3) after Remove(s9)", len(tracker.input))
	}
	if _, ok := tracker.LastUseElsewhere("m1", "s3"); ok {
		t.Fatalf("s9 input survived Remove")
	}
	tracker.Remove("s3")
	if len(tracker.input) != 0 {
		t.Fatalf("tracked sessions = %d, want 0", len(tracker.input))
	}
	if _, ok := tracker.LastUseElsewhere("m1", "anyone"); ok {
		t.Fatalf("input remained after all removals")
	}
}

func TestComputerActivityTrackerZeroValueAndWindows(t *testing.T) {
	// Zero value: lazy init, real clock.
	var tracker ComputerActivityTracker
	tracker.Record("s1", "m1", 0)
	if _, ok := tracker.LastUseElsewhere("m1", "s2"); !ok {
		t.Fatalf("zero-value tracker recorded nothing")
	}
	// Away window above the longest choice widens retention.
	var nowMs atomic.Int64
	nowMs.Store(10_000_000)
	wide := NewComputerActivityTracker(900_000, func() int64 { return nowMs.Load() })
	wide.Record("s1", "m1", 700) // age 700000 < kept 900000
	if _, ok := wide.LastUseElsewhere("m1", "s2"); !ok {
		t.Fatalf("wide-window tracker dropped a 700s-old input")
	}
	// Nil tracker is a safe no-op sink.
	var nilTracker *ComputerActivityTracker
	nilTracker.Record("s1", "m1", 0)
	nilTracker.Remove("s1")
	if _, ok := nilTracker.LastUseElsewhere("m1", "s2"); ok {
		t.Fatalf("nil tracker reported input")
	}
}

// TestComputerActivitySuppressesPhonePush is the hermetic form of
// scripts/computer-activity-e2e.ts: with the tracker merged into the
// push service's LastUseElsewhere (the coordinator wiring), a fresh
// computer-input report keeps the member's phone quiet until the
// away window passes.
func TestComputerActivitySuppressesPhonePush(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1_000_000_000)
	nowFn := func() int64 { return nowMs.Load() }
	tracker := NewComputerActivityTracker(2_000, nowFn)

	store := push.NewFileStore(filepath.Join(t.TempDir(), push.PushFileName))
	if err := store.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	sender := &countingSender{}
	svc, err := push.New(push.Options{
		Store:            store,
		Send:             sender,
		HostID:           func() string { return "host-1" },
		Now:              nowFn,
		AwayAfterMs:      2_000,
		LastUseElsewhere: tracker.LastUseElsewhere,
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)

	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)
	phones := func(memberID string) bool {
		for _, reg := range store.List() {
			if reg.MemberID == memberID {
				return true
			}
		}
		return false
	}
	if _, announced := router.WithComputerActivity(ComputerActivityDeps{Tracker: tracker, Phones: phones}); len(announced) != 1 {
		t.Fatalf("announced = %v, want computer-activity-v1", announced)
	}

	phonePeer := PeerContext{
		SessionID:    "phone-1",
		MemberID:     "member-1",
		Protocol:     10,
		Capabilities: []string{PushCapabilityAndroid},
	}
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", phonePeer,
		androidRegistrationBodyAway(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, want 200 (%v)", res.Status, res.Body)
	}
	notice := push.Notice{AgentID: "agent-1", ThreadID: "thread-1", Kind: push.KindReply, Title: "Agent", Body: "Hello"}

	// No input reported: the phone gets the notice.
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.count(); got != 1 {
		t.Fatalf("sends before input = %d, want 1", got)
	}

	// Fresh computer input from the desktop session: phones:true,
	// and the phone stays quiet.
	res = dispatchComputerActivity(t, router, computerActivityTestPeer("desktop-1", "member-1"), `{"idleSeconds":0}`)
	if res.Status != 200 {
		t.Fatalf("activity status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireComputerActivity](t, res); !got.Phones {
		t.Fatalf("phones = false, want true")
	}
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.count(); got != 1 {
		t.Fatalf("sends during input = %d, want 1 (suppressed)", got)
	}

	// Past the away window the phone is reached again.
	nowMs.Add(2_001)
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.count(); got != 2 {
		t.Fatalf("sends after away window = %d, want 2", got)
	}
}
