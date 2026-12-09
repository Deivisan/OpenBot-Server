package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
)

// --- focus-use-v1 -----------------------------------------------------------

// focusUseTestPeer is an authenticated peer claiming focus-use-v1.
func focusUseTestPeer(sessionID string) PeerContext {
	return PeerContext{
		SessionID:    sessionID,
		MemberID:     "member-1",
		Protocol:     10,
		Capabilities: []string{FocusUseCapability},
	}
}

func dispatchFocusUse(router *Router, peer PeerContext, body string) Result {
	return router.DispatchPeer(context.Background(), "POST", FocusUseRoute, peer, json.RawMessage(body))
}

// TestFocusUseHeadlessParity is the Bun-headless state: no recorder
// wired, the capability unannounced, and every ping answering the
// fallthrough 404 routeNotFound (route-focus-use.ts "unmatched").
func TestFocusUseHeadlessParity(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	tracker, announced := router.WithFocusUse(FocusUseDeps{})
	if tracker != nil {
		t.Fatalf("tracker = %v, want nil in the headless-parity state", tracker)
	}
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none (Bun headless gates focus-use-v1 off)", announced)
	}
	if hostCapabilityAnnounced(router, FocusUseCapability) {
		t.Fatalf("%s announced headless", FocusUseCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := dispatchFocusUse(router, focusUseTestPeer("s1"), `{}`)
	if res.Status != 404 {
		t.Fatalf("ping status = %d, want 404 (%v)", res.Status, res.Body)
	}
	if code, message := clientUseWireError(t, res); code != "not_found" || message != "Route not found." {
		t.Fatalf("ping error = %q %q, want not_found Route not found.", code, message)
	}
	// The local frame answers the same fallthrough: the recorder
	// gate precedes any peer requirement in Bun's route.
	res = dispatchFocusUse(router, PeerContext{}, `{}`)
	if res.Status != 404 {
		t.Fatalf("peerless ping status = %d, want 404", res.Status)
	}
}

// A wired tracker serves the hosted-mode handler but the capability
// is STILL never announced in this host.
func TestFocusUseNeverAnnounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	tracker := NewFocusUseTracker(nil, nil)
	got, announced := router.WithFocusUse(FocusUseDeps{Tracker: tracker})
	if got != tracker {
		t.Fatalf("returned tracker = %v, want the wired one", got)
	}
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none even with a tracker", announced)
	}
	if hostCapabilityAnnounced(router, FocusUseCapability) {
		t.Fatalf("%s announced with a tracker (hosted mode does not exist here)", FocusUseCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestFocusUsePingRecords(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1_000_000)
	tracker := NewFocusUseTracker(func() int64 { return nowMs.Load() }, nil)
	router := NewRouter(newFakeStore(), "test")
	router.WithFocusUse(FocusUseDeps{Tracker: tracker})

	res := dispatchFocusUse(router, focusUseTestPeer("s1"), `{}`)
	if res.Status != 200 {
		t.Fatalf("ping status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if string(res.Body.(json.RawMessage)) != "{}" {
		t.Fatalf("ping body = %v, want {}", res.Body)
	}
	at, ok := tracker.LastClientUseAt()
	if !ok || at != 1_000_000 {
		t.Fatalf("LastClientUseAt = %d,%v, want 1000000,true", at, ok)
	}
}

func TestFocusUseGatesWithTracker(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1_000_000)
	tracker := NewFocusUseTracker(func() int64 { return nowMs.Load() }, nil)
	router := NewRouter(newFakeStore(), "test")
	router.WithFocusUse(FocusUseDeps{Tracker: tracker})

	// Claimed list without focus-use-v1: Bun's "unmatched" 404, and
	// nothing is recorded.
	unclaimed := focusUseTestPeer("s1")
	unclaimed.Capabilities = []string{"some-other-v1"}
	res := dispatchFocusUse(router, unclaimed, `{}`)
	if res.Status != 404 {
		t.Fatalf("unclaimed status = %d, want 404 (%v)", res.Status, res.Body)
	}
	if _, ok := tracker.LastClientUseAt(); ok {
		t.Fatalf("unclaimed ping recorded client use")
	}

	// Nil claimed list (local frame) passes the gate.
	noList := focusUseTestPeer("s1")
	noList.Capabilities = nil
	res = dispatchFocusUse(router, noList, `{}`)
	if res.Status != 200 {
		t.Fatalf("nil-list status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// The empty contract body is exact.
	for _, body := range []string{`{"x":1}`, `not json`} {
		res = dispatchFocusUse(router, focusUseTestPeer("s1"), body)
		if res.Status != 400 {
			t.Fatalf("body %s: status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
}

// TestFocusUsePeriodLimit mirrors #recordFocusUse: continuous
// 4-minute pings move lastClientUseAt for 30 minutes from the period
// start, then stop; a gap over 8 minutes starts a new period (which
// moves it again at its first ping).
func TestFocusUsePeriodLimit(t *testing.T) {
	const t0 = int64(10_000_000)
	var nowMs atomic.Int64
	nowMs.Store(t0)
	tracker := NewFocusUseTracker(func() int64 { return nowMs.Load() }, nil)

	for i := int64(0); i <= 7; i++ {
		nowMs.Store(t0 + i*FocusUseIntervalMs)
		tracker.Record("s1")
		at, ok := tracker.LastClientUseAt()
		if !ok || at != t0+i*FocusUseIntervalMs {
			t.Fatalf("ping %d: LastClientUseAt = %d,%v, want %d,true", i, at, ok, t0+i*FocusUseIntervalMs)
		}
	}
	// 32 minutes from the period start: within the gap (period
	// continues) but past the 30-minute limit — no move.
	nowMs.Store(t0 + 8*FocusUseIntervalMs)
	tracker.Record("s1")
	at, ok := tracker.LastClientUseAt()
	if !ok || at != t0+7*FocusUseIntervalMs {
		t.Fatalf("ping past limit: LastClientUseAt = %d,%v, want %d,true", at, ok, t0+7*FocusUseIntervalMs)
	}
	// A gap over 2 intervals starts a new period; its first ping
	// moves the time again.
	nowMs.Store(t0 + 8*FocusUseIntervalMs + 2*FocusUseIntervalMs + 1)
	tracker.Record("s1")
	at, ok = tracker.LastClientUseAt()
	if want := t0 + 10*FocusUseIntervalMs + 1; !ok || at != want {
		t.Fatalf("ping after gap: LastClientUseAt = %d,%v, want %d,true", at, ok, want)
	}
	// The zero value is a usable tracker on the real clock.
	var zero FocusUseTracker
	zero.Record("s1")
	if _, ok := zero.LastClientUseAt(); !ok {
		t.Fatalf("zero-value tracker recorded nothing")
	}
}

// TestFocusUseSessionUseExtendsPeriod: the period start lifts to the
// session's last user action (#sessionUse) when that is later, so
// the 30-minute limit runs from the action, not the first ping.
func TestFocusUseSessionUseExtendsPeriod(t *testing.T) {
	const t0 = int64(10_000_000)
	var nowMs atomic.Int64
	nowMs.Store(t0)
	used := map[string]int64{}
	tracker := NewFocusUseTracker(func() int64 { return nowMs.Load() }, func(sessionID string) (int64, bool) {
		v, ok := used[sessionID]
		return v, ok
	})

	record := func(step int64) {
		t.Helper()
		nowMs.Store(t0 + step*FocusUseIntervalMs)
		tracker.Record("s1")
	}
	// Continuous pings with no user action: period starts at t0.
	for i := int64(0); i <= 5; i++ {
		record(i)
	}
	// The user acts on this session at t0+20min; from the next ping
	// the period start is that action.
	used["s1"] = t0 + 5*FocusUseIntervalMs
	record(6) // t0+24min: since lifts to t0+20min, still moves.
	at, ok := tracker.LastClientUseAt()
	if want := t0 + 6*FocusUseIntervalMs; !ok || at != want {
		t.Fatalf("ping 6: LastClientUseAt = %d,%v, want %d,true", at, ok, want)
	}
	// Pings keep moving until 30 minutes past the ACTION (t0+50min):
	// step 12 is t0+48min (28 past the action, moves); step 13 is
	// t0+52min (32 past — without the lift the cutoff was t0+32min).
	for i := int64(7); i <= 12; i++ {
		record(i)
	}
	at, ok = tracker.LastClientUseAt()
	if want := t0 + 12*FocusUseIntervalMs; !ok || at != want {
		t.Fatalf("ping 12: LastClientUseAt = %d,%v, want %d,true", at, ok, want)
	}
	record(13)
	at, ok = tracker.LastClientUseAt()
	if want := t0 + 12*FocusUseIntervalMs; !ok || at != want {
		t.Fatalf("ping 13: LastClientUseAt = %d,%v, want %d,true (limit runs from the action)", at, ok, want)
	}
}

func TestFocusUseTrackerPruneAndNil(t *testing.T) {
	const t0 = int64(10_000_000)
	var nowMs atomic.Int64
	nowMs.Store(t0)
	tracker := NewFocusUseTracker(func() int64 { return nowMs.Load() }, nil)
	for i := 0; i <= focusUseSessionLimit; i++ {
		tracker.Record(fmt.Sprintf("s%d", i))
	}
	if len(tracker.focus) != focusUseSessionLimit+1 {
		t.Fatalf("tracked sessions = %d, want %d", len(tracker.focus), focusUseSessionLimit+1)
	}
	// Over the limit, sessions idle past the max age are pruned.
	nowMs.Store(t0 + focusUseSessionMaxAgeMs + 1)
	tracker.Record("fresh")
	if len(tracker.focus) != 1 {
		t.Fatalf("tracked sessions = %d, want 1 (stale pruned)", len(tracker.focus))
	}
	// Nil tracker: safe no-op.
	var nilTracker *FocusUseTracker
	nilTracker.Record("s1")
	if _, ok := nilTracker.LastClientUseAt(); ok {
		t.Fatalf("nil tracker reported client use")
	}
}
