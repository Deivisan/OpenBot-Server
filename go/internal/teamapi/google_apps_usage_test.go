package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type blockingGoogleAppsCredits struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
	paid    int
}

func (b *blockingGoogleAppsCredits) GoogleAppsPaidCredits(_ context.Context, _ string) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return b.paid, nil
}

type fakeGoogleAppsCredits struct {
	paid  int
	err   error
	calls int
	month string
}

func (f *fakeGoogleAppsCredits) GoogleAppsPaidCredits(_ context.Context, month string) (int, error) {
	f.calls++
	f.month = month
	return f.paid, f.err
}

func googleAppsSnapshot(t *testing.T, body any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGoogleAppsUsageSnapshot(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	router := NewRouter(newFakeStore(), "test")
	credits := &fakeGoogleAppsCredits{paid: 2}
	announced := router.WithGoogleAppsUsage(GoogleAppsUsageDeps{
		UserData: dir,
		Credits:  credits,
		Now:      func() time.Time { return fixed },
	})
	if len(announced) != 1 || announced[0] != GoogleAppsUsageCapability {
		t.Fatalf("announced = %v", announced)
	}
	res := dispatch(t, router, "POST", GoogleAppsUsageRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("usage status = %d (%v)", res.Status, res.Body)
	}
	snap := googleAppsSnapshot(t, res.Body)
	if snap["month"] != "2026-12" {
		t.Fatalf("month = %v", snap["month"])
	}
	wantReset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	if snap["resetsAt"] != float64(wantReset) {
		t.Fatalf("resetsAt = %v, want %d", snap["resetsAt"], wantReset)
	}
	if snap["freeCalls"] != float64(500) || snap["callsPerCredit"] != float64(50) {
		t.Fatalf("allowance constants = %v / %v", snap["freeCalls"], snap["callsPerCredit"])
	}
	if snap["paidCredits"] != float64(2) || snap["limitCredits"] != float64(500) || snap["stopped"] != nil {
		t.Fatalf("credits = %v limit = %v stopped = %v", snap["paidCredits"], snap["limitCredits"], snap["stopped"])
	}
	calls, _ := snap["calls"].(map[string]any)
	if calls["gmail"] != float64(0) || calls["calendar"] != float64(0) || calls["drive"] != float64(0) {
		t.Fatalf("calls = %v", calls)
	}
	if credits.calls != 1 || credits.month != "2026-12" {
		t.Fatalf("credits source calls = %d month = %q", credits.calls, credits.month)
	}
	// The paid value is persisted in the same file shape as the Bun host.
	raw, err := os.ReadFile(filepath.Join(dir, googleAppsPreferenceFile))
	if err != nil {
		t.Fatalf("preference file: %v", err)
	}
	var stored googleAppsState
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Version != 1 || stored.PaidCredits != 2 || stored.Month != "2026-12" {
		t.Fatalf("stored = %+v", stored)
	}
}

func TestGoogleAppsUsageClaimGate(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	router := NewRouter(newFakeStore(), "test")
	router.WithGoogleAppsUsage(GoogleAppsUsageDeps{UserData: dir, Now: func() time.Time { return fixed }})
	peer := PeerContext{MemberID: "m1", Role: RoleOwner, Capabilities: []string{"other-v1"}}
	res := router.DispatchPeer(context.Background(), "POST", GoogleAppsUsageRoute, peer, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("unclaimed capability = %d, want 400", res.Status)
	}
	peer.Capabilities = []string{GoogleAppsUsageCapability}
	res = router.DispatchPeer(context.Background(), "POST", GoogleAppsUsageRoute, peer, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("claimed capability = %d, want 200", res.Status)
	}
}

func TestGoogleAppsUsageNoLostLimitUpdate(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	router := NewRouter(newFakeStore(), "test")
	credits := &blockingGoogleAppsCredits{started: make(chan struct{}), release: make(chan struct{}), paid: 3}
	router.WithGoogleAppsUsage(GoogleAppsUsageDeps{
		UserData: dir,
		Credits:  credits,
		Now:      func() time.Time { return fixed },
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		res := dispatch(t, router, "POST", GoogleAppsUsageRoute, `{}`)
		if res.Status != 200 {
			t.Errorf("usage status = %d", res.Status)
		}
	}()
	<-credits.started
	if res := dispatch(t, router, "POST", GoogleAppsUsageLimitRoute, `{"limitCredits":42}`); res.Status != 200 {
		t.Fatalf("limit status = %d", res.Status)
	}
	close(credits.release)
	<-done
	res := dispatch(t, router, "POST", GoogleAppsUsageRoute, `{}`)
	snap := googleAppsSnapshot(t, res.Body)
	if snap["limitCredits"] != float64(42) {
		t.Fatalf("limitCredits = %v, want 42 (lost update)", snap["limitCredits"])
	}
	if snap["paidCredits"] != float64(3) {
		t.Fatalf("paidCredits = %v, want 3", snap["paidCredits"])
	}
}

func TestGoogleAppsUsageLimit(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	router := NewRouter(newFakeStore(), "test")
	router.WithGoogleAppsUsage(GoogleAppsUsageDeps{UserData: dir, Now: func() time.Time { return fixed }})

	for _, tt := range []struct {
		body string
		want any
	}{
		{`{"limitCredits":0}`, float64(0)},
		{`{"limitCredits":42}`, float64(42)},
		{`{"limitCredits":null}`, nil},
	} {
		res := dispatch(t, router, "POST", GoogleAppsUsageLimitRoute, tt.body)
		if res.Status != 200 {
			t.Fatalf("%s status = %d (%v)", tt.body, res.Status, res.Body)
		}
		if got := googleAppsSnapshot(t, res.Body)["limitCredits"]; got != tt.want {
			t.Fatalf("%s limitCredits = %v, want %v", tt.body, got, tt.want)
		}
	}
	for _, body := range []string{`{"limitCredits":-1}`, `{"limitCredits":100001}`, `{"limitCredits":"x"}`, `{}`} {
		res := dispatch(t, router, "POST", GoogleAppsUsageLimitRoute, body)
		if res.Status != 400 {
			t.Fatalf("%s status = %d, want 400", body, res.Status)
		}
	}
	// A restart over the same userData keeps the limit.
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithGoogleAppsUsage(GoogleAppsUsageDeps{UserData: dir, Now: func() time.Time { return fixed }})
	res := dispatch(t, router2, "POST", GoogleAppsUsageRoute, `{}`)
	if got := googleAppsSnapshot(t, res.Body)["limitCredits"]; got != nil {
		t.Fatalf("persisted limit = %v, want null", got)
	}
}

func TestGoogleAppsUsageMonthRoll(t *testing.T) {
	dir := t.TempDir()
	limit := 7
	stored := googleAppsState{
		Version: 1, Month: "2026-11",
		Calls:       googleAppsCalls{Gmail: 5, Calendar: 1, Drive: 2},
		PaidCredits: 3, LimitCredits: &limit,
	}
	raw, _ := json.Marshal(stored)
	if err := os.WriteFile(filepath.Join(dir, googleAppsPreferenceFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	router := NewRouter(newFakeStore(), "test")
	router.WithGoogleAppsUsage(GoogleAppsUsageDeps{
		UserData: dir,
		Credits:  &fakeGoogleAppsCredits{paid: 1},
		Now:      func() time.Time { return fixed },
	})
	res := dispatch(t, router, "POST", GoogleAppsUsageRoute, `{}`)
	snap := googleAppsSnapshot(t, res.Body)
	if snap["month"] != "2026-12" || snap["limitCredits"] != float64(7) || snap["paidCredits"] != float64(1) {
		t.Fatalf("rolled snapshot = %v", snap)
	}
	calls := snap["calls"].(map[string]any)
	if calls["gmail"] != float64(0) || calls["calendar"] != float64(0) || calls["drive"] != float64(0) {
		t.Fatalf("rolled calls = %v", calls)
	}
	// A failing credits read never fails the route and keeps the stored value.
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithGoogleAppsUsage(GoogleAppsUsageDeps{
		UserData: dir,
		Credits:  &fakeGoogleAppsCredits{err: errors.New("cloud down")},
		Now:      func() time.Time { return fixed },
	})
	res = dispatch(t, router2, "POST", GoogleAppsUsageRoute, `{}`)
	if res.Status != 200 || googleAppsSnapshot(t, res.Body)["paidCredits"] != float64(1) {
		t.Fatalf("credits failure = %d %v", res.Status, res.Body)
	}
}
