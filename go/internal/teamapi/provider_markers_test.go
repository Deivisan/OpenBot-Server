package teamapi

import (
	"reflect"
	"strings"
	"testing"
)

// --- selection: claimed markers -> codec version -------------------------

func TestProviderMarkersPeerProtocolMatrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		claimed []string
		want    int
	}{
		{"none", nil, 1},
		{"unknown only", []string{"providers-v1"}, 1},
		{"opencode", []string{OpenCodeCapability}, 4},
		{"local-providers", []string{LocalProvidersCapability}, 5},
		{"local-providers-v2", []string{LocalProvidersV2Capability}, 6},
		{"local-providers-v3", []string{LocalProvidersV3Capability}, 7},
		{"open-providers-v1", []string{OpenProvidersV1Capability}, 8},
		{"opencode+local", []string{OpenCodeCapability, LocalProvidersCapability}, 5},
		{"v2+local", []string{LocalProvidersV2Capability, LocalProvidersCapability}, 6},
		{"all five", []string{OpenCodeCapability, LocalProvidersCapability, LocalProvidersV2Capability, LocalProvidersV3Capability, OpenProvidersV1Capability}, 8},
		{"v3 without open", []string{OpenCodeCapability, LocalProvidersV3Capability}, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ProviderMarkersPeerProtocol(tt.claimed); got != tt.want {
				t.Errorf("PeerProtocol(%v) = %d, want %d", tt.claimed, got, tt.want)
			}
			if got := RoutinesMarkersEventProtocol(tt.claimed); got != tt.want {
				t.Errorf("RoutinesMarkersEventProtocol(%v) = %d, want %d (single mirror)", tt.claimed, got, tt.want)
			}
		})
	}
}

// --- frozen vocabularies --------------------------------------------------

func TestProviderMarkersFrozenVocabularies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		protocol int
		want     []string
		wantOpen bool
	}{
		{"v1", 1, []string{"codex", "claude", "grok"}, false},
		{"v2 frozen as v1", 2, []string{"codex", "claude", "grok"}, false},
		{"v3 frozen as v1", 3, []string{"codex", "claude", "grok"}, false},
		{"v4 adds opencode", 4, []string{"codex", "claude", "grok", "opencode"}, false},
		{"v5 adds antigravity+acp", 5, []string{"codex", "claude", "grok", "opencode", "antigravity", "acp"}, false},
		{"v6 adds cursor+cline", 6, []string{"codex", "claude", "grok", "opencode", "antigravity", "acp", "cursor", "cline"}, false},
		{"v7 adds pi+muse", 7, []string{"codex", "claude", "grok", "opencode", "antigravity", "acp", "cursor", "cline", "pi", "muse"}, false},
		{"v8 open", 8, nil, true},
		{"v10 clamps to open", 10, nil, true},
		{"v0 clamps to v1", 0, []string{"codex", "claude", "grok"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, open := ProviderMarkersProvidersForProtocol(tt.protocol)
			if open != tt.wantOpen {
				t.Errorf("open = %v, want %v", open, tt.wantOpen)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("providers = %v, want %v", got, tt.want)
			}
		})
	}
	// Returned slices are copies: mutating one must not poison the table.
	got, _ := ProviderMarkersProvidersForProtocol(4)
	got[0] = "mutated"
	again, _ := ProviderMarkersProvidersForProtocol(4)
	if again[0] != "codex" {
		t.Errorf("vocabulary table mutated through returned slice: %v", again)
	}
}

// --- hidden-provider matrix ------------------------------------------------

