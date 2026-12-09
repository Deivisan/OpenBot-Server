package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// --- host-appearance-v1 (identity_writer lane) ---------------------------------

type fakeHostAppearanceUpdater struct {
	calls [][]byte // marshaled appearance per call (nil entry serialized as "null")
	err   error
}

func (f *fakeHostAppearanceUpdater) UpdateHostAppearance(_ context.Context, appearance *ServerAppearance) error {
	f.calls = append(f.calls, marshalHostAppearanceForTest(appearance))
	return f.err
}

func marshalHostAppearanceForTest(a *ServerAppearance) []byte {
	if a == nil {
		return []byte("null")
	}
	raw, err := json.Marshal(a)
	if err != nil {
		panic(err)
	}
	return raw
}

func hostAppearanceFixture(t *testing.T, deps HostAppearanceDeps) (*Router, []string) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	announced := router.WithHostAppearance(deps)
	return router, announced
}

func decodeHostAppearanceCall(t *testing.T, raw []byte) *ServerAppearance {
	t.Helper()
	if string(raw) == "null" {
		return nil
	}
	var appearance ServerAppearance
	if err := json.Unmarshal(raw, &appearance); err != nil {
		t.Fatalf("recorded appearance %s does not decode: %v", raw, err)
	}
	return &appearance
}

