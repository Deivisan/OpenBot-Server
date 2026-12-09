package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Hermetic coverage for WithMediaTailCapabilities (lane
// media_tail): fake generator/facts/clip seams, the existing
// routExtFakeMedia registry, and the fake in-memory store. Zero
// network, zero real media, zero real userData.

// --- fakes --------------------------------------------------------------------

type mediaTailFakeGenerator struct {
	features MediaTailFeatures
	calls    []WorkflowMediaRequest
	err      error
}

func (f *mediaTailFakeGenerator) GenerateWorkflowMedia(_ context.Context, req WorkflowMediaRequest) (string, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return "", f.err
	}
	return "att-fake", nil
}

func (f *mediaTailFakeGenerator) MediaTailFeatures() MediaTailFeatures { return f.features }

// mediaTailPlainGenerator honours the generation seam but never
// self-reports features: it must announce no marker.
type mediaTailPlainGenerator struct{}

func (mediaTailPlainGenerator) GenerateWorkflowMedia(_ context.Context, _ WorkflowMediaRequest) (string, error) {
	return "att-plain", nil
}

type mediaTailFakeClips struct{ inputs []MediaTailMediaInput }

func (f *mediaTailFakeClips) MediaTailClipInputs(_ context.Context, _, _ string) ([]MediaTailMediaInput, error) {
	return f.inputs, nil
}

type mediaTailFakeFacts struct {
	facts map[string]RoutExtVideoGenerationInfo
	err   error
	calls []string
}

func (f *mediaTailFakeFacts) MediaTailVideoGenerationFact(_ context.Context, messageID string) (RoutExtVideoGenerationInfo, bool, error) {
	f.calls = append(f.calls, messageID)
	if f.err != nil {
		return RoutExtVideoGenerationInfo{}, false, f.err
	}
	info, found := f.facts[messageID]
	return info, found, nil
}

// --- helpers ------------------------------------------------------------------

func mediaTailStore() *fakeStore {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	return store
}

// mediaTailRouter mirrors the coordinator order: WithRoutExt and
// WithWfMediaCapabilities first (honest unannounced surfaces),
// then this lane's gate.
func mediaTailRouter(t *testing.T, deps MediaTailDeps) (*Router, *fakeStore) {
	t.Helper()
	store := mediaTailStore()
	if deps.Store == nil {
		deps.Store = store
	}
	router := NewRouter(store, "test")
	router.WithRoutExt(store, RoutExtDeps{})
	router.WithWfMediaCapabilities(WfMediaDeps{})
	announced := router.WithMediaTailCapabilities(deps)
	_ = announced
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithMediaTailCapabilities: %v", err)
	}
	return router, store
}

func mediaTailAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func mediaTailDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.Dispatch(context.Background(), "POST", path, raw)
}

var mediaTailSixCapabilities = []string{
	MediaTailAccountCapability,
	MediaTailClipsCapability,
	MediaTailSizeCapability,
	MediaTailTransparentCapability,
	MediaTailVideoGenerationCapability,
	MediaTailMediaApprovalChoiceCapability,
}

// --- gates --------------------------------------------------------------------