func TestProviderMarkersIsHiddenProviderMatrix(t *testing.T) {
	t.Parallel()
	// want[p] for protocols 1,4,5,6,7,8.
	tests := []struct {
		provider string
		want     [6]bool
	}{
		{"codex", [6]bool{false, false, false, false, false, false}},
		{"opencode", [6]bool{true, false, false, false, false, false}},
		{"antigravity", [6]bool{true, true, false, false, false, false}},
		{"acp", [6]bool{true, true, false, false, false, false}},
		{"cursor", [6]bool{true, true, true, false, false, false}},
		{"cline", [6]bool{true, true, true, false, false, false}},
		{"pi", [6]bool{true, true, true, true, false, false}},
		{"muse", [6]bool{true, true, true, true, false, false}},
		{"inception", [6]bool{true, true, true, true, true, false}},       // agent provider in no frozen vocab
		{"customprov", [6]bool{false, false, false, false, false, false}}, // foreign: never hidden
		{"", [6]bool{false, false, false, false, false, false}},
	}
	protocols := []int{1, 4, 5, 6, 7, 8}
	for _, tt := range tests {
		for i, p := range protocols {
			if got := ProviderMarkersIsHiddenProvider(tt.provider, p); got != tt.want[i] {
				t.Errorf("IsHiddenProvider(%q, %d) = %v, want %v", tt.provider, p, got, tt.want[i])
			}
		}
	}
	if ProviderMarkersIsHiddenProvider(42, 4) {
		t.Error("non-string provider value must never be hidden")
	}
	if !ProviderMarkersIsAgentProvider("mistral") || ProviderMarkersIsAgentProvider("customprov") || ProviderMarkersIsAgentProvider(nil) {
		t.Error("IsAgentProvider disagrees with AGENT_PROVIDERS")
	}
}

// --- open pattern + encodability -------------------------------------------

func TestProviderMarkersOpenPatternAndEncodable(t *testing.T) {
	t.Parallel()
	valid := []string{"a", "opencode", "a-b", "a--b", "ab-", "z9", strings.Repeat("a", 64)}
	for _, id := range valid {
		if !ProviderMarkersIsOpenProviderID(id) {
			t.Errorf("IsOpenProviderID(%q) = false, want true", id)
		}
		if !ProviderMarkersProviderEncodableAt(id, 8) {
			t.Errorf("EncodableAt(%q, 8) = false, want true", id)
		}
	}
	invalid := []string{"", "Abc", "0abc", "-abc", "a_b", "a b", "a.b", strings.Repeat("a", 65), "äbc"}
	for _, id := range invalid {
		if ProviderMarkersIsOpenProviderID(id) {
			t.Errorf("IsOpenProviderID(%q) = true, want false", id)
		}
		if ProviderMarkersProviderEncodableAt(id, 8) {
			t.Errorf("EncodableAt(%q, 8) = true, want false", id)
		}
	}
	// Frozen profiles are exact lists, not the pattern.
	if !ProviderMarkersProviderEncodableAt("cursor", 6) || ProviderMarkersProviderEncodableAt("cursor", 5) {
		t.Error("cursor must be encodable at v6 but not v5")
	}
	if ProviderMarkersProviderEncodableAt("customprov", 7) || !ProviderMarkersProviderEncodableAt("customprov", 8) {
		t.Error("foreign id encodable only at the open profile")
	}
}

func TestProviderMarkersHiddenAgentIDs(t *testing.T) {
	t.Parallel()
	roster := []ProviderMarkersAgentRef{
		{ID: "a-oc", Provider: "opencode"},
		{ID: "a-cu", Provider: "cursor"},
		{ID: "a-pi", Provider: "pi"},
		{ID: "a-cu", Provider: "cursor"}, // duplicate id: reported once
		{ID: "", Provider: "cursor"},     // empty id ignored
		{ID: "a-fx", Provider: "customprov"},
	}
	tests := []struct {
		protocol int
		want     []string
	}{
		{1, []string{"a-oc", "a-cu", "a-pi"}},
		{4, []string{"a-cu", "a-pi"}},
		{6, []string{"a-pi"}},
		{7, []string{}},
		{8, []string{}},
	}
	for _, tt := range tests {
		if got := ProviderMarkersHiddenAgentIDs(roster, tt.protocol); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("HiddenAgentIDs(p%d) = %v, want %v", tt.protocol, got, tt.want)
		}
	}
	if got := ProviderMarkersHiddenAgentIDs(nil, 4); got == nil || len(got) != 0 {
		t.Errorf("HiddenAgentIDs(nil) = %v, want empty non-nil", got)
	}
}

