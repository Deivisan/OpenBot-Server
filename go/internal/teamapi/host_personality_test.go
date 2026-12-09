package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- host-personality-v1 -------------------------------------------------------

type wireHostPersonality struct {
	ResponseStyle string `json:"responseStyle"`
}

func personalityFixture(t *testing.T, deps HostPersonalityDeps) (*Router, []string) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	announced := router.WithHostPersonality(deps)
	return router, announced
}

func readPersonality(t *testing.T, router *Router) wireHostPersonality {
	t.Helper()
	res := dispatchJSON(t, router, "POST", HostPersonalitySettingsRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("personality read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireHostPersonality](t, res)
}

func TestHostPersonalityDefaultsRoundTripAndFile(t *testing.T) {
	dir := t.TempDir()
	// Dir-only wiring: routes serve, capability stays unannounced
	// (no turns consumer wired yet — see the announce policy).
	router, announced := personalityFixture(t, HostPersonalityDeps{Dir: dir})
	if len(announced) != 0 {
		t.Fatalf("Dir-only announced = %v, want none", announced)
	}
	if hostCapabilityAnnounced(router, HostPersonalityCapability) {
		t.Fatal("host-personality-v1 announced without a shared store")
	}

	// Default: no preference file yet -> natural.
	if got := readPersonality(t, router); got.ResponseStyle != ResponseStyleNatural {
		t.Fatalf("default personality = %+v, want natural", got)
	}

	// Round-trip: classic, persisted in the Bun-shaped file.
	res := dispatchJSON(t, router, "POST", HostPersonalityUpdateRoute, `{"responseStyle":"classic"}`)
	if res.Status != 200 {
		t.Fatalf("personality update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireHostPersonality](t, res); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("personality update = %+v, want classic", got)
	}
	if got := readPersonality(t, router); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("personality after update = %+v, want classic", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, HostPersonalityPreferenceFile))
	if err != nil {
		t.Fatalf("preference file missing: %v", err)
	}
	var file struct {
		Version       int    `json:"version"`
		ResponseStyle string `json:"responseStyle"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("preference file shape: %v (%s)", err, raw)
	}
	if file.Version != 1 || file.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("preference file = %+v, want {1 classic}", file)
	}

	// Back to natural; a fresh router over the same userData reads it.
	res = dispatchJSON(t, router, "POST", HostPersonalityUpdateRoute, `{"responseStyle":"natural"}`)
	if res.Status != 200 || readPersonality(t, router).ResponseStyle != ResponseStyleNatural {
		t.Fatalf("personality restore status = %d, want 200 then natural", res.Status)
	}
	router2, _ := personalityFixture(t, HostPersonalityDeps{Dir: dir})
	if got := readPersonality(t, router2); got.ResponseStyle != ResponseStyleNatural {
		t.Fatalf("personality after reopen = %+v, want natural", got)
	}
}

func TestHostPersonalityAnnounceCondition(t *testing.T) {
	dir := t.TempDir()
	shared := &HostPersonalityStore{Path: filepath.Join(dir, HostPersonalityPreferenceFile)}
	router, announced := personalityFixture(t, HostPersonalityDeps{Dir: dir, Store: shared})
	if len(announced) != 1 || announced[0] != HostPersonalityCapability {
		t.Fatalf("shared-store announced = %v, want [%s]", announced, HostPersonalityCapability)
	}
	if !hostCapabilityAnnounced(router, HostPersonalityCapability) {
		t.Fatal("host-personality-v1 not in Capabilities() after shared-store wiring")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithHostPersonality: %v", err)
	}
	// The shared store is the one the routes serve.
	if _, err := shared.Set(HostPersonality{ResponseStyle: ResponseStyleClassic}); err != nil {
		t.Fatalf("shared store set: %v", err)
	}
	if got := readPersonality(t, router); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("personality via shared store = %+v, want classic", got)
	}

	// No Dir and no Store: no-op attach.
	router3, announced3 := personalityFixture(t, HostPersonalityDeps{})
	if len(announced3) != 0 || hostCapabilityAnnounced(router3, HostPersonalityCapability) {
		t.Fatalf("empty deps announced = %v, want none", announced3)
	}
}

func TestHostPersonalityValidation(t *testing.T) {
	dir := t.TempDir()
	shared := &HostPersonalityStore{Path: filepath.Join(dir, HostPersonalityPreferenceFile)}
	router, _ := personalityFixture(t, HostPersonalityDeps{Store: shared})

	// Preset a known value; every rejection must leave it intact.
	res := dispatchJSON(t, router, "POST", HostPersonalityUpdateRoute, `{"responseStyle":"classic"}`)
	if res.Status != 200 {
		t.Fatalf("preset update status = %d, want 200", res.Status)
	}
	bodies := []string{
		`{}`,
		`{"responseStyle":""}`,
		`{"responseStyle":"NATURAL"}`,
		`{"responseStyle":"casual"}`,
		`{"responseStyle":"natural "}`,
		`{"responseStyle":null}`,
		`{"responseStyle":42}`,
		`{"responseStyle":true}`,
		`{"responseStyle":"natural","extra":1}`,
		`{"responseStyle":["natural"]}`,
		`{"responseStyle":"😀😀😀😀"}`, // 8 UTF-16 units, over the 7-unit gate
		`{"responseStyle":"` + strings.Repeat("natural", 30) + `"}`,
		`[]`,
		`"natural"`,
		``,
	}
	for _, body := range bodies {
		res := dispatchJSON(t, router, "POST", HostPersonalityUpdateRoute, body)
		if res.Status != 400 {
			t.Errorf("update %q status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
	if got := readPersonality(t, router); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("personality after rejections = %+v, want classic (unchanged)", got)
	}

	// Settings reads take an empty body only.
	for _, body := range []string{`{"responseStyle":"natural"}`, `[]`} {
		res := dispatchJSON(t, router, "POST", HostPersonalitySettingsRoute, body)
		if res.Status != 400 {
			t.Errorf("settings %q status = %d, want 400", body, res.Status)
		}
	}
}

func TestHostPersonalityStoreLoadDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, HostPersonalityPreferenceFile)
	store := &HostPersonalityStore{Path: path}

	if got := store.Load(); got.ResponseStyle != ResponseStyleNatural {
		t.Fatalf("missing file load = %+v, want natural", got)
	}
	for name, content := range map[string]string{
		"corrupt":        "{nope",
		"wrong version":  `{"version":2,"responseStyle":"classic"}`,
		"invalid style":  `{"version":1,"responseStyle":"casual"}`,
		"over-long":      `{"version":1,"responseStyle":"😀😀😀😀"}`,
		"missing style":  `{"version":1}`,
		"missing field":  `{"responseStyle":"classic"}`,
		"non-object":     `["classic"]`,
		"null style":     `{"version":1,"responseStyle":null}`,
		"numeric style":  `{"version":1,"responseStyle":7}`,
		"version string": `{"version":"1","responseStyle":"classic"}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s fixture: %v", name, err)
		}
		if got := store.Load(); got.ResponseStyle != ResponseStyleNatural {
			t.Errorf("%s load = %+v, want natural default", name, got)
		}
		if got := store.ResponseStyle(); got != ResponseStyleNatural {
			t.Errorf("%s ResponseStyle() = %q, want natural", name, got)
		}
	}

	// A valid file loads as stored; Set round-trips and re-validates.
	if err := os.WriteFile(path, []byte(`{"version":1,"responseStyle":"classic"}`), 0o644); err != nil {
		t.Fatalf("write valid fixture: %v", err)
	}
	if got := store.Load(); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("valid file load = %+v, want classic", got)
	}
	if _, err := store.Set(HostPersonality{ResponseStyle: "casual"}); err == nil {
		t.Fatal("Set with invalid style succeeded, want error")
	}
	if got := store.Load(); got.ResponseStyle != ResponseStyleClassic {
		t.Fatalf("load after invalid Set = %+v, want classic (unchanged)", got)
	}
	saved, err := store.Set(HostPersonality{ResponseStyle: ResponseStyleNatural})
	if err != nil || saved.ResponseStyle != ResponseStyleNatural {
		t.Fatalf("Set natural = %+v, %v; want natural, nil", saved, err)
	}
	if got := store.ResponseStyle(); got != ResponseStyleNatural {
		t.Fatalf("ResponseStyle() after Set = %q, want natural", got)
	}
}

