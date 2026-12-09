package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// --- host-signal-home-v1 ----------------------------------------------------

func signalHomeStrPtr(s string) *string { return &s }

func signalHomeIntPtr(n int) *int { return &n }

// fakeSignalHomeProducer mimics the Bun HostSignalHomeService
// semantics the wire contract pins: set validates the choice
// against the listed homes (unknown -> ErrHostSignalHomeUnknown),
// stores the preference and returns the fresh snapshot.
type fakeSignalHomeProducer struct {
	preferred *string
	current   *string
	homes     []HostSignalHome

	snapshotErr error
	setErr      error
	sets        []*string
}

func (f *fakeSignalHomeProducer) snapshot() HostSignalHomeSettings {
	return HostSignalHomeSettings{
		Preferred: f.preferred,
		Current:   f.current,
		Homes:     f.homes,
	}
}

func (f *fakeSignalHomeProducer) SignalHomeSnapshot(_ context.Context) (HostSignalHomeSettings, error) {
	if f.snapshotErr != nil {
		return HostSignalHomeSettings{}, f.snapshotErr
	}
	return f.snapshot(), nil
}

func (f *fakeSignalHomeProducer) SetHostSignalHome(_ context.Context, home *string) (HostSignalHomeSettings, error) {
	var recorded *string
	if home != nil {
		value := *home
		recorded = &value
	}
	f.sets = append(f.sets, recorded)
	if f.setErr != nil {
		return HostSignalHomeSettings{}, f.setErr
	}
	if home != nil {
		listed := false
		for _, entry := range f.homes {
			if entry.ID == *home {
				listed = true
				break
			}
		}
		if !listed {
			return HostSignalHomeSettings{}, ErrHostSignalHomeUnknown
		}
	}
	f.preferred = recorded
	return f.snapshot(), nil
}

// Read-only / write-only views of the same fake, to pin the
// announce policy (both seams required).
type fakeSignalHomeReader struct{ producer *fakeSignalHomeProducer }

func (r fakeSignalHomeReader) SignalHomeSnapshot(ctx context.Context) (HostSignalHomeSettings, error) {
	return r.producer.SignalHomeSnapshot(ctx)
}

type fakeSignalHomeSetter struct{ producer *fakeSignalHomeProducer }

func (s fakeSignalHomeSetter) SetHostSignalHome(ctx context.Context, home *string) (HostSignalHomeSettings, error) {
	return s.producer.SetHostSignalHome(ctx, home)
}

type signalHomeWireEntry struct {
	ID        string `json:"id"`
	LatencyMs *int   `json:"latencyMs"`
}

type signalHomeWireSettings struct {
	Preferred *string               `json:"preferred"`
	Current   *string               `json:"current"`
	Homes     []signalHomeWireEntry `json:"homes"`
}

func signalHomeFixture(t *testing.T, deps HostSignalHomeDeps) (*Router, []string) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	announced := router.WithHostSignalHome(deps)
	return router, announced
}

func signalHomeFullProducer() *fakeSignalHomeProducer {
	return &fakeSignalHomeProducer{
		current: signalHomeStrPtr("home-2"),
		homes: []HostSignalHome{
			{ID: "home-1", LatencyMs: signalHomeIntPtr(12)},
			{ID: "home-2"},
		},
	}
}

func readSignalHome(t *testing.T, router *Router) signalHomeWireSettings {
	t.Helper()
	res := dispatchJSON(t, router, "POST", HostSignalHomeSettingsRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("signal-home read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[signalHomeWireSettings](t, res)
}

func signalHomeErrorParts(t *testing.T, res Result) (code, message string) {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body shape = %T, want map (%v)", res.Body, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error object shape = %T, want map (%v)", body["error"], body)
	}
	code, _ = errObj["code"].(string)
	message, _ = errObj["message"].(string)
	return code, message
}