// --- projection -------------------------------------------------------------

func providerMarkersPayload() map[string]any {
	return map[string]any{
		"agents": []any{
			map[string]any{"id": "a-oc", "provider": "opencode"},
			map[string]any{"id": "a-cu", "provider": "cursor"},
			map[string]any{"id": "a-fx", "provider": "customprov"},
			map[string]any{"id": "a-cx", "provider": "codex"},
		},
		"agentOrder":    []any{"a-oc", "a-cu", "a-cx"},
		"typingAgentId": "a-cu",
		"leadAgentId":   "a-oc",
		"providers": []any{
			map[string]any{"id": "opencode", "state": "ready"},
			map[string]any{"id": "antigravity", "state": "ready"},
			map[string]any{"id": "codex", "state": "ready"},
		},
		"auth":   map[string]any{"kind": "cursor"},
		"status": map[string]any{"cliVersion": "1.0", "message": "hi", "auth": map[string]any{"kind": "cursor"}},
	}
}

func providerMarkersRoster() []ProviderMarkersAgentRef {
	return []ProviderMarkersAgentRef{
		{ID: "a-oc", Provider: "opencode"},
		{ID: "a-cu", Provider: "cursor"},
		{ID: "a-cx", Provider: "codex"},
	}
}

func providerMarkersAgentIDs(t *testing.T, projected any) []string {
	t.Helper()
	obj, ok := projected.(map[string]any)
	if !ok {
		t.Fatalf("projected root = %T, want map", projected)
	}
	list, ok := obj["agents"].([]any)
	if !ok {
		t.Fatalf("projected agents = %T, want []any", obj["agents"])
	}
	ids := []string{}
	for _, item := range list {
		row := item.(map[string]any)
		ids = append(ids, row["id"].(string))
	}
	return ids
}

func TestProviderMarkersProjectHidesByProfile(t *testing.T) {
	t.Parallel()
	payload := providerMarkersPayload()
	roster := providerMarkersRoster()

	// Protocol 4: cursor hidden everywhere; foreign provider survives.
	at4 := ProviderMarkersProjectForPeer(payload, []string{OpenCodeCapability}, roster)
	if got, want := providerMarkersAgentIDs(t, at4), []string{"a-oc", "a-fx", "a-cx"}; !reflect.DeepEqual(got, want) {
		t.Errorf("p4 agents = %v, want %v", got, want)
	}
	obj4 := at4.(map[string]any)
	if got, want := obj4["agentOrder"], []any{"a-oc", "a-cx"}; !reflect.DeepEqual(got, want) {
		t.Errorf("p4 agentOrder = %v, want %v", got, want)
	}
	if obj4["typingAgentId"] != nil {
		t.Errorf("p4 typingAgentId = %v, want nil (hidden)", obj4["typingAgentId"])
	}
	if obj4["leadAgentId"] != "a-oc" {
		t.Errorf("p4 leadAgentId = %v, want a-oc", obj4["leadAgentId"])
	}
	providerRows := obj4["providers"].([]any)
	rowIDs := []string{}
	for _, item := range providerRows {
		rowIDs = append(rowIDs, item.(map[string]any)["id"].(string))
	}
	if want := []string{"opencode", "codex"}; !reflect.DeepEqual(rowIDs, want) {
		t.Errorf("p4 providers rows = %v, want %v (antigravity status row hidden)", rowIDs, want)
	}
	if auth := obj4["auth"].(map[string]any); auth["kind"] != "unknown" || len(auth) != 1 {
		t.Errorf("p4 auth = %v, want {kind:unknown}", auth)
	}
	status := obj4["status"].(map[string]any)
	if status["cliVersion"] != nil || status["message"] != nil {
		t.Errorf("p4 status cliVersion/message = %v/%v, want nil/nil", status["cliVersion"], status["message"])
	}
	if kind := status["auth"].(map[string]any)["kind"]; kind != "unknown" {
		t.Errorf("p4 status.auth.kind = %v, want unknown", kind)
	}

	// Protocol 8 (open): nothing hidden; equal to the input value.
	at8 := ProviderMarkersProjectForPeer(payload, []string{OpenProvidersV1Capability}, roster)
	if !reflect.DeepEqual(at8, providerMarkersPayload()) {
		t.Errorf("p8 projection = %v, want identity", at8)
	}

	// Protocol 1 (legacy): opencode itself is outside the frozen vocab.
	at1 := ProviderMarkersProjectForPeer(payload, nil, roster)
	if got, want := providerMarkersAgentIDs(t, at1), []string{"a-fx", "a-cx"}; !reflect.DeepEqual(got, want) {
		t.Errorf("p1 agents = %v, want %v", got, want)
	}
	rows1 := at1.(map[string]any)["providers"].([]any)
	if len(rows1) != 1 || rows1[0].(map[string]any)["id"] != "codex" {
		t.Errorf("p1 providers rows = %v, want only codex", rows1)
	}

	// The input payload is never mutated by projection.
	if agents := payload["agents"].([]any); len(agents) != 4 {
		t.Errorf("input payload mutated: agents len = %d, want 4", len(agents))
	}
}