func TestHostPersonalityAdminGate(t *testing.T) {
	dir := t.TempDir()
	shared := &HostPersonalityStore{Path: filepath.Join(dir, HostPersonalityPreferenceFile)}
	router, _ := personalityFixture(t, HostPersonalityDeps{Store: shared})
	ctx := context.Background()
	member := memberPeer("member")
	admin := memberPeer("admin")

	// Settings: any member may read (Bun never calls requireAdmin there).
	res := router.DispatchPeer(ctx, "POST", HostPersonalitySettingsRoute, member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("member settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	// Update: remote non-admin is 403 and stores nothing.
	res = router.DispatchPeer(ctx, "POST", HostPersonalityUpdateRoute, member, json.RawMessage(`{"responseStyle":"classic"}`))
	if res.Status != 403 {
		t.Fatalf("member update status = %d, want 403", res.Status)
	}
	if got := readPersonality(t, router); got.ResponseStyle != ResponseStyleNatural {
		t.Fatalf("personality after member update attempt = %+v, want natural", got)
	}
	// Admin peer and the local socket pass the gate.
	res = router.DispatchPeer(ctx, "POST", HostPersonalityUpdateRoute, admin, json.RawMessage(`{"responseStyle":"classic"}`))
	if res.Status != 200 {
		t.Fatalf("admin update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", HostPersonalityUpdateRoute, `{"responseStyle":"natural"}`)
	if res.Status != 200 {
		t.Fatalf("local update status = %d, want 200", res.Status)
	}
}