func TestHostSignalHomeReadAndUpdateRoundTrip(t *testing.T) {
	producer := signalHomeFullProducer()
	router, announced := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})
	if len(announced) != 1 || announced[0] != HostSignalHomeCapability {
		t.Fatalf("full producer announced = %v, want [%s]", announced, HostSignalHomeCapability)
	}
	if !hostCapabilityAnnounced(router, HostSignalHomeCapability) {
		t.Fatal("host-signal-home-v1 not in Capabilities() after full wiring")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithHostSignalHome: %v", err)
	}

	got := readSignalHome(t, router)
	if got.Preferred != nil {
		t.Fatalf("initial preferred = %q, want null", *got.Preferred)
	}
	if got.Current == nil || *got.Current != "home-2" {
		t.Fatalf("current = %v, want home-2", got.Current)
	}
	if len(got.Homes) != 2 || got.Homes[0].ID != "home-1" || got.Homes[0].LatencyMs == nil || *got.Homes[0].LatencyMs != 12 {
		t.Fatalf("homes[0] = %+v, want {home-1 12}", got.Homes[0])
	}
	if got.Homes[1].ID != "home-2" || got.Homes[1].LatencyMs != nil {
		t.Fatalf("homes[1] = %+v, want {home-2 null}", got.Homes[1])
	}

	res := dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":"home-1"}`)
	if res.Status != 200 {
		t.Fatalf("update home-1 status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[signalHomeWireSettings](t, res); got.Preferred == nil || *got.Preferred != "home-1" {
		t.Fatalf("update preferred = %v, want home-1", got.Preferred)
	}
	if got := readSignalHome(t, router); got.Preferred == nil || *got.Preferred != "home-1" {
		t.Fatalf("preferred after update = %v, want home-1", got.Preferred)
	}

	// Null clears the choice (automatic).
	res = dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":null}`)
	if res.Status != 200 {
		t.Fatalf("update null status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[signalHomeWireSettings](t, res); got.Preferred != nil {
		t.Fatalf("cleared preferred = %q, want null", *got.Preferred)
	}

	if len(producer.sets) != 2 || producer.sets[0] == nil || *producer.sets[0] != "home-1" || producer.sets[1] != nil {
		t.Fatalf("setter calls = %v, want [home-1, nil]", producer.sets)
	}
}

func TestHostSignalHomeUnknownAndMalformed(t *testing.T) {
	producer := signalHomeFullProducer()
	router, _ := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})

	// Well-formed but not listed: the setter's sentinel answers
	// the one Bun unknown text.
	res := dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":"home-9"}`)
	if res.Status != 400 {
		t.Fatalf("unknown home status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if _, message := signalHomeErrorParts(t, res); !strings.Contains(message, "not available") {
		t.Fatalf("unknown home message = %q, want the Bun unknown text", message)
	}
	callsAfterUnknown := len(producer.sets)

	// Malformed choices never reach the setter.
	bodies := []string{
		`{}`,
		`{"home":""}`,
		`{"home":"Home_1"}`,
		`{"home":"home_1"}`,
		`{"home":"home.1"}`,
		`{"home":"` + strings.Repeat("a", 33) + `"}`,
		`{"home":7}`,
		`{"home":true}`,
		`{"home":["home-1"]}`,
		`{"home":"home-1","extra":1}`,
		`[]`,
		`"home-1"`,
		``,
	}
	for _, body := range bodies {
		res := dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, body)
		if res.Status != 400 {
			t.Errorf("update %q status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
	if len(producer.sets) != callsAfterUnknown {
		t.Fatalf("setter calls after malformed bodies = %d, want %d (unchanged)", len(producer.sets), callsAfterUnknown)
	}

	// Settings reads take an empty body only.
	for _, body := range []string{`{"home":"home-1"}`, `[]`} {
		res := dispatchJSON(t, router, "POST", HostSignalHomeSettingsRoute, body)
		if res.Status != 400 {
			t.Errorf("settings %q status = %d, want 400", body, res.Status)
		}
	}
}

func TestHostSignalHomeNoProducerHonestUnsupported(t *testing.T) {
	router, announced := signalHomeFixture(t, HostSignalHomeDeps{})
	if len(announced) != 0 {
		t.Fatalf("empty deps announced = %v, want none", announced)
	}
	if hostCapabilityAnnounced(router, HostSignalHomeCapability) {
		t.Fatal("host-signal-home-v1 announced without a producer")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with unannounced signal-home routes: %v", err)
	}

	res := dispatchJSON(t, router, "POST", HostSignalHomeSettingsRoute, `{}`)
	if res.Status != 400 {
		t.Fatalf("read without producer status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if code, _ := signalHomeErrorParts(t, res); code != "unsupported" {
		t.Fatalf("read without producer code = %q, want unsupported", code)
	}
	res = dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":null}`)
	if res.Status != 400 {
		t.Fatalf("update without producer status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if code, _ := signalHomeErrorParts(t, res); code != "unsupported" {
		t.Fatalf("update without producer code = %q, want unsupported", code)
	}
}

func TestHostSignalHomeReadOnlyAndSetterOnlyDoNotAnnounce(t *testing.T) {
	producer := signalHomeFullProducer()

	// Reader only: read serves (the deferred-update surface),
	// update is honest 400, capability stays off.
	router, announced := signalHomeFixture(t, HostSignalHomeDeps{Reader: fakeSignalHomeReader{producer}})
	if len(announced) != 0 || hostCapabilityAnnounced(router, HostSignalHomeCapability) {
		t.Fatalf("reader-only announced = %v, want none", announced)
	}
	if got := readSignalHome(t, router); got.Current == nil || *got.Current != "home-2" {
		t.Fatalf("reader-only read current = %v, want home-2", got.Current)
	}
	res := dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":"home-1"}`)
	if res.Status != 400 {
		t.Fatalf("reader-only update status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if code, _ := signalHomeErrorParts(t, res); code != "unsupported" {
		t.Fatalf("reader-only update code = %q, want unsupported", code)
	}
	if len(producer.sets) != 0 {
		t.Fatalf("reader-only setter calls = %d, want 0", len(producer.sets))
	}

	// Setter only: update serves, read is honest 400, still off.
	router2, announced2 := signalHomeFixture(t, HostSignalHomeDeps{Setter: fakeSignalHomeSetter{producer}})
	if len(announced2) != 0 || hostCapabilityAnnounced(router2, HostSignalHomeCapability) {
		t.Fatalf("setter-only announced = %v, want none", announced2)
	}
	res = dispatchJSON(t, router2, "POST", HostSignalHomeSettingsRoute, `{}`)
	if res.Status != 400 {
		t.Fatalf("setter-only read status = %d, want 400 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router2, "POST", HostSignalHomeUpdateRoute, `{"home":"home-1"}`)
	if res.Status != 200 {
		t.Fatalf("setter-only update status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestHostSignalHomeAdminGate(t *testing.T) {
	producer := signalHomeFullProducer()
	router, _ := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})
	ctx := context.Background()
	member := memberPeer("member")
	admin := memberPeer("admin")

	// Settings: any member may read (Bun never calls requireAdmin there).
	res := router.DispatchPeer(ctx, "POST", HostSignalHomeSettingsRoute, member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("member settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	// Update: remote non-admin is 403 and stores nothing.
	res = router.DispatchPeer(ctx, "POST", HostSignalHomeUpdateRoute, member, json.RawMessage(`{"home":"home-1"}`))
	if res.Status != 403 {
		t.Fatalf("member update status = %d, want 403", res.Status)
	}
	if got := readSignalHome(t, router); got.Preferred != nil {
		t.Fatalf("preferred after member update attempt = %q, want null", *got.Preferred)
	}
	// Admin peer and the local socket pass the gate.
	res = router.DispatchPeer(ctx, "POST", HostSignalHomeUpdateRoute, admin, json.RawMessage(`{"home":"home-1"}`))
	if res.Status != 200 {
		t.Fatalf("admin update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":null}`)
	if res.Status != 200 {
		t.Fatalf("local update status = %d, want 200", res.Status)
	}
}

func TestHostSignalHomeSnapshotSanitized(t *testing.T) {
	homes := []HostSignalHome{
		{ID: "BAD_ID", LatencyMs: signalHomeIntPtr(1)},
		{ID: "home-1", LatencyMs: signalHomeIntPtr(-5)},
		{ID: "home-1", LatencyMs: signalHomeIntPtr(9)}, // duplicate drops
	}
	for i := 2; i <= 40; i++ {
		homes = append(homes, HostSignalHome{ID: fmt.Sprintf("home-%02d", i), LatencyMs: signalHomeIntPtr(i)})
	}
	producer := &fakeSignalHomeProducer{
		preferred: signalHomeStrPtr("Nope!"),
		current:   signalHomeStrPtr("home-2"),
		homes:     homes,
	}
	router, _ := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})

	got := readSignalHome(t, router)
	if got.Preferred != nil {
		t.Fatalf("invalid preferred served as %q, want null", *got.Preferred)
	}
	if got.Current == nil || *got.Current != "home-2" {
		t.Fatalf("current = %v, want home-2", got.Current)
	}
	if len(got.Homes) != HostSignalHomeListLimit {
		t.Fatalf("served homes = %d, want cap %d", len(got.Homes), HostSignalHomeListLimit)
	}
	if got.Homes[0].ID != "home-1" || got.Homes[0].LatencyMs != nil {
		t.Fatalf("homes[0] = %+v, want {home-1 null} (negative latency floored)", got.Homes[0])
	}
	if got.Homes[1].ID != "home-02" || got.Homes[1].LatencyMs == nil || *got.Homes[1].LatencyMs != 2 {
		t.Fatalf("homes[1] = %+v, want {home-02 2}", got.Homes[1])
	}
}

func TestHostSignalHomeEmptyHomesRenderAsList(t *testing.T) {
	producer := &fakeSignalHomeProducer{}
	router, _ := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})

	res := dispatchJSON(t, router, "POST", HostSignalHomeSettingsRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("empty snapshot status = %d, want 200 (%v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if !strings.Contains(string(raw), `"homes":[]`) {
		t.Fatalf("empty homes rendered = %s, want \"homes\":[] (not null)", raw)
	}
}

func TestHostSignalHomeProducerErrorsDoNotLeak(t *testing.T) {
	producer := signalHomeFullProducer()
	producer.snapshotErr = errors.New("ticket-secret-xyz rejected")
	router, _ := signalHomeFixture(t, HostSignalHomeDeps{Reader: producer, Setter: producer})

	res := dispatchJSON(t, router, "POST", HostSignalHomeSettingsRoute, `{}`)
	if res.Status != 500 {
		t.Fatalf("reader error status = %d, want 500 (%v)", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	if strings.Contains(string(raw), "ticket-secret") {
		t.Fatalf("reader error leaked producer detail: %s", raw)
	}

	// A teamapi *Error from the producer passes through.
	producer.snapshotErr = nil
	producer.setErr = &Error{Code: "conflict", Message: "busy", Status: 409}
	res = dispatchJSON(t, router, "POST", HostSignalHomeUpdateRoute, `{"home":"home-1"}`)
	if res.Status != 409 {
		t.Fatalf("setter *Error status = %d, want 409 (%v)", res.Status, res.Body)
	}
	if code, message := signalHomeErrorParts(t, res); code != "conflict" || message != "busy" {
		t.Fatalf("setter *Error = %q/%q, want conflict/busy", code, message)
	}
}

func TestIsValidHostSignalHomeID(t *testing.T) {
	valid := []string{"a", "0", "home-1", "a-b-c", strings.Repeat("a", 32)}
	for _, id := range valid {
		if !IsValidHostSignalHomeID(id) {
			t.Errorf("IsValidHostSignalHomeID(%q) = false, want true", id)
		}
	}
	invalid := []string{"", strings.Repeat("a", 33), "Home", "home_1", "home.1", "home 1", "homé", "-é"}
	for _, id := range invalid {
		if IsValidHostSignalHomeID(id) {
			t.Errorf("IsValidHostSignalHomeID(%q) = true, want false", id)
		}
	}
}