func TestProviderMarkersProjectSnapshotNullPropagation(t *testing.T) {
	t.Parallel()
	value := map[string]any{"snapshot": map[string]any{"provider": "cursor", "id": "a-cu"}}
	if got := ProviderMarkersProject(value, []string{"a-cu"}, 4); got != nil {
		t.Errorf("p4 snapshot projection = %v, want nil root", got)
	}
	if got := ProviderMarkersProject(value, nil, 6); got == nil {
		t.Error("p6 snapshot projection = nil, want visible object")
	}
	// A null child under snapshot stays null without hiding the root.
	nullSnap := map[string]any{"snapshot": nil}
	got := ProviderMarkersProject(nullSnap, nil, 4)
	obj, ok := got.(map[string]any)
	if !ok || obj["snapshot"] != nil {
		t.Errorf("null snapshot projection = %v, want {snapshot:nil}", got)
	}
}

func TestProviderMarkersProjectRootsAndScalars(t *testing.T) {
	t.Parallel()
	if got := ProviderMarkersProject("plain", nil, 4); got != "plain" {
		t.Errorf("scalar = %v, want plain", got)
	}
	if got := ProviderMarkersProject(nil, nil, 4); got != nil {
		t.Errorf("null = %v, want nil", got)
	}
	if got := ProviderMarkersProject(map[string]any{"provider": "cursor"}, nil, 4); got != nil {
		t.Errorf("hidden root = %v, want nil", got)
	}
	list := ProviderMarkersProject([]any{
		map[string]any{"provider": "cursor"},
		map[string]any{"provider": "opencode"},
		nil,
	}, nil, 4)
	want := []any{map[string]any{"provider": "opencode"}, nil}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("list projection = %v, want %v", list, want)
	}
}

func TestProviderMarkersProjectMapForPeer(t *testing.T) {
	t.Parallel()
	payload := providerMarkersPayload()
	opencodePeer := PeerContext{Protocol: 10, Capabilities: []string{OpenCodeCapability}}
	projected := ProviderMarkersProjectMapForPeer(payload, opencodePeer, providerMarkersRoster())
	if projected == nil {
		t.Fatal("projected = nil, want map")
	}
	if got, want := providerMarkersAgentIDs(t, projected), []string{"a-oc", "a-fx", "a-cx"}; !reflect.DeepEqual(got, want) {
		t.Errorf("map peer agents = %v, want %v", got, want)
	}
	if got := ProviderMarkersProjectMapForPeer(nil, opencodePeer, nil); got != nil {
		t.Errorf("nil payload = %v, want nil", got)
	}
	hiddenRoot := map[string]any{"type": "agent-event", "provider": "cursor"}
	if got := ProviderMarkersProjectMapForPeer(hiddenRoot, opencodePeer, nil); got != nil {
		t.Errorf("hidden root map = %v, want nil (peer sees nothing)", got)
	}
}