func TestHostAppearanceAnnouncePolicy(t *testing.T) {
	updater := &fakeHostAppearanceUpdater{}
	router, announced := hostAppearanceFixture(t, HostAppearanceDeps{Updater: updater})
	if len(announced) != 1 || announced[0] != HostAppearanceCapability {
		t.Fatalf("announced = %v, want [%s]", announced, HostAppearanceCapability)
	}
	if !hostCapabilityAnnounced(router, HostAppearanceCapability) {
		t.Fatal("host-appearance-v1 not in Capabilities() with an updater")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Without an updater: route attached (validates), capability off.
	router2, announced2 := hostAppearanceFixture(t, HostAppearanceDeps{})
	if len(announced2) != 0 || hostCapabilityAnnounced(router2, HostAppearanceCapability) {
		t.Fatalf("nil-updater announced = %v, want none", announced2)
	}
	res := dispatchJSON(t, router2, "POST", HostAppearanceRoute, `{"appearance":{"shape":"galet","color":null}}`)
	if res.Status != 400 {
		t.Fatalf("nil-updater update status = %d, want honest 400 (%v)", res.Status, res.Body)
	}
}

func TestHostAppearanceSetClearAndHook(t *testing.T) {
	updater := &fakeHostAppearanceUpdater{}
	var hookValues []*ServerAppearance
	router, _ := hostAppearanceFixture(t, HostAppearanceDeps{
		Updater: updater,
		OnHostAppearanceChanged: func(appearance *ServerAppearance) {
			hookValues = append(hookValues, appearance)
		},
	})

	// Set with color.
	res := dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":{"shape":"hexagone","color":"#12b886"}}`)
	if res.Status != 200 {
		t.Fatalf("set status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(res.Body.(map[string]any)) != 0 {
		t.Fatalf("set body = %v, want {} (Bun parity)", res.Body)
	}
	got := decodeHostAppearanceCall(t, updater.calls[0])
	if got.Shape != "hexagone" || got.Color == nil || *got.Color != "#12b886" {
		t.Fatalf("updater received %+v, want hexagone/#12b886", got)
	}
	if len(hookValues) != 1 || hookValues[0] == nil || hookValues[0].Shape != "hexagone" {
		t.Fatalf("hook values = %v, want one hexagone", hookValues)
	}

	// Set with null color.
	res = dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":{"shape":"squircle","color":null}}`)
	if res.Status != 200 {
		t.Fatalf("color-null set status = %d, want 200", res.Status)
	}
	got = decodeHostAppearanceCall(t, updater.calls[1])
	if got.Shape != "squircle" || got.Color != nil {
		t.Fatalf("updater received %+v, want squircle/nil color", got)
	}

	// Every contract shape is accepted.
	for _, shape := range ServerAppearanceShapes {
		body := `{"appearance":{"shape":"` + shape + `","color":null}}`
		if res := dispatchJSON(t, router, "POST", HostAppearanceRoute, body); res.Status != 200 {
			t.Errorf("shape %q status = %d, want 200", shape, res.Status)
		}
	}

	// Clear with null.
	callsBefore := len(updater.calls)
	res = dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":null}`)
	if res.Status != 200 {
		t.Fatalf("clear status = %d, want 200", res.Status)
	}
	if len(updater.calls) != callsBefore+1 || decodeHostAppearanceCall(t, updater.calls[callsBefore]) != nil {
		t.Fatal("clear did not reach the updater as nil")
	}
	last := hookValues[len(hookValues)-1]
	if last != nil {
		t.Fatalf("hook after clear = %+v, want nil", last)
	}
}

func TestHostAppearanceValidation(t *testing.T) {
	updater := &fakeHostAppearanceUpdater{}
	router, _ := hostAppearanceFixture(t, HostAppearanceDeps{Updater: updater})

	// Seed a known value; every rejection must leave it untouched.
	if res := dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":{"shape":"galet","color":"#abcdef"}}`); res.Status != 200 {
		t.Fatalf("seed status = %d, want 200", res.Status)
	}
	seeded := len(updater.calls)

	invalids := []string{
		`{}`,
		`{"appearance":{}}`,
		`{"appearance":{"shape":"galet"}}`, // missing color
		`{"appearance":{"color":null}}`,    // missing shape
		`{"appearance":{"shape":"planta","color":null}}`,    // unknown shape
		`{"appearance":{"shape":"Hexagone","color":null}}`,  // case-sensitive
		`{"appearance":{"shape":"hexagone ","color":null}}`, // trailing space
		`{"appearance":{"shape":null,"color":null}}`,
		`{"appearance":{"shape":42,"color":null}}`,
		`{"appearance":{"shape":"galet","color":"#ABCDEF"}}`,  // uppercase hex rejected
		`{"appearance":{"shape":"galet","color":"abcdef"}}`,   // missing '#'
		`{"appearance":{"shape":"galet","color":"#abcde"}}`,   // too short
		`{"appearance":{"shape":"galet","color":"#abcdef0"}}`, // too long
		`{"appearance":{"shape":"galet","color":"#abcdeg"}}`,  // non-hex
		`{"appearance":{"shape":"galet","color":123}}`,
		`{"appearance":{"shape":"galet","color":true}}`,
		`{"appearance":{"shape":"galet","color":null,"theme":"dark"}}`, // extra nested key
		`{"appearance":{"shape":"galet","color":null},"extra":1}`,      // extra top key
		`{"appearance":"galet"}`,
		`{"appearance":42}`,
		`{"appearance":[]}`,
		`{"appearance":true}`,
		`[]`,
		`"galet"`,
		``,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", HostAppearanceRoute, body); res.Status != 400 {
			t.Errorf("update %q status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
	if len(updater.calls) != seeded {
		t.Fatalf("updater calls after invalids = %d, want unchanged %d", len(updater.calls), seeded)
	}
}

func TestHostAppearanceUpdaterErrorIs409(t *testing.T) {
	updater := &fakeHostAppearanceUpdater{err: errors.New("The team server is not configured.")}
	router, _ := hostAppearanceFixture(t, HostAppearanceDeps{Updater: updater})

	res := dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":{"shape":"nuage","color":"#00ff9a"}}`)
	if res.Status != 409 {
		t.Fatalf("updater-error status = %d, want 409 (%v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	// The 409 body carries the updater message and nothing else:
	// no appearance echo, no color, no internal detail.
	if strings.Contains(string(raw), "nuage") || strings.Contains(string(raw), "00ff9a") {
		t.Fatalf("409 body echoes the request: %s", raw)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Status  int    `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Message != "The team server is not configured." || body.Error.Status != 409 {
		t.Fatalf("409 error = %+v", body.Error)
	}
}

func TestHostAppearanceAdminGate(t *testing.T) {
	updater := &fakeHostAppearanceUpdater{}
	router, _ := hostAppearanceFixture(t, HostAppearanceDeps{Updater: updater})
	ctx := context.Background()
	body := json.RawMessage(`{"appearance":{"shape":"carre","color":null}}`)

	res := router.DispatchPeer(ctx, "POST", HostAppearanceRoute, memberPeer("member"), body)
	if res.Status != 403 {
		t.Fatalf("member status = %d, want 403", res.Status)
	}
	if len(updater.calls) != 0 {
		t.Fatalf("updater called by member peer: %d calls, want 0", len(updater.calls))
	}
	res = router.DispatchPeer(ctx, "POST", HostAppearanceRoute, memberPeer("admin"), body)
	if res.Status != 200 {
		t.Fatalf("admin status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(updater.calls) != 1 {
		t.Fatalf("updater calls after admin = %d, want 1", len(updater.calls))
	}
	// Local socket (no peer) passes the gate, as every Admin route.
	if res := dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":null}`); res.Status != 200 {
		t.Fatalf("local status = %d, want 200", res.Status)
	}
}

func TestServerAppearanceValidationUnits(t *testing.T) {
	if len(ServerAppearanceShapes) != 10 {
		t.Fatalf("shapes = %v, want the 10 contract shapes", ServerAppearanceShapes)
	}
	for _, bad := range []string{"", "SQUIRCLE", "circle", "hexagon", "squircle "} {
		if IsServerAppearanceShape(bad) {
			t.Errorf("IsServerAppearanceShape(%q) = true, want false", bad)
		}
	}
	for _, color := range []string{"#000000", "#12b886", "#ff00aa"} {
		if !IsServerAppearanceColor(color) {
			t.Errorf("IsServerAppearanceColor(%q) = false, want true", color)
		}
	}
	for _, color := range []string{"", "#ABCDEF", "123456", "#12345", "#1234567", "#12345g", "##123456"} {
		if IsServerAppearanceColor(color) {
			t.Errorf("IsServerAppearanceColor(%q) = true, want false", color)
		}
	}
	color := "#a1b2c3"
	valid := &ServerAppearance{Shape: "losange", Color: &color}
	raw, err := json.Marshal(valid)
	if err != nil || string(raw) != `{"shape":"losange","color":"#a1b2c3"}` {
		t.Fatalf("marshal = %s, %v", raw, err)
	}
	var decoded ServerAppearance
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Shape != "losange" || decoded.Color == nil || *decoded.Color != "#a1b2c3" {
		t.Fatalf("round-trip = %+v, %v", decoded, err)
	}
	// Stored-shape decoding (team store reads): missing color key
	// or an invalid value is an error, never a silent default.
	for _, badJSON := range []string{
		`{"shape":"planta","color":null}`,
		`{"shape":"galet"}`,
		`{"color":null}`,
		`{"shape":"galet","color":"#ABCDEF"}`,
		`null`,
		`"galet"`,
	} {
		var a ServerAppearance
		if err := json.Unmarshal([]byte(badJSON), &a); err == nil {
			t.Errorf("unmarshal %s succeeded, want error", badJSON)
		}
	}
	// Null color marshals as null (Bun StoredTeam shape).
	raw, _ = json.Marshal(&ServerAppearance{Shape: "cercle"})
	if string(raw) != `{"shape":"cercle","color":null}` {
		t.Fatalf("null-color marshal = %s", raw)
	}
}