func TestMediaTailNoProducersNothingAnnounced(t *testing.T) {
	if MediaTailAccountCapability != "workflows-media-account-v1" ||
		MediaTailClipsCapability != "workflows-media-clips-v1" ||
		MediaTailSizeCapability != "workflows-media-size-v1" ||
		MediaTailTransparentCapability != "workflows-media-transparent-v1" ||
		MediaTailVideoGenerationCapability != "video-generation-v1" ||
		MediaTailMediaApprovalChoiceCapability != "media-approval-choice-v1" {
		t.Fatalf("capability strings drifted: %q %q %q %q %q %q",
			MediaTailAccountCapability, MediaTailClipsCapability, MediaTailSizeCapability,
			MediaTailTransparentCapability, MediaTailVideoGenerationCapability,
			MediaTailMediaApprovalChoiceCapability)
	}
	router, _ := mediaTailRouter(t, MediaTailDeps{})
	announced := router.WithMediaTailCapabilities(MediaTailDeps{Store: mediaTailStore()})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	for _, name := range mediaTailSixCapabilities {
		if mediaTailAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
		if def := whatsappCapsDef(t, router, name); def.Announced {
			t.Fatalf("def %s marked announced", name)
		}
	}
	// The rout_ext media routes stay on their honest 400.
	if res := mediaTailDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"a1","requestId":"r1"}`); res.Status != 400 {
		t.Fatalf("media read unwired: status %d body %v, want honest 400", res.Status, res.Body)
	}
}

func TestMediaTailGeneratorFeatureGate(t *testing.T) {
	full := MediaTailFeatures{Account: true, Clips: true, Size: true, Transparent: true, Video: true}
	tests := []struct {
		name string
		deps MediaTailDeps
		want []string
	}{
		{
			name: "plain generator self-reports nothing",
			deps: MediaTailDeps{Generator: mediaTailPlainGenerator{}},
			want: nil,
		},
		{
			name: "all-zero features",
			deps: MediaTailDeps{Generator: &mediaTailFakeGenerator{}},
			want: nil,
		},
		{
			name: "account only",
			deps: MediaTailDeps{Generator: &mediaTailFakeGenerator{features: MediaTailFeatures{Account: true}}},
			want: []string{MediaTailAccountCapability},
		},
		{
			name: "size and transparent only",
			deps: MediaTailDeps{Generator: &mediaTailFakeGenerator{features: MediaTailFeatures{Size: true, Transparent: true}}},
			want: []string{MediaTailSizeCapability, MediaTailTransparentCapability},
		},
		{
			name: "clips feature without clip-input source stays off",
			deps: MediaTailDeps{Generator: &mediaTailFakeGenerator{features: MediaTailFeatures{Clips: true}}},
			want: nil,
		},
		{
			name: "clips feature with clip-input source announces",
			deps: MediaTailDeps{
				Generator:  &mediaTailFakeGenerator{features: MediaTailFeatures{Clips: true}},
				ClipInputs: &mediaTailFakeClips{},
			},
			want: []string{MediaTailClipsCapability},
		},
		{
			name: "video feature without facts source stays off",
			deps: MediaTailDeps{Generator: &mediaTailFakeGenerator{features: MediaTailFeatures{Video: true}}},
			want: nil,
		},
		{
			name: "video feature with facts source announces",
			deps: MediaTailDeps{
				Generator:  &mediaTailFakeGenerator{features: MediaTailFeatures{Video: true}},
				VideoFacts: &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{}},
			},
			want: []string{MediaTailVideoGenerationCapability},
		},
		{
			name: "full generator plus both second halves",
			deps: MediaTailDeps{
				Generator:  &mediaTailFakeGenerator{features: full},
				ClipInputs: &mediaTailFakeClips{},
				VideoFacts: &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{}},
			},
			want: []string{MediaTailAccountCapability, MediaTailClipsCapability, MediaTailSizeCapability, MediaTailTransparentCapability, MediaTailVideoGenerationCapability},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := mediaTailStore()
			tc.deps.Store = store
			router := NewRouter(store, "test")
			router.WithRoutExt(store, RoutExtDeps{})
			router.WithWfMediaCapabilities(WfMediaDeps{})
			got := router.WithMediaTailCapabilities(tc.deps)
			if len(got) != len(tc.want) {
				t.Fatalf("announced = %v, want %v", got, tc.want)
			}
			for i, name := range tc.want {
				if got[i] != name {
					t.Fatalf("announced[%d] = %q, want %q (all: %v)", i, got[i], name, got)
				}
				if !mediaTailAnnounced(router, name) {
					t.Fatalf("%s not in Capabilities()", name)
				}
			}
			for _, name := range mediaTailSixCapabilities {
				wantOn := false
				for _, w := range tc.want {
					if w == name {
						wantOn = true
					}
				}
				if mediaTailAnnounced(router, name) != wantOn {
					t.Fatalf("%s announced=%v, want %v", name, mediaTailAnnounced(router, name), wantOn)
				}
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestMediaTailTypedNilProducers(t *testing.T) {
	var nilGenerator *mediaTailFakeGenerator
	var nilRegistry *routExtFakeMedia
	var nilClips *mediaTailFakeClips
	var nilFacts *mediaTailFakeFacts
	router, _ := mediaTailRouter(t, MediaTailDeps{
		Generator:     nilGenerator,
		ClipInputs:    nilClips,
		VideoFacts:    nilFacts,
		MediaApproval: nilRegistry,
	})
	for _, name := range mediaTailSixCapabilities {
		if mediaTailAnnounced(router, name) {
			t.Fatalf("%s announced with typed-nil producers", name)
		}
	}
	if _, ok := MediaTailFeaturesOf(nilGenerator); ok {
		t.Fatal("MediaTailFeaturesOf(typed nil) reported features")
	}
	if _, ok := MediaTailFeaturesOf(mediaTailPlainGenerator{}); ok {
		t.Fatal("MediaTailFeaturesOf(plain generator) reported features")
	}
	features, ok := MediaTailFeaturesOf(&mediaTailFakeGenerator{features: MediaTailFeatures{Size: true}})
	if !ok || !features.Size || features.Account {
		t.Fatalf("MediaTailFeaturesOf(reporting) = %+v, %v", features, ok)
	}
}

func TestMediaTailMediaApprovalRegistryUpgradesRoutes(t *testing.T) {
	hold := &RoutExtCreditsHold{Reason: "balance", Images: 1, Videos: 0, Cost: 5, CanEnable: true}
	registry := &routExtFakeMedia{
		offer: &RoutExtMediaOffer{
			Kind: "image", Prompt: "a cat", AgentModel: "img-1",
			Choice:  RoutExtMediaChoice{Model: "img-1"},
			Balance: &RoutExtMediaBalance{Available: 10, Welcome: 5},
		},
		hold: hold,
	}
	store := mediaTailStore()
	router := NewRouter(store, "test")
	router.WithRoutExt(store, RoutExtDeps{})
	// Before the tail attach the rout_ext handlers answer honest 400.
	if res := mediaTailDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"a1","requestId":"r1"}`); res.Status != 400 {
		t.Fatalf("pre-attach media read: status %d, want 400", res.Status)
	}
	announced := router.WithMediaTailCapabilities(MediaTailDeps{Store: store, MediaApproval: registry})
	if len(announced) != 1 || announced[0] != MediaTailMediaApprovalChoiceCapability {
		t.Fatalf("announced = %v, want [media-approval-choice-v1]", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res := mediaTailDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"a1","requestId":"r1"}`)
	if res.Status != 200 {
		t.Fatalf("media read: status %d body %v", res.Status, res.Body)
	}
	read := routExtDecode[struct {
		Media *RoutExtMediaOffer  `json:"media"`
		Hold  *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if read.Media == nil || read.Media.AgentModel != "img-1" || read.Hold == nil {
		t.Fatalf("read wire = %+v", read)
	}
	res = mediaTailDispatch(t, router, "/v1/agent-approvals/media/respond",
		`{"agentId":"a1","requestId":"r1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":null,"audio":false}}`)
	if res.Status != 204 || len(registry.respondCalls) != 1 {
		t.Fatalf("respond: status %d calls %+v", res.Status, registry.respondCalls)
	}
	res = mediaTailDispatch(t, router, "/v1/agent-approvals/media/hold", `{"agentId":"a1","requestId":"r1","action":"skip"}`)
	if res.Status != 200 {
		t.Fatalf("hold: status %d body %v", res.Status, res.Body)
	}
	if res := mediaTailDispatch(t, router, "/v1/agent-approvals/media/muted", `{"muted":true}`); res.Status != 204 {
		t.Fatalf("muted set: status %d", res.Status)
	}
	res = mediaTailDispatch(t, router, "/v1/agent-approvals/media/muted/read", `{}`)
	if wire := routExtDecode[map[string]bool](t, res); !wire["muted"] {
		t.Fatalf("muted after set = %+v, want true", wire)
	}
	if res := mediaTailDispatch(t, router, "/v1/agent-approvals/media/read", `{"agentId":"ghost","requestId":"r1"}`); res.Status != 404 {
		t.Fatalf("unknown agent: status %d, want 404", res.Status)
	}
	// Idempotent: second attach returns the same announcement and
	// does not duplicate the upgraded routes.
	again := router.WithMediaTailCapabilities(MediaTailDeps{Store: store, MediaApproval: registry})
	if len(again) != 1 || again[0] != MediaTailMediaApprovalChoiceCapability {
		t.Fatalf("second attach announced = %v", again)
	}
	count := 0
	for _, route := range router.routes {
		if route.Pattern == "/v1/agent-approvals/media/read" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("media read routes = %d, want 1", count)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after second attach: %v", err)
	}

	// Registry without a Store cannot pass the agent gate: no
	// announcement, routes stay honest 400.
	noStore := NewRouter(mediaTailStore(), "test")
	noStore.WithRoutExt(mediaTailStore(), RoutExtDeps{})
	if got := noStore.WithMediaTailCapabilities(MediaTailDeps{MediaApproval: registry}); len(got) != 0 {
		t.Fatalf("announced without store = %v, want none", got)
	}
	if mediaTailAnnounced(noStore, MediaTailMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 announced without a store")
	}
}

// --- clips: pure graph resolution ---------------------------------------------

func TestMediaTailMediaImagesPort(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]any
		kind   string
		inputs []MediaTailMediaInput
		want   []WorkflowMediaImage
	}{
		{
			name:   "file input rides video only",
			kind:   "video",
			inputs: []MediaTailMediaInput{{From: "n1", AttachmentID: "clip1", File: true}},
			want:   []WorkflowMediaImage{{Role: "file", AttachmentID: "clip1"}},
		},
		{
			name:   "file input dropped for image",
			kind:   "image",
			inputs: []MediaTailMediaInput{{From: "n1", AttachmentID: "clip1", File: true}},
			want:   []WorkflowMediaImage{},
		},
		{
			name:   "first last and reference roles",
			kind:   "video",
			fields: map[string]any{"firstFrame": "n1", "lastFrame": "n2"},
			inputs: []MediaTailMediaInput{
				{From: "n1", AttachmentID: "a1"},
				{From: "n2", AttachmentID: "a2"},
				{From: "n3", AttachmentID: "a3"},
			},
			want: []WorkflowMediaImage{
				{Role: "first", AttachmentID: "a1"},
				{Role: "last", AttachmentID: "a2"},
				{Role: "reference", AttachmentID: "a3"},
			},
		},
		{
			name:   "first equals last fires both roles",
			kind:   "video",
			fields: map[string]any{"firstFrame": "n1", "lastFrame": "n1"},
			inputs: []MediaTailMediaInput{{From: "n1", AttachmentID: "a1"}},
			want: []WorkflowMediaImage{
				{Role: "first", AttachmentID: "a1"},
				{Role: "last", AttachmentID: "a1"},
			},
		},
		{
			name:   "frame fields ignored for image kind",
			kind:   "image",
			fields: map[string]any{"firstFrame": "n1", "lastFrame": "n2"},
			inputs: []MediaTailMediaInput{
				{From: "n1", AttachmentID: "a1"},
				{From: "n2", AttachmentID: "a2"},
			},
			want: []WorkflowMediaImage{
				{Role: "reference", AttachmentID: "a1"},
				{Role: "reference", AttachmentID: "a2"},
			},
		},
		{
			name:   "non-string frame field is not a frame",
			kind:   "video",
			fields: map[string]any{"firstFrame": 3.0},
			inputs: []MediaTailMediaInput{{From: "n1", AttachmentID: "a1"}},
			want:   []WorkflowMediaImage{{Role: "reference", AttachmentID: "a1"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MediaTailMediaImages(tc.fields, tc.kind, tc.inputs)
			if len(got) != len(tc.want) {
				t.Fatalf("images = %+v, want %+v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("images[%d] = %+v, want %+v (all %+v)", i, got[i], tc.want[i], got)
				}
			}
		})
	}
}

func TestMediaTailMediaInputsPort(t *testing.T) {
	graph := WorkflowGraph{
		Nodes: []WorkflowNode{
			{ID: "asset1", Kind: "asset", Fields: map[string]any{"fileId": "file-1"}},
			{ID: "asset2", Kind: "asset", Fields: map[string]any{"fileId": ""}},
			{ID: "img1", Kind: "image"},
			{ID: "img2", Kind: "image"},
			{ID: "llm1", Kind: "llm"},
		},
		Edges: []WorkflowEdge{
			{ID: "e1", From: "asset1", To: "target", Type: "image"},
			{ID: "e2", From: "asset2", To: "target", Type: "image"},
			{ID: "e3", From: "img1", To: "target", Type: "image"},
			{ID: "e4", From: "img2", To: "target", Type: "file"},
			{ID: "e5", From: "llm1", To: "target", Type: "image"},
			{ID: "e6", From: "asset1", To: "other", Type: "image"},
			{ID: "e7", From: "asset1", To: "target", Type: "text"},
		},
	}
	latest := map[string]MediaTailLatestStep{
		"img1": {Status: "done", Output: "att-img1"},
		"img2": {Status: "failed", Output: "att-img2"},
	}
	got := MediaTailMediaInputs(graph, "target", latest)
	want := []MediaTailMediaInput{
		{From: "asset1", AttachmentID: "file-1"},
		{From: "img1", AttachmentID: "att-img1"},
	}
	if len(got) != len(want) {
		t.Fatalf("inputs = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("inputs[%d] = %+v, want %+v (all %+v)", i, got[i], want[i], got)
		}
	}
	// A file edge into a done image node marks File (video role
	// assignment stays with MediaTailMediaImages).
	graph.Edges = []WorkflowEdge{{ID: "e1", From: "img1", To: "target", Type: "file"}}
	got = MediaTailMediaInputs(graph, "target", latest)
	if len(got) != 1 || !got[0].File || got[0].AttachmentID != "att-img1" {
		t.Fatalf("file-edge inputs = %+v", got)
	}
	if got := MediaTailMediaInputs(graph, "target", nil); len(got) != 0 {
		t.Fatalf("nil latest inputs = %+v, want none", got)
	}
}

// --- video-generation: facts -> projection ------------------------------------

func TestMediaTailVideoGenerationProjection(t *testing.T) {
	prompt := "a beach"
	resolution := "720p"
	duration := 5.0
	facts := &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{
		"m1": {Prompt: &prompt, AspectRatio: "landscape", DurationSeconds: &duration, Resolution: &resolution},
	}}
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "text": "one"},
			map[string]any{"id": "m2", "text": "two"},
		},
		"references": map[string]any{
			"m3": map[string]any{"id": "m3", "text": "three"},
		},
	}
	projected := map[string]any{
		"messages":   []any{map[string]any{"id": "m1", "text": "one"}, map[string]any{"id": "m2", "text": "two"}},
		"references": map[string]any{"m3": map[string]any{"id": "m3", "text": "three"}},
	}
	out, err := MediaTailWithConversationVideoGeneration(context.Background(), projected, source, facts)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	first := out["messages"].([]any)[0].(map[string]any)
	fact, ok := first["videoGeneration"].(map[string]any)
	if !ok || fact["aspectRatio"] != "landscape" || fact["prompt"] != "a beach" || fact["resolution"] != "720p" {
		t.Fatalf("m1 videoGeneration = %+v", first["videoGeneration"])
	}
	second := out["messages"].([]any)[1].(map[string]any)
	if _, present := second["videoGeneration"]; present {
		t.Fatalf("m2 (no fact) gained videoGeneration: %+v", second)
	}
	reference := out["references"].(map[string]any)["m3"].(map[string]any)
	if _, present := reference["videoGeneration"]; present {
		t.Fatalf("m3 (no fact) gained videoGeneration: %+v", reference)
	}
	// The caller's source maps are not mutated.
	original := source["messages"].([]any)[0].(map[string]any)
	if _, present := original["videoGeneration"]; present {
		t.Fatal("source message mutated by the projection glue")
	}
	// Nil seam: honest passthrough.
	plain, err := MediaTailWithConversationVideoGeneration(context.Background(), projected, source, nil)
	if err != nil {
		t.Fatalf("nil facts: %v", err)
	}
	if first := plain["messages"].([]any)[0].(map[string]any); first["videoGeneration"] != nil {
		t.Fatalf("nil facts gained videoGeneration: %+v", first)
	}
	// Invalid fact surfaced by the seam: error, never silent drop.
	bad := &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{
		"m1": {AspectRatio: "wide"},
	}}
	if _, err := MediaTailWithConversationVideoGeneration(context.Background(), projected, source, bad); err == nil {
		t.Fatal("invalid aspect accepted, want error")
	}
	// Seam failure and ctx cancellation propagate.
	boom := &mediaTailFakeFacts{err: errors.New("boom")}
	if _, err := MediaTailWithConversationVideoGeneration(context.Background(), projected, source, boom); err == nil ||
		!strings.Contains(err.Error(), "boom") {
		t.Fatalf("seam error = %v, want boom", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := MediaTailWithConversationVideoGeneration(ctx, projected, source, facts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
}