// --- marker truth audit ------------------------------------------------------

func TestProviderMarkersAuditMatrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		host []string // nil means deps.HostProviders nil (lock default)
		want map[string]bool
	}{
		{"lock default (nil)", nil, map[string]bool{
			OpenCodeCapability: true, LocalProvidersCapability: true, LocalProvidersV2Capability: true,
			LocalProvidersV3Capability: true, OpenProvidersV1Capability: true, ProviderManyAccountsV2Capability: true,
		}},
		{"opencode only", []string{"opencode"}, map[string]bool{
			OpenCodeCapability: true, LocalProvidersCapability: true, LocalProvidersV2Capability: true,
			LocalProvidersV3Capability: true, OpenProvidersV1Capability: true, ProviderManyAccountsV2Capability: true,
		}},
		{"empty set", []string{}, map[string]bool{
			OpenCodeCapability: false, LocalProvidersCapability: false, LocalProvidersV2Capability: false,
			LocalProvidersV3Capability: false, OpenProvidersV1Capability: false, ProviderManyAccountsV2Capability: false,
		}},
		{"codex only (no named opencode)", []string{"codex"}, map[string]bool{
			OpenCodeCapability: false, LocalProvidersCapability: true, LocalProvidersV2Capability: true,
			LocalProvidersV3Capability: true, OpenProvidersV1Capability: true, ProviderManyAccountsV2Capability: true,
		}},
		{"cursor only", []string{"cursor"}, map[string]bool{
			OpenCodeCapability: false, LocalProvidersCapability: false, LocalProvidersV2Capability: true,
			LocalProvidersV3Capability: true, OpenProvidersV1Capability: true, ProviderManyAccountsV2Capability: true,
		}},
		{"inception only (open profile only)", []string{"inception"}, map[string]bool{
			OpenCodeCapability: false, LocalProvidersCapability: false, LocalProvidersV2Capability: false,
			LocalProvidersV3Capability: false, OpenProvidersV1Capability: true, ProviderManyAccountsV2Capability: true,
		}},
		{"garbage id", []string{"BAD ID!"}, map[string]bool{
			OpenCodeCapability: false, LocalProvidersCapability: false, LocalProvidersV2Capability: false,
			LocalProvidersV3Capability: false, OpenProvidersV1Capability: false, ProviderManyAccountsV2Capability: true,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := ProviderMarkersAudit(ProviderMarkersDeps{HostProviders: tt.host})
			if len(rows) != 6 {
				t.Fatalf("audit rows = %d, want 6", len(rows))
			}
			for _, row := range rows {
				want, known := tt.want[row.Marker]
				if !known {
					t.Fatalf("unexpected marker %q in audit", row.Marker)
				}
				if row.Announce != want {
					t.Errorf("%s announce = %v, want %v (reason %q)", row.Marker, row.Announce, want, row.Reason)
				}
				if row.Reason == "" {
					t.Errorf("%s has empty reason", row.Marker)
				}
			}
		})
	}
}

func TestProviderMarkersAuditDefensiveAndNormalize(t *testing.T) {
	t.Parallel()
	rows := ProviderMarkersAudit(ProviderMarkersDeps{})
	rows[0].Announce = false
	again := ProviderMarkersAudit(ProviderMarkersDeps{})
	if !again[0].Announce {
		t.Error("audit mutated through returned rows")
	}
	if got := ProviderMarkersNormalizeHostProviders(nil); !reflect.DeepEqual(got, []string{"opencode"}) {
		t.Errorf("normalize(nil) = %v, want [opencode]", got)
	}
	got := ProviderMarkersNormalizeHostProviders([]string{"opencode", "", "opencode", "codex"})
	if !reflect.DeepEqual(got, []string{"opencode", "codex"}) {
		t.Errorf("normalize(dupes) = %v, want [opencode codex]", got)
	}
	got[0] = "mutated"
	if again := ProviderMarkersNormalizeHostProviders(nil); again[0] != "opencode" {
		t.Error("lock default mutated through returned slice")
	}
	if got := ProviderMarkersResolvedHostProviders(ProviderMarkersDeps{HostProviders: []string{"pi"}}); !reflect.DeepEqual(got, []string{"pi"}) {
		t.Errorf("resolved = %v, want [pi]", got)
	}
}

// --- attach ------------------------------------------------------------------

var providerMarkersNames = []string{
	OpenCodeCapability,
	LocalProvidersCapability,
	LocalProvidersV2Capability,
	LocalProvidersV3Capability,
	OpenProvidersV1Capability,
	ProviderManyAccountsV2Capability,
}

func TestProviderMarkersAttachAnnouncesLockSet(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithProviderMarkers(ProviderMarkersDeps{})
	if len(announced) != len(providerMarkersNames) {
		t.Fatalf("announced = %v, want all six under the lock default", announced)
	}
	for _, name := range providerMarkersNames {
		if !hostCapabilityAnnounced(router, name) {
			t.Errorf("%s not announced under the opencode lock set", name)
		}
		if count := providerMarkersDefCount(router, name); count != 1 {
			t.Errorf("def count for %s = %d, want exactly 1", name, count)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithProviderMarkers: %v", err)
	}
	for _, name := range providerMarkersNames {
		found := false
		for _, capName := range router.Capabilities() {
			if capName == name {
				found = true
			}
		}
		if !found {
			t.Errorf("%s missing from Compatibility capabilities", name)
		}
	}
	// Second call newly announces nothing.
	if again := router.WithProviderMarkers(ProviderMarkersDeps{}); len(again) != 0 {
		t.Errorf("second attach announced %v, want none", again)
	}
}

func providerMarkersDefCount(router *Router, name string) int {
	count := 0
	for _, def := range router.defs {
		if def.Name == name {
			count++
		}
	}
	return count
}

func TestProviderMarkersAttachEmptyHostAnnouncesNone(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithProviderMarkers(ProviderMarkersDeps{HostProviders: []string{}})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none for an empty host set", announced)
	}
	for _, name := range providerMarkersNames {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced with an empty host provider set", name)
		}
		if count := providerMarkersDefCount(router, name); count != 1 {
			t.Errorf("def count for %s = %d, want exactly 1", name, count)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestProviderMarkersAttachIdempotentWithNeighbours(t *testing.T) {
	t.Parallel()
	orders := map[string]func(*Router){
		"baseline then markers": func(r *Router) {
			r.WithBaselineCapsExt(newFakeStore())
			r.WithProviderMarkers(ProviderMarkersDeps{})
		},
		"markers then baseline": func(r *Router) {
			r.WithProviderMarkers(ProviderMarkersDeps{})
			r.WithBaselineCapsExt(newFakeStore())
		},
		"tail then markers": func(r *Router) {
			r.WithProvidersTailCapabilities()
			r.WithProviderMarkers(ProviderMarkersDeps{})
		},
		"markers twice": func(r *Router) {
			r.WithProviderMarkers(ProviderMarkersDeps{})
			r.WithProviderMarkers(ProviderMarkersDeps{})
		},
	}
	for name, attach := range orders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			router := NewRouter(newFakeStore(), "test")
			attach(router)
			for _, capName := range providerMarkersNames {
				if count := providerMarkersDefCount(router, capName); count != 1 {
					t.Errorf("def count for %s = %d, want exactly 1 (idempotent ensure)", capName, count)
				}
				if !hostCapabilityAnnounced(router, capName) {
					t.Errorf("%s not announced under the lock default", capName)
				}
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}
